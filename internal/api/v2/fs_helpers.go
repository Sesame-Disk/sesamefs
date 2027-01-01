package v2

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"path"
	"strings"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/Sesame-Disk/sesamefs/internal/db"
	"github.com/Sesame-Disk/sesamefs/internal/metrics"
	"github.com/Sesame-Disk/sesamefs/internal/streaming"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/google/uuid"
)

// FSHelper provides helper functions for file system operations
type FSHelper struct {
	db *db.DB
}

// ErrLibraryHeadConflict indicates that the library HEAD changed between the
// caller's read and publish steps.
var ErrLibraryHeadConflict = errors.New("library HEAD was modified concurrently")

// ErrLibraryHeadPublicationUnknown indicates that a conditional HEAD publish may
// already be visible, but we could not confirm the outcome after an ambiguous
// CAS error. Callers must not roll back promoted blocks on this error.
var ErrLibraryHeadPublicationUnknown = errors.New("library HEAD publication outcome is unknown")

// ErrLibraryHeadNotFound indicates a conditional initial-HEAD publish found no
// libraries row to initialize.
var ErrLibraryHeadNotFound = errors.New("library row not found for HEAD initialization")

// ErrLibraryHeadUninitializable indicates an UNINITIALIZED libraries row the
// conditional initializer refuses to touch: head_commit_id is the empty
// string rather than null or a commit id, or head_commit_id is null on a row
// whose created_at is null. Neither state is produced by this server; both
// are reported instead of being "repaired" by an unconditional overwrite. A
// row that already carries a non-empty HEAD is never refused on created_at:
// that HEAD is adopted (InitialHeadAlreadyInitialized) whatever created_at
// holds, because an existing HEAD must never be overwritten.
var ErrLibraryHeadUninitializable = errors.New("library row cannot be initialized: head_commit_id is not null/a commit id or created_at is null")

// ErrStorageQuotaExceeded indicates the caller's storage quota would be exceeded.
var ErrStorageQuotaExceeded = errors.New("storage quota exceeded")

// ErrBlockMutationOutcomeUnknown indicates a conditional block ref-count
// mutation may have applied, but the post-error confirmation read could not
// attribute the visible state to this operation.
var ErrBlockMutationOutcomeUnknown = errors.New("block ref-count mutation outcome is unknown")

// ErrBlockDeleteInProgress indicates the GC worker has claimed the block for
// deletion. Callers should retry from the full upload/store path so S3 PUT and
// provisional-reference registration happen after the claim clears.
var ErrBlockDeleteInProgress = errors.New("block delete is in progress")

// ErrBlockMappingWriteFailed indicates the block metadata/provisional ref was
// materialized but the external<->internal block mapping could not be written.
// Callers should treat this as a failed upload; the provisional ref remains
// protected by its Cassandra TTL and Phase 0 discovery tracking.
var ErrBlockMappingWriteFailed = errors.New("block mapping write failed")

// errFSObjectNotPersistedForBlockReferences means a caller tried to attach
// permanent fs: block references before the owning fs_object row existed.
// Current publish paths persist the fs_object first; this guard keeps future
// call sites from silently creating orphan permanent references.
var errFSObjectNotPersistedForBlockReferences = errors.New("fs_object is not persisted")

// NewFSHelper creates a new FSHelper instance
func NewFSHelper(database *db.DB) *FSHelper {
	return &FSHelper{db: database}
}

var resolveStoredBlockIDsFn = func(h *FSHelper, orgID, libraryID string, blockIDs []string) ([]string, error) {
	return h.resolveStoredBlockIDs(orgID, libraryID, blockIDs)
}

var stagePendingPublishedFilesResolveFn = func(h *FSHelper, orgID, libraryID string, blockIDs []string) ([]string, error) {
	return resolveStoredBlockIDsFn(h, orgID, libraryID, blockIDs)
}

var stagePendingPublishedFilesAddReferencesFn = db.AddPublishAttemptReferences

var stagePendingPublishedFilesRemoveReferencesFn = db.RemovePublishAttemptReferences

var stagePendingPublishedFilesPersistFn = func(h *FSHelper, repoID string, pending *pendingPublishedFile) error {
	return h.createPendingPublishedFileRow(repoID, pending)
}

// registerUploadedBlockAddProvisionalRefFn writes the provisional reference and
// its GC expiry tracking together. They are one call because they must be one
// write: a reference without tracking is invisible to GC Phase 0 and pins the
// block forever (F10).
var registerUploadedBlockAddProvisionalRefFn = func(h *FSHelper, orgID, blockID, referrer, libraryID, storageClass string, expiresAt time.Time) error {
	return h.db.AddProvisionalBlockReferenceWithExpiry(orgID, blockID, referrer, libraryID, storageClass, expiresAt)
}

var registerUploadedBlockFenceActiveFn = func(h *FSHelper, orgID, blockID string) (bool, error) {
	return h.db.BlockDeleteFenceActive(orgID, blockID)
}

var registerUploadedBlockRepairMetadataFn = func(h *FSHelper, orgID, libraryID, blockID, sha1ID string, sizeBytes int, target BlockMaterializationTarget) error {
	representationID, err := db.ResolveBlockRepresentationID(h.db.Session(), orgID, libraryID)
	if err != nil {
		return err
	}
	return h.db.RepairBlockMetadataIfCurrent(orgID, representationID, blockID, sha1ID, sizeBytes, db.BlockPhysicalLocation{StorageClass: target.StorageClass, StorageKey: target.StorageKey})
}

var resolveFreshInstallRepresentationFn = func(ctx context.Context, h *FSHelper, orgID, libraryID string) (string, error) {
	return db.ResolveBlockRepresentationIDContext(ctx, h.db.Session(), orgID, libraryID)
}

var registerUploadedBlockInstallMetadataFn = func(ctx context.Context, h *FSHelper, orgID, representationID, blockID, sha1ID string, sizeBytes int, target BlockMaterializationTarget) db.InstallBlockMetadataResult {
	return h.db.InstallBlockMetadata(ctx, orgID, representationID, blockID, sha1ID, sizeBytes, db.BlockPhysicalLocation{StorageClass: target.StorageClass, StorageKey: target.StorageKey})
}

var deleteFreshInstallLoserFn = func(ctx context.Context, target BlockMaterializationTarget) error {
	return target.Store.DeleteBlockByStorageKey(ctx, target.StorageKey)
}

const (
	freshInstallPreparationAttempts = 3
	freshInstallCleanupAttempts     = 3
	freshInstallLoserCleanupTimeout = 5 * time.Second
)

var freshInstallRetryBackoffFn = func(attempt int) time.Duration {
	if attempt < 1 {
		return 0
	}
	return time.Duration(1<<(attempt-1)) * 25 * time.Millisecond
}

// registerUploadedBlockSleepFn is the overridable backoff sleep used by the
// non-cancellable store->materialize retry path (see upload_reuse.go). Tests
// swap it to avoid real sleeps.
var registerUploadedBlockSleepFn = time.Sleep

var registerFSObjectBlockReferencesFSObjectExistsFn = func(h *FSHelper, libraryID, fsID string) (bool, error) {
	return h.fsObjectExists(libraryID, fsID)
}

var registerFSObjectBlockReferencesAddReferenceFn = func(h *FSHelper, orgID, blockID, referrer, libraryID string) error {
	return h.db.AddBlockReference(orgID, blockID, referrer, libraryID, 0)
}

// PathTraverseResult contains the result of traversing to a path
type PathTraverseResult struct {
	TargetFSID   string    // FS ID of the target (file or dir)
	TargetEntry  *FSEntry  // Entry for the target
	ParentFSID   string    // FS ID of the parent directory
	ParentPath   string    // Path of the parent directory
	Ancestors    []string  // FS IDs from root to parent (for rebuilding)
	AncestorPath []string  // Path components from root to parent
	Entries      []FSEntry // Entries in parent directory
}

// LibraryHeadSnapshot captures the canonical HEAD and root tree that a caller
// used to build a mutation. expectedHead at publish time must come from this
// same snapshot, not from a later fresh read.
type LibraryHeadSnapshot struct {
	OrgID        string
	HeadCommitID string
	RootFSID     string
}

// ValidateExpectedHead rejects attempts to publish a tree built from one HEAD
// while comparing against another.
func (s *LibraryHeadSnapshot) ValidateExpectedHead(expectedHead string) error {
	if s == nil {
		return fmt.Errorf("library head snapshot is required")
	}
	if expectedHead != s.HeadCommitID {
		return fmt.Errorf("expectedHead %s does not match snapshot head %s", expectedHead, s.HeadCommitID)
	}
	return nil
}

// GetRootFSID gets the root fs_id from a library's head commit
func (h *FSHelper) GetRootFSID(repoID string) (string, string, error) {
	_, headCommitID, err := h.getCanonicalHeadCommit(repoID)
	if err != nil {
		return "", "", err
	}

	if headCommitID == "" {
		return "", "", fmt.Errorf("library has no head commit")
	}

	// Get root_fs_id from commit
	var rootFSID string
	err = h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, headCommitID).Scan(&rootFSID)
	if err != nil {
		return "", "", fmt.Errorf("commit not found: %w", err)
	}

	return rootFSID, headCommitID, nil
}

func (h *FSHelper) getCanonicalHeadCommit(repoID string) (string, string, error) {
	libraryState, err := resolveLiveLibraryStateByIDFn(h.db.Session(), repoID)
	if err != nil {
		return "", "", wrapLiveLibraryStateError(err)
	}

	return libraryState.OrgID, libraryState.HeadCommitID, nil
}

// GetLibraryHeadSnapshot resolves the canonical HEAD once and returns the root
// tree that callers should use for stale-sensitive metadata mutations.
func (h *FSHelper) GetLibraryHeadSnapshot(repoID string) (*LibraryHeadSnapshot, error) {
	orgID, headCommitID, err := h.getCanonicalHeadCommit(repoID)
	if err != nil {
		return nil, err
	}
	if headCommitID == "" {
		return nil, fmt.Errorf("library has no head commit")
	}

	var rootFSID string
	err = h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, headCommitID).Scan(&rootFSID)
	if err != nil {
		return nil, fmt.Errorf("commit not found: %w", err)
	}

	return &LibraryHeadSnapshot{
		OrgID:        orgID,
		HeadCommitID: headCommitID,
		RootFSID:     rootFSID,
	}, nil
}

// TraverseToPathAtHead resolves the current canonical HEAD once and traverses
// the requested path from that fixed root tree.
func (h *FSHelper) TraverseToPathAtHead(repoID, targetPath string) (*PathTraverseResult, *LibraryHeadSnapshot, error) {
	snapshot, err := h.GetLibraryHeadSnapshot(repoID)
	if err != nil {
		return nil, nil, err
	}

	result, err := h.TraverseToPathFromRoot(repoID, snapshot.RootFSID, targetPath)
	if err != nil {
		return nil, nil, err
	}

	return result, snapshot, nil
}

// TraverseToPathFromSnapshot traverses a path from an already-fixed HEAD
// snapshot so callers can resolve multiple paths against the same tree.
func (h *FSHelper) TraverseToPathFromSnapshot(repoID string, snapshot *LibraryHeadSnapshot, targetPath string) (*PathTraverseResult, error) {
	if snapshot == nil {
		return nil, fmt.Errorf("library head snapshot is required")
	}
	return h.TraverseToPathFromRoot(repoID, snapshot.RootFSID, targetPath)
}

// errDirectoryUnavailable means a directory object could not be read, so its content
// is unknown. It is retryable: the row may not have reached this region yet.
var errDirectoryUnavailable = errors.New("folder is temporarily unavailable; retry")

// emptyFSID is what desktop clients use for an empty directory or file. They never upload
// an fs_object for it, and a row with this ID may exist without a type or content.
const emptyFSID = "0000000000000000000000000000000000000000"

// fileBlocks returns the block IDs and the size of a file fs_object. Every reader of file
// content uses it, so an empty file from a desktop client is served as an empty file.
// An empty folder has the same ID: a caller that starts from a path must refuse folders first.
func (h *FSHelper) fileBlocks(ctx context.Context, repoID, fsID string) (blockIDs []string, size int64, err error) {
	if fsID == emptyFSID {
		return nil, 0, nil
	}
	err = h.db.Session().Query(`
		SELECT block_ids, size_bytes FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, fsID).WithContext(ctx).Scan(&blockIDs, &size)
	return blockIDs, size, err
}

// GetDirectoryEntries lists a directory fs_object. A missing row is an error, never an
// empty directory: a write based on that would publish the folder without its content.
func (h *FSHelper) GetDirectoryEntries(repoID, fsID string) ([]FSEntry, error) {
	entries, err := h.readRetainedHistoricalDirectory(repoID, fsID)
	if err != nil {
		log.Printf("[GetDirectoryEntries] cannot read directory library=%s fs_id=%s: %v", repoID, fsID, err)
	}
	return entries, err
}

// TraverseToPath traverses from root to the specified path, collecting ancestors
func (h *FSHelper) TraverseToPath(repoID, targetPath string) (*PathTraverseResult, error) {
	rootFSID, _, err := h.GetRootFSID(repoID)
	if err != nil {
		return nil, err
	}

	return h.TraverseToPathFromRoot(repoID, rootFSID, targetPath)
}

// TraverseToPathFromRoot traverses from a specific root FS ID to the specified path
// This is useful for traversing historical commits where the root differs from HEAD
func (h *FSHelper) TraverseToPathFromRoot(repoID, rootFSID, targetPath string) (*PathTraverseResult, error) {
	return traversePath(repoID, rootFSID, targetPath, h.GetDirectoryEntries)
}

// directoryReader lists the entries of a directory fs_object.
type directoryReader func(repoID, fsID string) ([]FSEntry, error)

func traversePath(repoID, rootFSID, targetPath string, readDir directoryReader) (*PathTraverseResult, error) {
	targetPath = normalizePath(targetPath)

	// Handle root path
	if targetPath == "/" {
		entries, err := readDir(repoID, rootFSID)
		if err != nil {
			return nil, err
		}
		return &PathTraverseResult{
			TargetFSID:   rootFSID,
			ParentFSID:   "",
			ParentPath:   "",
			Ancestors:    []string{},
			AncestorPath: []string{},
			Entries:      entries,
		}, nil
	}

	// Split path into components
	parts := strings.Split(strings.Trim(targetPath, "/"), "/")

	// Track ancestors as we traverse
	ancestors := []string{rootFSID}
	ancestorPath := []string{"/"}
	currentFSID := rootFSID
	currentPath := "/"

	// Traverse to parent (all but last component)
	for i := 0; i < len(parts)-1; i++ {
		part := parts[i]
		if part == "" {
			continue
		}

		entries, err := readDir(repoID, currentFSID)
		if err != nil {
			return nil, fmt.Errorf("failed to get directory %s: %w", currentPath, err)
		}

		found := false
		for _, entry := range entries {
			if entry.Name == part {
				if entry.Mode&0170000 != 040000 && entry.Mode != ModeDir {
					return nil, fmt.Errorf("path component %s is %w", part, errNotADirectory)
				}
				currentFSID = entry.ID
				if currentPath == "/" {
					currentPath = "/" + part
				} else {
					currentPath = currentPath + "/" + part
				}
				ancestors = append(ancestors, currentFSID)
				ancestorPath = append(ancestorPath, currentPath)
				found = true
				break
			}
		}

		if !found {
			return nil, fmt.Errorf("%w: %s", errDirectoryNotFound, part)
		}
	}

	// Get parent directory entries
	entries, err := readDir(repoID, currentFSID)
	if err != nil {
		return nil, fmt.Errorf("failed to get parent directory: %w", err)
	}

	// Find the target entry
	targetName := parts[len(parts)-1]
	var targetEntry *FSEntry
	var targetFSID string
	for _, entry := range entries {
		if entry.Name == targetName {
			entryCopy := entry
			targetEntry = &entryCopy
			targetFSID = entry.ID
			break
		}
	}

	return &PathTraverseResult{
		TargetFSID:   targetFSID,
		TargetEntry:  targetEntry,
		ParentFSID:   currentFSID,
		ParentPath:   currentPath,
		Ancestors:    ancestors,
		AncestorPath: ancestorPath,
		Entries:      entries,
	}, nil
}

var (
	errDirectoryNotFound = errors.New("directory not found")
	errNotADirectory     = errors.New("not a directory")
	// errDestinationIsFile and errReplacesFolder refuse a write that would drop
	// existing content: adding an entry to a file turns it into a folder, and an
	// uploaded file can take the place of a whole folder.
	errDestinationIsFile = errors.New("destination is a file, not a folder")
	errReplacesFolder    = errors.New("a folder with that name already exists")
)

// destinationFolderEntries lists the folder that a write is about to add an entry
// to. result must come from traversing to dirPath. Reading a file as a folder gives
// an empty list, not an error, so every route that adds entries must use this.
func (h *FSHelper) destinationFolderEntries(repoID, dirPath string, result *PathTraverseResult) ([]FSEntry, error) {
	return listDestinationFolder(repoID, dirPath, result, h.GetDirectoryEntries)
}

func listDestinationFolder(repoID, dirPath string, result *PathTraverseResult, readDir directoryReader) ([]FSEntry, error) {
	if dirPath == "/" {
		return result.Entries, nil
	}
	if result.TargetEntry == nil {
		return nil, errParentDirectoryNotFound
	}
	if !isDirectoryEntry(result.TargetEntry) {
		return nil, errDestinationIsFile
	}
	entries, err := readDir(repoID, result.TargetFSID)
	if err != nil {
		return nil, fmt.Errorf("failed to read destination directory: %w", err)
	}
	return entries, nil
}

// trashRestoreTarget is the folder a trash restore writes to, in one HEAD snapshot.
type trashRestoreTarget struct {
	dir     string
	result  *PathTraverseResult
	entries []FSEntry
}

// findTrashRestoreTarget finds the item's original folder, or the library root when
// that folder no longer exists or is now a file. Both are read from the same root, so
// the HEAD update detects a folder that comes back in the meantime.
func findTrashRestoreTarget(repoID, rootFSID, originalDir string, readDir directoryReader) (*trashRestoreTarget, error) {
	target := &trashRestoreTarget{dir: originalDir}
	var err error
	target.result, err = traversePath(repoID, rootFSID, originalDir, readDir)
	if err == nil {
		target.entries, err = listDestinationFolder(repoID, originalDir, target.result, readDir)
	}
	gone := errors.Is(err, errDirectoryNotFound) || errors.Is(err, errNotADirectory) ||
		errors.Is(err, errParentDirectoryNotFound) || errors.Is(err, errDestinationIsFile)
	if gone && originalDir != "/" {
		return findTrashRestoreTarget(repoID, rootFSID, "/", readDir)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to traverse library: %w", err)
	}
	return target, nil
}

// add returns the folder's entries with the restored one and the name it got. An item
// that took its name meanwhile is kept and the restored one is renamed. If that item
// has the same content, there is nothing to restore and restored is false.
func (t *trashRestoreTarget) add(entry FSEntry) (entries []FSEntry, placed FSEntry, restored bool) {
	if existing := FindEntryInList(t.entries, entry.Name); existing != nil {
		if existing.ID == entry.ID && isDirectoryEntry(existing) == isDirectoryEntry(&entry) {
			return nil, *existing, false
		}
		entry.Name = GenerateUniqueName(t.entries, entry.Name)
	}
	return AddEntryToList(t.entries, entry), entry, true
}

// TraverseToParent traverses to the parent of the given path
func (h *FSHelper) TraverseToParent(repoID, targetPath string) (*PathTraverseResult, error) {
	parentPath := path.Dir(normalizePath(targetPath))
	if parentPath == "." {
		parentPath = "/"
	}
	return h.TraverseToPath(repoID, parentPath)
}

// CreateDirectoryFSObject creates a new fs_object for a directory and returns its ID
func (h *FSHelper) CreateDirectoryFSObject(repoID string, entries []FSEntry) (string, error) {
	entriesJSON, err := json.Marshal(entries)
	if err != nil {
		return "", fmt.Errorf("failed to marshal entries: %w", err)
	}
	fsContent := map[string]interface{}{"version": 1, "type": 3, "dirents": json.RawMessage(entriesJSON)}
	fsContentJSON, err := json.Marshal(fsContent)
	if err != nil {
		return "", fmt.Errorf("failed to marshal fs content: %w", err)
	}
	hash := sha1.Sum(fsContentJSON)
	fsID := hex.EncodeToString(hash[:])
	authorized, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), db.FSObjectProjection{
		LibraryID: repoID, FSID: fsID, ObjectType: "dir", DirectoryEntries: string(entriesJSON), MTime: time.Now().Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("failed to authorize fs_object: %w", err)
	}
	if err := db.MaterializeAuthorizedFSObject(h.db.Session(), authorized); err != nil {
		return "", fmt.Errorf("failed to create fs_object: %w", err)
	}
	return fsID, nil
}

// RebuildPathToRoot rebuilds the path from a modified directory back to root
// Returns the new root fs_id
func (h *FSHelper) RebuildPathToRoot(repoID string, result *PathTraverseResult, newParentFSID string) (string, error) {
	return rebuildPathToRootWithHooks(repoID, result, newParentFSID, h.GetDirectoryEntries, h.CreateDirectoryFSObject)
}

func rebuildPathToRootWithHooks(repoID string, result *PathTraverseResult, newParentFSID string, getDirectoryEntries func(string, string) ([]FSEntry, error), createDirectoryFSObject func(string, []FSEntry) (string, error)) (string, error) {
	if result == nil {
		return "", fmt.Errorf("path traverse result is required")
	}
	if getDirectoryEntries == nil || createDirectoryFSObject == nil {
		return "", fmt.Errorf("rebuild path helpers are required")
	}
	if len(result.Ancestors) != len(result.AncestorPath) {
		return "", fmt.Errorf("path traverse result has %d ancestors but %d ancestor paths", len(result.Ancestors), len(result.AncestorPath))
	}
	if len(result.Ancestors) == 0 {
		// Parent was root, new parent FS ID is the new root
		return newParentFSID, nil
	}
	if strings.TrimSpace(result.AncestorPath[len(result.AncestorPath)-1]) == "" {
		return "", fmt.Errorf("path traverse result has empty ancestor path for rebuild")
	}

	currentFSID := newParentFSID

	// CRITICAL FIX: currentName should be the name of the directory we're updating,
	// which is the LAST entry in AncestorPath, not path.Base(ParentPath).
	// For path "/folder/subfolder/file.docx":
	//   - AncestorPath = ["/", "/folder", "/folder/subfolder"]
	//   - ParentPath = "/folder" (parent of the TARGET, not the modified directory)
	//   - We need "subfolder" (base of last AncestorPath), not "folder" (base of ParentPath)
	currentName := path.Base(result.AncestorPath[len(result.AncestorPath)-1])

	// Walk back through ancestors from parent to root
	for i := len(result.Ancestors) - 2; i >= 0; i-- {
		ancestorFSID := result.Ancestors[i]
		ancestorPath := result.AncestorPath[i]
		if strings.TrimSpace(ancestorPath) == "" {
			return "", fmt.Errorf("path traverse result has empty ancestor path at index %d", i)
		}

		// Get ancestor's entries
		entries, err := getDirectoryEntries(repoID, ancestorFSID)
		if err != nil {
			return "", fmt.Errorf("failed to get ancestor %s: %w", ancestorPath, err)
		}

		// Update the child reference in ancestor
		found := false
		for j := range entries {
			if entries[j].Name == currentName {
				entries[j].ID = currentFSID
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("failed to rebuild path at %s: child %q not found", ancestorPath, currentName)
		}

		// Create new fs_object for modified ancestor
		newAncestorFSID, err := createDirectoryFSObject(repoID, entries)
		if err != nil {
			return "", fmt.Errorf("failed to create ancestor fs_object: %w", err)
		}

		// Update for next iteration
		currentFSID = newAncestorFSID
		if i > 0 {
			currentName = path.Base(ancestorPath)
		}
	}

	return currentFSID, nil
}

// CreateCommit creates a new commit with the given root fs_id
func (h *FSHelper) CreateCommit(repoID, userID, rootFSID, parentCommitID, description string) (string, error) {
	createdAt := time.Now().UTC()
	commitID := buildCommitID(repoID, rootFSID, description, createdAt)
	if err := h.insertCommit(repoID, commitID, userID, rootFSID, parentCommitID, description, createdAt); err != nil {
		return "", err
	}
	return commitID, nil
}

func buildCommitID(repoID, rootFSID, description string, createdAt time.Time) string {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	commitData := fmt.Sprintf("%s:%s:%s:%d", repoID, rootFSID, description, createdAt.UnixNano())
	hash := sha1.Sum([]byte(commitData))
	return hex.EncodeToString(hash[:])
}

func (h *FSHelper) insertCommit(repoID, commitID, userID, rootFSID, parentCommitID, description string, createdAt time.Time) error {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	authorized, err := db.AuthorizeCommitProjection(context.Background(), h.db.Session(), db.CommitProjection{
		LibraryID: repoID, CommitID: commitID, ParentID: parentCommitID, RootFSID: rootFSID,
		CreatorID: userID, Description: description, CreatedAt: createdAt,
	})
	if err != nil {
		return fmt.Errorf("authorize commit: %w", err)
	}
	if err := db.MaterializeAuthorizedCommit(h.db.Session(), authorized); err != nil {
		return fmt.Errorf("failed to create commit: %w", err)
	}
	return nil
}

// CalculateLibraryStats recursively calculates total size and file count for a library
func (h *FSHelper) CalculateLibraryStats(repoID, rootFSID string) (totalSize int64, fileCount int64, err error) {
	return h.calculateDirStats(repoID, rootFSID)
}

// calculateDirStats recursively calculates size and file count for a directory
func (h *FSHelper) calculateDirStats(repoID, dirFSID string) (totalSize int64, fileCount int64, err error) {
	var dirEntriesJSON string
	err = h.db.Session().Query(`
		SELECT dir_entries FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, dirFSID).Scan(&dirEntriesJSON)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get directory entries: %w", err)
	}

	if dirEntriesJSON == "" || dirEntriesJSON == "[]" {
		return 0, 0, nil
	}

	var entries []map[string]interface{}
	if err := json.Unmarshal([]byte(dirEntriesJSON), &entries); err != nil {
		return 0, 0, fmt.Errorf("failed to parse directory entries: %w", err)
	}

	for _, entry := range entries {
		mode, ok := entry["mode"].(float64)
		if !ok {
			continue
		}

		if mode == 16384 { // Directory
			childID, ok := entry["id"].(string)
			if !ok {
				continue
			}
			childSize, childCount, err := h.calculateDirStats(repoID, childID)
			if err != nil {
				log.Printf("[calculateDirStats] Warning: failed to calculate stats for dir %s: %v", childID, err)
				continue
			}
			totalSize += childSize
			fileCount += childCount
		} else if mode == 33188 { // Regular file
			size, ok := entry["size"].(float64)
			if !ok {
				sizeInt, ok := entry["size"].(int64)
				if ok {
					totalSize += sizeInt
				}
			} else {
				totalSize += int64(size)
			}
			fileCount++
		}
	}

	return totalSize, fileCount, nil
}

func isAmbiguousLibraryHeadUpdateError(err error) bool {
	// Native protocol v5's CAS_WRITE_UNKNOWN. The driver decodes it as a
	// *RequestErrCASWriteUnknown (frame.go), so the errors.As target must be
	// the pointer: a value target never matches the real error and would let
	// an applied-but-unacknowledged CAS be classified as a definite failure.
	var casUnknown *gocql.RequestErrCASWriteUnknown
	if errors.As(err, &casUnknown) || errors.Is(err, gocql.ErrTimeoutNoResponse) || errors.Is(err, gocql.ErrConnectionClosed) {
		return true
	}
	// Native protocol v4 (this server's pinned default; see
	// config.Database.ProtoVersion) has no CAS_WRITE_UNKNOWN error code — that
	// was added in v5. A v4 coordinator reports an ambiguous CAS the same way
	// it reports any other write timeout/failure: RequestErrWriteTimeout or
	// RequestErrWriteFailure with WriteType "CAS". Without this, a real CAS
	// timeout under v4 would be misclassified as a definite failure and could
	// authorize a rollback of a write that actually applied.
	var writeTimeout *gocql.RequestErrWriteTimeout
	if errors.As(err, &writeTimeout) && writeTimeout.WriteType == "CAS" {
		return true
	}
	var writeFailure *gocql.RequestErrWriteFailure
	if errors.As(err, &writeFailure) && writeFailure.WriteType == "CAS" {
		return true
	}
	return false
}

func (h *FSHelper) confirmLibraryHeadCommitVisible(orgID, repoID, commitID string) (string, bool, error) {
	var currentHead string
	err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Consistency(gocql.Serial).Scan(&currentHead)
	if err != nil {
		return "", false, err
	}
	return currentHead, currentHead == commitID, nil
}

// confirmSnapshotIsHead is for a mutation that finds nothing to publish: no HEAD
// update will detect that its snapshot, read in one region, is out of date.
func (h *FSHelper) confirmSnapshotIsHead(repoID string, snapshot *LibraryHeadSnapshot) error {
	currentHead, isHead, err := h.confirmLibraryHeadCommitVisible(snapshot.OrgID, repoID, snapshot.HeadCommitID)
	if err != nil {
		return fmt.Errorf("failed to confirm library head: %w", err)
	}
	if !isHead {
		return fmt.Errorf("%w: expected %s but found %s", ErrLibraryHeadConflict, snapshot.HeadCommitID, currentHead)
	}
	return nil
}

// UpdateLibraryHead updates the library's head_commit_id, size_bytes, and file_count.
// The canonical libraries row advances via CAS; derived lookup/admin rows are
// immediately resynced from the canonical state so lagging projections cannot
// drive future mutations off a stale HEAD. expectedHead must be the same HEAD
// commit that the caller used to build the new tree and commit parent; reading
// a fresher HEAD immediately before publish is invalid because it can let a tree
// built from an older snapshot overwrite newer metadata.
//
// commitID must belong to this call alone. A CAS that ends in an error is settled
// (SettleLibraryHeadUpdate): nil means the commit is published,
// ErrLibraryHeadConflict that it never was and never will be, and
// ErrLibraryHeadPublicationUnknown that neither could be established.
func (h *FSHelper) UpdateLibraryHead(orgID, repoID, commitID, expectedHead string) error {
	// Get root_fs_id from the new commit to recalculate stats
	var rootFSID string
	err := h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID).Scan(&rootFSID)
	if err != nil {
		return fmt.Errorf("failed to get root_fs_id from commit: %w", err)
	}

	totalSize, fileCount, err := h.CalculateLibraryStats(repoID, rootFSID)
	if err != nil {
		log.Printf("[UpdateLibraryHead] Warning: failed to calculate library stats: %v", err)
		totalSize = 0
		fileCount = 0
	}

	now := time.Now()
	publish := func() (bool, string, error) {
		casState := map[string]interface{}{}
		applied, err := h.db.Session().Query(`
			UPDATE libraries SET head_commit_id = ?, size_bytes = ?, file_count = ?, updated_at = ?
			WHERE org_id = ? AND library_id = ?
			IF head_commit_id = ?
		`, commitID, totalSize, fileCount, now, orgID, repoID, expectedHead).
			SerialConsistency(db.LibraryHeadSerialConsistency).
			MapScanCAS(casState)
		currentHead, _ := casState["head_commit_id"].(string)
		return applied, currentHead, err
	}
	syncDerivedState := h.syncLibraryHeadDerivedState
	applied, currentHead, err := publish()
	if err != nil {
		wrapped := fmt.Errorf("conditional library head update failed: %w", err)
		settlement, observedHead, settleErr := h.SettleLibraryHeadUpdate(LibraryHeadUpdate{
			OrgID: orgID, RepoID: repoID, CommitID: commitID, ExpectedHead: expectedHead, Publish: publish,
		}, err)
		if settlement == LibraryHeadUnsettled {
			return errors.Join(ErrLibraryHeadPublicationUnknown, wrapped, settleErr)
		}
		applied, currentHead = settlement == LibraryHeadPublished, observedHead
		syncDerivedState = h.syncSettledLibraryHeadDerivedState
	}
	if !applied {
		return fmt.Errorf("%w: expected %s but found %s", ErrLibraryHeadConflict, expectedHead, currentHead)
	}
	if err := syncDerivedState(orgID, repoID); err != nil {
		// The canonical HEAD is already published at this point. Returning an
		// error would make callers treat the mutation as failed and can trigger
		// unsafe rollback of block refs that are now reachable from HEAD.
		log.Printf("[UpdateLibraryHead] WARNING: canonical head updated for library %s but derived state sync failed: %v", repoID, err)
	}

	log.Printf("[UpdateLibraryHead] Updated library %s: size=%d bytes, files=%d", repoID, totalSize, fileCount)
	return nil
}

// UpdateLibraryHeadFromSnapshot is the safe publish entrypoint for mutations
// that were built from a fixed HEAD snapshot.
func (h *FSHelper) UpdateLibraryHeadFromSnapshot(snapshot *LibraryHeadSnapshot, repoID, commitID, expectedHead string) error {
	if err := snapshot.ValidateExpectedHead(expectedHead); err != nil {
		return err
	}
	return h.UpdateLibraryHead(snapshot.OrgID, repoID, commitID, snapshot.HeadCommitID)
}

// Independent SesameFS nodes can transiently stack more CAS conflicts than the
// single-process retry budget originally assumed.
const libraryHeadMutationRetryAttempts = 8

var libraryHeadMutationRetryDelay = 50 * time.Millisecond

var libraryHeadMutationRetryMaxDelay = 400 * time.Millisecond

var libraryHeadMutationRetryJitter = 25 * time.Millisecond

var libraryHeadMutationRetryJitterInt63n = rand.Int63n

// RetryBackoff returns the exponential-with-jitter delay between
// upload-metadata-publish or library-head-mutation retry attempts. Both retry
// paths share the same CAS conflict semantics, so they share one schedule.
func RetryBackoff(attempt int) time.Duration {
	return libraryHeadMutationRetryBackoff(attempt)
}

// RetryAttempts returns the bounded retry budget shared by every CAS-based
// HEAD-mutation path (uploads, v2 mutations, and sync HEAD publish). Keeping a
// single source of truth prevents the per-caller budgets from drifting again.
func RetryAttempts() int {
	return libraryHeadMutationRetryAttempts
}

func libraryHeadMutationRetryBackoff(attempt int) time.Duration {
	if attempt < 1 || libraryHeadMutationRetryDelay <= 0 {
		return 0
	}

	delay := libraryHeadMutationRetryDelay
	for step := 1; step < attempt; step++ {
		delay *= 2
		if libraryHeadMutationRetryMaxDelay > 0 && delay >= libraryHeadMutationRetryMaxDelay {
			delay = libraryHeadMutationRetryMaxDelay
			break
		}
	}

	if libraryHeadMutationRetryMaxDelay > 0 && delay > libraryHeadMutationRetryMaxDelay {
		delay = libraryHeadMutationRetryMaxDelay
	}
	if libraryHeadMutationRetryJitter > 0 && libraryHeadMutationRetryJitterInt63n != nil {
		delay += time.Duration(libraryHeadMutationRetryJitterInt63n(int64(libraryHeadMutationRetryJitter)))
	}
	return delay
}

func retryLibraryHeadMutation(label string, mutate func() error) error {
	var lastConflict error

	for attempt := 1; attempt <= libraryHeadMutationRetryAttempts; attempt++ {
		err := mutate()
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrLibraryHeadConflict) {
			return err
		}
		lastConflict = err
		if attempt == libraryHeadMutationRetryAttempts {
			break
		}
		sleepFor := libraryHeadMutationRetryBackoff(attempt)
		log.Printf("[%s] Retrying metadata publish after head conflict (%d/%d), sleeping %s", label, attempt, libraryHeadMutationRetryAttempts, sleepFor)
		if sleepFor > 0 {
			time.Sleep(sleepFor)
		}
	}

	if lastConflict != nil {
		return lastConflict
	}
	return fmt.Errorf("%s mutation failed", label)
}

func (h *FSHelper) syncLibraryHeadDerivedState(orgID, repoID string) error {
	var headCommitID string
	if err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&headCommitID); err != nil {
		return fmt.Errorf("failed to read canonical head after library update: %w", err)
	}

	projectionRow, err := db.ReadAdminLibraryProjectionRow(h.db.Session(), orgID, repoID)
	if err != nil {
		return fmt.Errorf("failed to read library projection row: %w", err)
	}
	return h.writeLibraryHeadDerivedState(repoID, headCommitID, projectionRow)
}

func (h *FSHelper) syncSettledLibraryHeadDerivedState(orgID, repoID string) error {
	headCommitID, projectionRow, err := db.ReadSettledLibraryHeadRow(h.db.Session(), orgID, repoID)
	if err != nil {
		return fmt.Errorf("failed to read settled library head: %w", err)
	}
	return h.writeLibraryHeadDerivedState(repoID, headCommitID, projectionRow)
}

func (h *FSHelper) writeLibraryHeadDerivedState(repoID, headCommitID string, projectionRow db.AdminLibraryProjectionRow) error {
	batch := h.db.Session().Batch(gocql.LoggedBatch)
	batch.Query(`
		UPDATE libraries_by_id SET head_commit_id = ?
		WHERE library_id = ?
	`, headCommitID, repoID)
	db.AddUpsertAdminLibraryReadModelQuery(batch, projectionRow)
	if err := batch.Exec(); err != nil {
		return fmt.Errorf("failed to sync library head derived state: %w", err)
	}

	return nil
}

// InitialHeadOutcome is the tri-state result of the conditional initial-HEAD
// publish. Only InitialHeadAlreadyInitialized is a demonstrated KNOWN_LOSER;
// InitialHeadUnknown must never authorize cleanup.
type InitialHeadOutcome string

const (
	// InitialHeadApplied: this call published commitID as the first HEAD.
	InitialHeadApplied InitialHeadOutcome = "applied"
	// InitialHeadAlreadyInitialized: the CAS returned applied=false with an
	// existing HEAD, so this call's commit never became HEAD (KNOWN_LOSER).
	InitialHeadAlreadyInitialized InitialHeadOutcome = "already-initialized"
	// InitialHeadUnknown: the CAS was ambiguous and the confirmation read
	// shows a HEAD that is not commitID. This call may have won and been
	// succeeded, or lost; ownership of commitID is not attributable, so the
	// commit row must be retained.
	InitialHeadUnknown InitialHeadOutcome = "unknown"
)

// ErrLibraryHeadCommitNotVisibleLocally indicates an initializer adopted a
// HEAD another writer published, but the commit row behind that HEAD is not
// yet readable in this datacenter at the consistency GET /commit/:id uses.
// Handing that HEAD to a client would let it fetch a commit that 404s here.
// Retryable: replication, hints, or read repair will make it visible.
var ErrLibraryHeadCommitNotVisibleLocally = errors.New("library head commit is not yet visible in this datacenter; retry")

// InitializationErrorForbidsRollback reports whether an InitializeLibraryFS
// error leaves the library in a state that may already be published, so a
// creation path must NOT tear the library down (UNKNOWN is never cleanup
// authority): an ambiguous CAS that could not be confirmed, or an adopted
// HEAD whose commit is not yet locally visible.
func InitializationErrorForbidsRollback(err error) bool {
	return errors.Is(err, ErrLibraryHeadPublicationUnknown) || errors.Is(err, ErrLibraryHeadCommitNotVisibleLocally)
}

// classifyInitialHeadCAS turns the raw outcome of the conditional initial-HEAD
// update into the caller contract: (winning head, outcome).
//
//   - applied: this call published commitID as the first HEAD.
//   - not applied with a non-empty current head: another writer already owns
//     HEAD (KNOWN_LOSER); the caller adopts that head and never overwrites it.
//   - not applied without a current value: the libraries row does not exist
//     (the created_at != null guard keeps the CAS from upserting one).
//   - not applied with an empty head on an existing row: either the literal
//     empty string, or a null head on a row whose created_at is null (the
//     second condition failed). Invalid states this server never writes;
//     reported, not repaired.
//
// The missing-row and empty-string shapes are pinned against a real
// Cassandra in TestInitializeLibraryHeadIfUnsetMissingRowIsNotFound and
// TestInitializeLibraryHeadIfUnsetRefusesInvalidRows (integration).
func classifyInitialHeadCAS(applied bool, casState map[string]interface{}, commitID string) (string, InitialHeadOutcome, error) {
	if applied {
		return commitID, InitialHeadApplied, nil
	}
	raw, present := casState["head_commit_id"]
	if !present {
		return "", "", ErrLibraryHeadNotFound
	}
	current, _ := raw.(string)
	if current == "" {
		createdAt, _ := casState["created_at"].(time.Time)
		if createdAt.IsZero() {
			return "", "", fmt.Errorf("%w (created_at is null)", ErrLibraryHeadUninitializable)
		}
		return "", "", fmt.Errorf("%w (head_commit_id is the empty string)", ErrLibraryHeadUninitializable)
	}
	return current, InitialHeadAlreadyInitialized, nil
}

// resolveInitialHeadAmbiguity settles an ambiguous conditional initial-HEAD
// update (CAS write-unknown / timeout / connection loss) from a SERIAL read of
// the canonical row. commitID visible ⇒ APPLIED. Another non-empty head
// visible ⇒ UNKNOWN, not KNOWN_LOSER: the CAS may have applied and HEAD may
// already have advanced past commitID, so commitID can be canonical
// ancestry and must not be cleaned up. No head visible or confirmation
// failure ⇒ ErrLibraryHeadPublicationUnknown.
func resolveInitialHeadAmbiguity(repoID, commitID string, updateErr error, confirmVisible func() (string, bool, error)) (string, InitialHeadOutcome, error) {
	wrapped := fmt.Errorf("conditional initial head publish failed: %w", updateErr)
	if !isAmbiguousLibraryHeadUpdateError(updateErr) {
		return "", "", wrapped
	}
	currentHead, visible, confirmErr := confirmVisible()
	if confirmErr != nil {
		return "", "", errors.Join(ErrLibraryHeadPublicationUnknown, wrapped, fmt.Errorf("confirmation read failed: %w", confirmErr))
	}
	if visible {
		log.Printf("[InitializeLibraryHead] WARNING: ambiguous CAS error for library %s commit %s but confirmation read shows it is the canonical head", repoID, commitID)
		return commitID, InitialHeadApplied, nil
	}
	if currentHead != "" {
		log.Printf("[InitializeLibraryHead] WARNING: ambiguous CAS error for library %s commit %s; canonical head is %s, ownership of %s is UNKNOWN and its commit row is retained", repoID, commitID, currentHead, commitID)
		return currentHead, InitialHeadUnknown, nil
	}
	return "", "", errors.Join(ErrLibraryHeadPublicationUnknown, wrapped, errors.New("confirmation read shows no canonical head"))
}

// ShouldDiscardLosingInitialCommit is the only cleanup predicate for a
// competing-head outcome: a demonstrated KNOWN_LOSER (definitive
// applied=false with another head) whose attempt-unique commit id is not the
// head it lost to. UNKNOWN never qualifies. The other authority to discard
// the attempt's commit is separate and lives in InitializeLibraryHeadIfUnset:
// a definitive rejection unrelated to any other writer
// (ErrLibraryHeadNotFound, ErrLibraryHeadUninitializable), where the CAS
// demonstrably never published it.
func ShouldDiscardLosingInitialCommit(outcome InitialHeadOutcome, losingCommitID, winningHead string) bool {
	return outcome == InitialHeadAlreadyInitialized && losingCommitID != "" && losingCommitID != winningHead
}

// InitializeLibraryHeadIfUnset publishes commitID as a library's FIRST HEAD
// through the same conditional-update domain every later HEAD advance uses:
//
//	UPDATE libraries SET head_commit_id = ? ... IF head_commit_id = null AND created_at != null
//
// The created_at guard anchors the condition to an EXISTING row: on a missing
// row, IF head_commit_id = null alone applies and would upsert a phantom
// library (verified on Cassandra 5.0.9). Every creation path writes
// created_at. It never overwrites an existing HEAD. Before this primitive the two
// initializers (InitializeLibraryFS, SyncHandler.createInitialCommit) wrote
// head_commit_id unconditionally after a session-consistency read, and a
// datacenter whose replica had not yet seen a HEAD another datacenter had
// published by CAS could revert it (ISSUE-LIBRARY-INITIAL-HEAD-CONCURRENCY-01,
// multi-DC reversion variant; PC-0 §3.4). A conditional update from that
// blind datacenter is rejected by the Paxos round and reports the real HEAD,
// which this function hands back to the caller.
//
// The commit row for commitID (and its root fs_object) must already exist so
// a HEAD that wins can never point at a missing commit. commitID must be
// unique per attempt (the callers mix a UUID into it) so a KNOWN_LOSER can
// attribute its own commit row. On InitialHeadApplied this also refreshes the
// derived libraries_by_id head and the admin projection row (same
// CAS-then-derived-sync window as UpdateLibraryHead; TECHNICAL-DEBT 19.f).
//
// Returns (headCommitID, outcome, err). headCommitID is the canonical HEAD
// whenever err is nil: commitID on InitialHeadApplied, the other writer's
// head otherwise. Callers must not treat InitialHeadUnknown as a loss.
func (h *FSHelper) InitializeLibraryHeadIfUnset(orgID, repoID, commitID string, now time.Time) (string, InitialHeadOutcome, error) {
	casState := map[string]interface{}{}
	applied, err := h.db.Session().Query(`
		UPDATE libraries SET head_commit_id = ?, root_commit_id = ?, size_bytes = ?, file_count = ?, updated_at = ?
		WHERE org_id = ? AND library_id = ?
		IF head_commit_id = null AND created_at != null
	`, commitID, commitID, int64(0), int64(0), now, orgID, repoID).
		SerialConsistency(db.LibraryHeadSerialConsistency).
		MapScanCAS(casState)
	var headCommitID string
	var outcome InitialHeadOutcome
	if err != nil {
		headCommitID, outcome, err = resolveInitialHeadAmbiguity(repoID, commitID, err, func() (string, bool, error) {
			return h.confirmLibraryHeadCommitVisible(orgID, repoID, commitID)
		})
	} else {
		headCommitID, outcome, err = classifyInitialHeadCAS(applied, casState, commitID)
	}
	if err != nil {
		if errors.Is(err, ErrLibraryHeadNotFound) || errors.Is(err, ErrLibraryHeadUninitializable) {
			// The CAS definitively did not apply for a reason unrelated to
			// any other writer (no row, or a row this server never leaves in
			// this shape) — ownership of commitID is fully attributable to
			// this attempt, unlike an ambiguous/UNKNOWN result, so its
			// commit row is not orphaned authority and can be discarded
			// (best effort) even though the library itself never
			// initialized. Without this, definitive rejections on the same
			// broken row (e.g. a retried client) each leave another
			// attempt-unique commit dangling now that ids are attempt-unique.
			if delErr := db.DeleteCommitIdentity(h.db.Session(), repoID, commitID); delErr != nil {
				log.Printf("[InitializeLibraryHead] WARNING: failed to discard unattributed commit %s for library %s after definitive rejection (best effort; row may dangle): %v", commitID, repoID, delErr)
			}
		}
		return "", "", err
	}
	if outcome != InitialHeadApplied {
		return headCommitID, outcome, nil
	}
	if err := h.syncLibraryHeadDerivedState(orgID, repoID); err != nil {
		// The canonical HEAD is already published; derived rows are
		// re-synced by every later HEAD advance. Do not report failure.
		log.Printf("[InitializeLibraryHead] WARNING: canonical head initialized for library %s but derived state sync failed: %v", repoID, err)
	}
	return headCommitID, InitialHeadApplied, nil
}

// commitRowVisible reports whether commits(repoID, commitID) is readable. A
// nil consistency reads at the session's configured level — exactly what
// GET /commit/:id does — so "visible" here means "servable by that endpoint".
func (h *FSHelper) commitRowVisible(repoID, commitID string, consistency *gocql.Consistency) (bool, error) {
	var found string
	query := h.db.Session().Query(`
		SELECT commit_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID)
	if consistency != nil {
		query = query.Consistency(*consistency)
	}
	err := query.Scan(&found)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// EnsureAdoptedHeadCommitVisible is the fail-closed half of adopting a HEAD
// another writer published: it is only correct to hand that HEAD to a
// client if the commit row behind it is readable HERE, at the session
// consistency GET /commit/:id uses. A datacenter that learned the HEAD from
// the Paxos round may still hold no local copy of the commit row. The check
// reads locally first; on a miss it reads the row at EACH_QUORUM, which pulls
// it through every datacenter's replica and lets read repair populate the
// local one, then re-reads locally. If the row is still not locally visible
// the adoption fails closed with ErrLibraryHeadCommitNotVisibleLocally.
func (h *FSHelper) EnsureAdoptedHeadCommitVisible(repoID, headCommitID string) error {
	visible, err := h.commitRowVisible(repoID, headCommitID, nil)
	if err != nil {
		return fmt.Errorf("%w: local read: %v", ErrLibraryHeadCommitNotVisibleLocally, err)
	}
	if visible {
		return nil
	}
	eachQuorum := gocql.EachQuorum
	if _, err := h.commitRowVisible(repoID, headCommitID, &eachQuorum); err != nil {
		return fmt.Errorf("%w: cross-datacenter read: %v", ErrLibraryHeadCommitNotVisibleLocally, err)
	}
	visible, err = h.commitRowVisible(repoID, headCommitID, nil)
	if err != nil {
		return fmt.Errorf("%w: local re-read: %v", ErrLibraryHeadCommitNotVisibleLocally, err)
	}
	if !visible {
		return fmt.Errorf("%w: commit %s", ErrLibraryHeadCommitNotVisibleLocally, headCommitID)
	}
	return nil
}

// SettleAdoptedInitialHead is the shared post-CAS step for an initializer
// that did not win: of those competing-head outcomes only a demonstrated
// KNOWN_LOSER may discard its own attempt-unique commit row (best effort,
// see DiscardLosingInitialCommit; definitive rejections discard theirs in
// InitializeLibraryHeadIfUnset instead),
// and the adopted HEAD must be locally servable. These are independent
// obligations — a demonstrated KNOWN_LOSER's own commit is attributable
// regardless of whether the winning HEAD happens to be visible here yet, so
// the discard attempt runs first and unconditionally; a stalled
// cross-datacenter visibility check must never suppress it (that previously
// left the loser's commit dangling for as long as the visibility check kept
// failing). UNKNOWN retains everything.
func (h *FSHelper) SettleAdoptedInitialHead(repoID, attemptCommitID, adoptedHead string, outcome InitialHeadOutcome) error {
	if ShouldDiscardLosingInitialCommit(outcome, attemptCommitID, adoptedHead) {
		DiscardLosingInitialCommit(h.db, repoID, attemptCommitID, adoptedHead)
	}
	return h.EnsureAdoptedHeadCommitVisible(repoID, adoptedHead)
}

// InitialCommitID derives an attempt-unique initial commit id: the salt is a
// fresh UUID so two attempts on the same library (even within the same
// second) never share a commit id, which is what makes a KNOWN_LOSER's
// discard attributable to its own row.
func InitialCommitID(repoID, rootFSID string, now time.Time) string {
	commitData := fmt.Sprintf("%s:%s:%d:%s", repoID, rootFSID, now.UnixNano(), uuid.NewString())
	sum := sha1.Sum([]byte(commitData))
	return hex.EncodeToString(sum[:])
}

// InitializeLibraryFS creates the empty root directory, initial commit, and
// publishes head_commit_id on a newly created library through
// InitializeLibraryHeadIfUnset. This MUST be called after inserting the
// library rows (libraries + libraries_by_id) so that file uploads work. If
// another writer initialized the same library first, that HEAD is kept and
// this call succeeds without changing it. Errors for which
// InitializationErrorForbidsRollback is true mean the library may already be
// published and must not be torn down by the caller.
func (h *FSHelper) InitializeLibraryFS(orgID, repoID, userID, repoName string) error {
	now := time.Now().UTC()
	emptyDirEntries := "[]"
	emptyDirData := fmt.Sprintf("%d\n%s", 1, emptyDirEntries)
	emptyDirHash := sha1.Sum([]byte(emptyDirData))
	rootFSID := hex.EncodeToString(emptyDirHash[:])
	headCommitID := InitialCommitID(repoID, rootFSID, now)
	emptyName := ""
	root, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), db.FSObjectProjection{
		LibraryID: repoID, FSID: rootFSID, ObjectType: "dir", ObjectName: &emptyName,
		DirectoryEntries: emptyDirEntries, MTime: now.Unix(),
	})
	if err != nil {
		return fmt.Errorf("authorize initial root fs object: %w", err)
	}
	commit, err := db.AuthorizeCommitProjection(context.Background(), h.db.Session(), db.CommitProjection{
		LibraryID: repoID, CommitID: headCommitID, RootFSID: rootFSID, CreatorID: userID,
		Description: "Initial commit", CreatedAt: now,
	})
	if err != nil {
		return fmt.Errorf("authorize initial commit: %w", err)
	}
	batch := h.db.Session().Batch(gocql.LoggedBatch)
	if err := db.AddAuthorizedFSObjectToBatch(batch, root); err != nil {
		return err
	}
	if err := db.AddAuthorizedCommitToBatch(batch, commit); err != nil {
		return err
	}
	if err := batch.Exec(); err != nil {
		return fmt.Errorf("failed to persist initial fs state: %w", err)
	}
	head, outcome, err := h.InitializeLibraryHeadIfUnset(orgID, repoID, headCommitID, now)
	if err != nil {
		return fmt.Errorf("failed to initialize library head: %w", err)
	}
	if outcome == InitialHeadApplied {
		return nil
	}
	log.Printf("[InitializeLibraryFS] library %s already has head %s (outcome=%s); keeping it", repoID, head, outcome)
	if err := h.SettleAdoptedInitialHead(repoID, headCommitID, head, outcome); err != nil {
		return fmt.Errorf("adopted existing library head %s: %w", head, err)
	}
	return nil
}

// DiscardLosingInitialCommit removes the attempt-unique commit row a
// KNOWN_LOSER initializer inserted before losing the conditional HEAD
// publish. Best effort only: a failed DELETE (or a crash before it) leaves a
// dangling empty-root commit that shares only the content-addressed empty
// directory with the winner; it is logged, not retried, and no durable
// witness exists (GC's treatment of dangling commits is
// ISSUE-GC-PHASE5-CASCADE-SHARED-FSOBJECTS-01). Never call it for an UNKNOWN
// outcome or for a commit id that is not unique to the losing attempt.
func DiscardLosingInitialCommit(database *db.DB, repoID, losingCommitID, winningHead string) {
	if losingCommitID == "" || losingCommitID == winningHead {
		return
	}
	if err := db.DeleteCommitIdentity(database.Session(), repoID, losingCommitID); err != nil {
		log.Printf("[InitializeLibraryHead] WARNING: failed to discard losing initial commit %s for library %s (best effort; row may dangle): %v", losingCommitID, repoID, err)
	}
}

// RemoveEntryFromList removes an entry by name from a list of entries
func RemoveEntryFromList(entries []FSEntry, name string) []FSEntry {
	result := make([]FSEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Name != name {
			result = append(result, entry)
		}
	}
	return result
}

// FindEntryInList finds an entry by name in a list of entries
func FindEntryInList(entries []FSEntry, name string) *FSEntry {
	for i := range entries {
		if entries[i].Name == name {
			return &entries[i]
		}
	}
	return nil
}

// UpdateEntryInList updates an entry's name in a list of entries
func UpdateEntryInList(entries []FSEntry, oldName, newName string) []FSEntry {
	result := make([]FSEntry, len(entries))
	for i, entry := range entries {
		if entry.Name == oldName {
			entry.Name = newName
		}
		result[i] = entry
	}
	return result
}

// AddEntryToList adds a new entry to a list of entries
func AddEntryToList(entries []FSEntry, entry FSEntry) []FSEntry {
	return append(entries, entry)
}

// copiedFileEntry builds the destination dirent for a copy/move of src, assigning a new
// fs_id (and possibly a new name) while preserving the fields that describe the file's
// content and its history: Mode, Size, MTime and Modifier. Copy/move does not change the
// content, so its "last modified" time and modifier identity are carried over instead of
// reset to now/the operator. This keeps file/detail consistent across same-repo copy,
// cross-library copy and the per-child recursive copy, and avoids the same file getting a
// different MTime depending on whether it was copied alone or inside its folder.
//
// A src whose Modifier is empty (only entries created before modifier stamping) yields an
// empty Modifier, so file/detail falls back to destination blame and credits the copier.
// Acceptable: such entries do not exist in production data (server is pre-deploy, no
// legacy-data compat is kept).
func copiedFileEntry(src FSEntry, newFSID, newName string) FSEntry {
	return FSEntry{
		Name:     newName,
		ID:       newFSID,
		Mode:     src.Mode,
		MTime:    src.MTime,
		Size:     src.Size,
		Modifier: src.Modifier,
	}
}

// GenerateUniqueName generates a unique name by appending " (1)", " (2)", etc.
// Pattern: "report.pdf" → "report (1).pdf" → "report (2).pdf"
func GenerateUniqueName(entries []FSEntry, baseName string) string {
	// Build set of existing names for fast lookup
	existing := make(map[string]bool, len(entries))
	for _, e := range entries {
		existing[e.Name] = true
	}

	if !existing[baseName] {
		return baseName
	}

	ext := path.Ext(baseName)
	nameWithoutExt := strings.TrimSuffix(baseName, ext)

	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s (%d)%s", nameWithoutExt, i, ext)
		if !existing[candidate] {
			return candidate
		}
	}
}

// GetHeadCommitID gets the current head commit ID for a library
func (h *FSHelper) GetHeadCommitID(repoID string) (string, error) {
	_, headCommitID, err := h.getCanonicalHeadCommit(repoID)
	if err != nil {
		return "", err
	}
	return headCommitID, nil
}

// CollectBlockIDsRecursive collects all block IDs from a directory tree recursively
func (h *FSHelper) CollectBlockIDsRecursive(repoID, fsID string) ([]string, error) {
	blockIDs, _, _, err := h.collectDirStats(repoID, fsID)
	return blockIDs, err
}

// resolveStoredBlockIDs maps external SHA-1 block IDs to the internal SHA-256 IDs
// stored in the blocks table. Resolution is strict (see BatchResolveBlockIDs):
// ref-count mutations MUST run on resolved IDs. Incrementing an unresolved SHA-1
// would INSERT a phantom SHA-1 row and leave the real SHA-256 block
// un-incremented; decrementing one is skipped harmlessly but leaks the real
// block. Interim fail-closed handling only — see
// ISSUE-REFCOUNT-RESOLVE-FAILCLOSED-01; the root fix lands with the ref_count
// counter→per-block redesign, not here.
func (h *FSHelper) resolveStoredBlockIDs(orgID, libraryID string, blockIDs []string) ([]string, error) {
	if len(blockIDs) == 0 {
		return nil, nil
	}
	representationID, err := db.ResolveBlockRepresentationID(h.db.Session(), orgID, libraryID)
	if err != nil {
		return nil, err
	}
	return streaming.BatchResolveBlockIDs(h.db, orgID, representationID, blockIDs)
}

// ResolveStoredBlockIDs maps external SHA-1 block IDs to the internal SHA-256
// block IDs stored in Cassandra. Callers that need block-liveness operations
// outside package v2 should resolve first and then stage/promote on the
// resulting internal IDs.
func (h *FSHelper) ResolveStoredBlockIDs(orgID, libraryID string, blockIDs []string) ([]string, error) {
	return resolveStoredBlockIDsFn(h, orgID, libraryID, blockIDs)
}

type freshInstallPreparation struct {
	result    db.InstallBlockMetadataResult
	submitted bool
	err       error
	transient bool
}

func isTransientFreshInstallPreparationError(err error) bool {
	if err == nil {
		return false
	}
	var requestErr gocql.RequestError
	if errors.As(err, &requestErr) {
		switch requestErr.Code() {
		case gocql.ErrCodeUnavailable, gocql.ErrCodeOverloaded, gocql.ErrCodeBootstrapping,
			gocql.ErrCodeReadTimeout, gocql.ErrCodeWriteTimeout,
			// Read_failure is a non-timeout replica-side failure during a READ, not a
			// semantic rejection like a syntax or invalid-query error. This step only
			// READS the library representation, and it runs before any INSTALL is
			// submitted while the same already-PUT target is still held -- so retrying
			// is safe and strictly better than deleting that target and failing the
			// whole upload for a recoverable Cassandra perturbation. WriteFailure is
			// deliberately NOT included: this step issues no write, so seeing one means
			// something other than the resolution read failed.
			gocql.ErrCodeReadFailure:
			return true
		}
	}
	for _, transient := range []error{
		gocql.ErrTimeoutNoResponse,
		gocql.ErrConnectionClosed,
		gocql.ErrNoConnections,
		gocql.ErrNoStreams,
		gocql.ErrNoHosts,
		gocql.ErrCannotFindHost,
		context.DeadlineExceeded,
	} {
		if errors.Is(err, transient) {
			return true
		}
	}
	return false
}

// prepareFreshBlockInstall resolves the mapping domain before the single-use
// INSTALL. Resolver retries retain the already-PUT target; INSTALL is submitted
// exactly once, only after preparation succeeds.
func prepareFreshBlockInstall(ctx context.Context, h *FSHelper, orgID, libraryID, blockID, sha1ID string, sizeBytes int, target BlockMaterializationTarget) freshInstallPreparation {
	var lastErr error
	for attempt := 1; attempt <= freshInstallPreparationAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return freshInstallPreparation{err: err}
		}
		representationID, err := resolveFreshInstallRepresentationFn(ctx, h, orgID, libraryID)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return freshInstallPreparation{err: ctxErr}
			}
			result := registerUploadedBlockInstallMetadataFn(ctx, h, orgID, representationID, blockID, sha1ID, sizeBytes, target)
			if !result.Submitted && result.Cause == nil {
				result.Cause = fmt.Errorf("%w: fresh install callback returned without submitting INSTALL for %s", db.ErrBlockMetadataPermanent, blockID)
			}
			return freshInstallPreparation{result: result, submitted: result.Submitted, err: result.Cause}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return freshInstallPreparation{err: ctxErr}
		}
		if errors.Is(err, gocql.ErrNotFound) || errors.Is(err, db.ErrLibraryDeleted) || !isTransientFreshInstallPreparationError(err) {
			return freshInstallPreparation{err: fmt.Errorf("%w: resolve block representation before fresh install for %s: %v", db.ErrBlockMetadataPermanent, blockID, err)}
		}
		lastErr = err
		if attempt < freshInstallPreparationAttempts {
			if waitErr := waitBeforeBlockMaterializationRetry(ctx, freshInstallRetryBackoffFn(attempt)); waitErr != nil {
				return freshInstallPreparation{err: waitErr}
			}
		}
	}
	return freshInstallPreparation{
		err:       fmt.Errorf("resolve block representation before fresh install for %s after %d attempts: %w", blockID, freshInstallPreparationAttempts, lastErr),
		transient: true,
	}
}

func cleanupFreshInstallTarget(ctx context.Context, blockID, reason string, target BlockMaterializationTarget) error {
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), freshInstallLoserCleanupTimeout)
	defer cancelCleanup()

	var cleanupErr error
	for attempt := 1; attempt <= freshInstallCleanupAttempts; attempt++ {
		if err := cleanupCtx.Err(); err != nil {
			cleanupErr = err
			break
		}
		cleanupErr = deleteFreshInstallLoserFn(cleanupCtx, target)
		if cleanupErr == nil {
			metrics.BlockUploadFreshPhysicalCleanupTotal.WithLabelValues("success", reason).Inc()
			return nil
		}
		if attempt < freshInstallCleanupAttempts {
			if err := waitBeforeBlockMaterializationRetry(cleanupCtx, freshInstallRetryBackoffFn(attempt)); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
				break
			}
		}
	}

	metrics.BlockUploadFreshPhysicalCleanupTotal.WithLabelValues("failure", reason).Inc()
	log.Printf("[RegisterUploadedBlock] WARNING: exact fresh cleanup leaked block %s at %s/%s reason=%s: %v", blockID, target.StorageClass, target.StorageKey, reason, cleanupErr)
	return cleanupErr
}

// RegisterUploadedBlock records freshly-uploaded block metadata plus a
// provisional reference that keeps the block alive through fs_object commit.
// The provisional reference remains until its TTL even after a permanent fs:
// reference is created, so an abandoned upload cannot leak the block forever.
// Liveness is row-based (no mutable counter), so a client retry that re-uploads
// the same block is naturally idempotent.
//
// blockID must already be the internal (SHA-256) ID. operationID must identify
// the specific upload/session flow that owns the provisional ref. The reference
// is written BEFORE the metadata read so that a concurrent GC
// claim-then-verify observes it.
//
// This helper does NOT wait out a GC delete fence. It reads the fence exactly
// once and, when it is active, returns the retryable ErrBlockDeleteInProgress
// immediately, leaving the provisional reference in place: the GC worker
// observes that reference and abandons the delete, and the outer
// store->materialize wrapper repeats the WHOLE cycle — re-PUTting the object
// after the fence clears. Absorbing the fence here (the old inner wait) is the
// F1 data-loss bug: GC could delete the physical object in the window while
// this helper still reported success, leaving metadata that points at nothing.
// No rollback is done on the fenced return; the provisional reference's TTL
// bounds any genuinely abandoned upload.
//
// The provisional reference and its GC expiry tracking are written in a single
// logged batch (F10). They used to be two writes with a compensating rollback on
// the second one's failure; a batch removes the split state instead of cleaning up
// after it, so storage/database I/O failures here are retryable while permanent
// identity failures are returned without a retry tag.
//
// Cassandra I/O in this helper is transient and tagged ErrBlockMaterializationTransient
// so the wrapper retries it inside its bounded budget instead of failing on the
// first timeout. A permanent metadata failure (db.ErrBlockMetadataPermanent) is
// returned untagged so it is not retried.
// RegisterUploadedBlockTarget materializes one exact store observation. A fresh
// target is single-use: an uncertain INSTALL is never retried here, while a
// proven loser may clean only the exact object this attempt PUT.
func (h *FSHelper) RegisterUploadedBlockTarget(ctx context.Context, orgID, libraryID, blockID, operationID string, sizeBytes int, target BlockMaterializationTarget, sha1ID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if target.FreshInstall {
		if target.Store == nil {
			return fmt.Errorf("%w: fresh block %s has no exact PUT store", db.ErrBlockMetadataPermanent, blockID)
		}
		if !config.IsCanonicalStorageClassName(target.StorageClass) {
			return fmt.Errorf("%w: fresh block %s has non-canonical storage class %q", db.ErrBlockMetadataPermanent, blockID, target.StorageClass)
		}
		if err := target.Store.ValidateMintedPhysicalLocator(blockID, target.StorageKey); err != nil {
			return fmt.Errorf("%w: fresh block %s has invalid minted locator %q: %v", db.ErrBlockMetadataPermanent, blockID, target.StorageKey, err)
		}
	}
	referrer := db.BlockReferrerForUpload(operationID)
	expiresAt := time.Now().UTC().Add(time.Duration(db.ProvisionalBlockReferenceTTLSeconds) * time.Second)

	if err := registerUploadedBlockAddProvisionalRefFn(h, orgID, blockID, referrer, libraryID, target.StorageClass, expiresAt); err != nil {
		// One logged batch: the reference and its GC tracking either both landed or
		// neither did, so there is no half-written state to compensate for and a
		// plain transient retry is safe.
		if errors.Is(err, db.ErrBlockMetadataPermanent) {
			return fmt.Errorf("add provisional block reference for %s: %w", blockID, err)
		}
		return fmt.Errorf("%w: add provisional block reference for %s: %w", ErrBlockMaterializationTransient, blockID, err)
	}

	deleteFenceActive, err := registerUploadedBlockFenceActiveFn(h, orgID, blockID)
	if err != nil {
		return fmt.Errorf("%w: read block delete fence for %s: %w", ErrBlockMaterializationTransient, blockID, err)
	}
	if deleteFenceActive {
		return fmt.Errorf("%w: block %s is currently fenced by GC delete", ErrBlockDeleteInProgress, blockID)
	}

	if target.FreshInstall {
		preparation := prepareFreshBlockInstall(ctx, h, orgID, libraryID, blockID, sha1ID, sizeBytes, target)
		if !preparation.submitted {
			cleanupErr := cleanupFreshInstallTarget(ctx, blockID, "preinstall_failed", target)
			if cleanupErr != nil {
				// Do not expose the outer retry sentinel while this exact unsubmitted
				// object still survives; a retry could mint another incarnation.
				return errors.Join(preparation.err, fmt.Errorf("exact pre-install cleanup for block %s failed: %w", blockID, cleanupErr))
			}
			if preparation.transient {
				return fmt.Errorf("%w: %w", ErrBlockMaterializationTransient, preparation.err)
			}
			return preparation.err
		}
		result := preparation.result
		switch result.Outcome {
		case db.InstallBlockMetadataApplied:
			return nil
		case db.InstallBlockMetadataKnownLost:
			if result.Canonical.StorageClass == target.StorageClass && result.Canonical.StorageKey == target.StorageKey {
				return fmt.Errorf("canonical install returned contradictory known-lost outcome for block %s; proposed object retained", blockID)
			}
			cleanupErr := cleanupFreshInstallTarget(ctx, blockID, "known_lost", target)
			// Same rule as the conclusively-unsubmitted pre-INSTALL branch: a failed
			// exact cleanup does not authorize an outer remint while that target
			// survives. The retryable sentinel sends the driver back to the initial
			// phase, which is the only phase that mints, so granting it on top of a
			// known-dead object that is still in the store is how one failure becomes
			// two orphans.
			//
			// This holds even when KnownLost names a DIFFERENT canonical tuple. That
			// proves a winner existed at classification time, but the next probe is an
			// ordinary read of `blocks`, not the SERIAL settlement that observed it --
			// and this codebase already refuses to assume those agree. That assumption
			// is exactly what ErrBlockCanonicalStateNotVisible exists to reject: the
			// confirmation phase treats a rowless read of a row it knows was installed
			// as convergence, never as permission to mint. Relying here on the
			// visibility the confirmation phase declines to rely on would be
			// inconsistent, so the rule is uniform: object survived -> no retry
			// authority.
			//
			// The cost is failing a rare request whose block may already be durable --
			// but only when the physical cleanup ALSO failed, and the client's own
			// retry starts from a fresh probe. That is cheaper than answering a failed
			// delete by immediately authorizing another incarnation.
			if cleanupErr != nil {
				return errors.Join(result.Cause, fmt.Errorf("exact known-lost cleanup for block %s failed; its object survives, so no outer remint is authorized: %w", blockID, cleanupErr))
			}
			lostErr := fmt.Errorf("%w: fresh install for block %s lost canonical race", ErrBlockMaterializationTransient, blockID)
			if result.Cause != nil {
				return errors.Join(lostErr, result.Cause)
			}
			return lostErr
		case db.InstallBlockMetadataIdentityContradiction:
			contradictionErr := fmt.Errorf("single-use canonical install identity contradiction for block %s; proposed object retained", blockID)
			if result.Cause != nil {
				return errors.Join(contradictionErr, result.Cause)
			}
			return contradictionErr
		default:
			ambiguousErr := fmt.Errorf("canonical install outcome is ambiguous for block %s; proposed object retained", blockID)
			if result.Cause != nil {
				return errors.Join(ambiguousErr, result.Cause)
			}
			return ambiguousErr
		}
	}

	if err := registerUploadedBlockRepairMetadataFn(h, orgID, libraryID, blockID, sha1ID, sizeBytes, target); err != nil {
		switch {
		case errors.Is(err, db.ErrBlockRepairBlocked):
			metrics.BlockUploadRepairMetadataTotal.WithLabelValues("blocked").Inc()
			return fmt.Errorf("%w: block %s repair is fenced by GC", ErrBlockDeleteInProgress, blockID)
		case errors.Is(err, db.ErrBlockRepairAuthorityChanged):
			metrics.BlockUploadRepairMetadataTotal.WithLabelValues("stale").Inc()
			return fmt.Errorf("%w: block %s repair authority changed: %w", ErrBlockMaterializationTransient, blockID, err)
		case errors.Is(err, db.ErrBlockMetadataPermanent):
			metrics.BlockUploadRepairMetadataTotal.WithLabelValues("invalid").Inc()
			// Deterministically irrecoverable (invariant/identity violation): return
			// as-is so the wrapper does NOT retry it.
			return fmt.Errorf("repair block metadata for %s: %w", blockID, err)
		default:
			metrics.BlockUploadRepairMetadataTotal.WithLabelValues("error").Inc()
			return fmt.Errorf("%w: repair block metadata for %s: %w", ErrBlockMaterializationTransient, blockID, err)
		}
	}
	metrics.BlockUploadRepairMetadataTotal.WithLabelValues("applied").Inc()
	return nil
}

// RegisterFSObjectBlockReferences creates the permanent reference rows for every
// block held by an fs_object. A reference row exists iff the fs_object exists in
// fs_objects, so block liveness == "some live fs_object contains this block".
//
// These are the PERMANENT references, promoted only after the owning fs_object
// row has been persisted. During the publish race liveness is held by the
// provisional publish-attempt refs (StagePublishAttemptReferences); this call
// runs in the promote step once the fs_object exists, so it fails closed if the
// row is missing (errFSObjectNotPersistedForBlockReferences) rather than
// silently creating orphan permanent references.
//
// Block IDs are resolved to internal SHA-256 IDs first and the resolution is
// strict (fail-closed): if any ID cannot be resolved, no reference is written and
// the caller must abort the commit. Re-registering the same (block, fs_object)
// is idempotent.
func (h *FSHelper) RegisterFSObjectBlockReferences(orgID, libraryID, fsID string, blockIDs []string) error {
	if len(blockIDs) == 0 {
		return nil
	}
	exists, err := registerFSObjectBlockReferencesFSObjectExistsFn(h, libraryID, fsID)
	if err != nil {
		return fmt.Errorf("verify fs_object %s/%s exists before adding block references: %w", libraryID, fsID, err)
	}
	if !exists {
		return fmt.Errorf("attach block references to fs_object %s/%s: %w", libraryID, fsID, errFSObjectNotPersistedForBlockReferences)
	}
	resolved, err := resolveStoredBlockIDsFn(h, orgID, libraryID, blockIDs)
	if err != nil {
		return fmt.Errorf("resolve block IDs before referencing fs_object %s/%s: %w", libraryID, fsID, err)
	}
	referrer := db.BlockReferrerForFSObject(libraryID, fsID)
	for _, blockID := range resolved {
		if err := registerFSObjectBlockReferencesAddReferenceFn(h, orgID, blockID, referrer, libraryID); err != nil {
			return fmt.Errorf("add fs_object block reference (block %s, fs_object %s/%s): %w", blockID, libraryID, fsID, err)
		}
	}
	return nil
}

func (h *FSHelper) fsObjectExists(repoID, fsID string) (bool, error) {
	var existingFSID string
	err := h.db.Session().Query(`
		SELECT fs_id FROM fs_objects WHERE library_id = ? AND fs_id = ? LIMIT 1
	`, repoID, fsID).Scan(&existingFSID)
	if err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return existingFSID != "", nil
}

// collectDirStats recursively collects block IDs, total size in bytes, and file count
// for a directory tree rooted at the given fs_object.
func (h *FSHelper) collectDirStats(repoID, fsID string) (blockIDs []string, totalSize int64, fileCount int64, err error) {
	if fsID == emptyFSID {
		return nil, 0, 0, nil
	}
	var objType string
	var dirEntries string
	var blockIDsList []string
	var sizeBytes int64

	err = h.db.Session().Query(`
		SELECT obj_type, dir_entries, block_ids, size_bytes FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, fsID).Scan(&objType, &dirEntries, &blockIDsList, &sizeBytes)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("fs_object not found: %w", err)
	}

	if objType == "file" || objType == "" {
		return blockIDsList, sizeBytes, 1, nil
	}

	// Directory: recurse into children
	var entries []FSEntry
	if dirEntries != "" && dirEntries != "[]" {
		if err := json.Unmarshal([]byte(dirEntries), &entries); err != nil {
			return nil, 0, 0, fmt.Errorf("invalid directory data: %w", err)
		}
	}

	for _, entry := range entries {
		if entry.ID == emptyFSID && !isDirectoryEntry(&entry) {
			fileCount++
			continue
		}
		childBlocks, childSize, childCount, err := h.collectDirStats(repoID, entry.ID)
		if err != nil {
			continue
		}
		blockIDs = append(blockIDs, childBlocks...)
		totalSize += childSize
		fileCount += childCount
	}
	return blockIDs, totalSize, fileCount, nil
}

func buildFileFSObjectID(blockIDs []string, size int64) (string, error) {
	// Calculate fs_id as SHA-1 of the EXACT JSON that will be returned by pack-fs
	// Seafile format: {"block_ids":[...],"size":N,"type":1,"version":1} (alphabetical key order)
	// CRITICAL: The hash MUST match what the client receives, or it can't store the object
	// CRITICAL: Must use map[string]interface{} which serializes keys alphabetically.
	// Using a struct would change field order and break hash matching.
	fsContent := map[string]interface{}{
		"version":   1,
		"type":      1, // SEAF_METADATA_TYPE_FILE
		"block_ids": blockIDs,
		"size":      size,
	}
	fsContentJSON, err := json.Marshal(fsContent)
	if err != nil {
		return "", fmt.Errorf("failed to marshal fs content: %w", err)
	}
	hash := sha1.Sum(fsContentJSON)
	return hex.EncodeToString(hash[:]), nil
}

type pendingPublishedFile struct {
	fsID             string
	name             string
	size             int64
	externalBlockIDs []string
	internalBlockIDs []string
	cleanupOwnerID   string
	cleanupCreatedAt time.Time
	cleanupOrgID     string
	cleanupAttemptID string
}

func pendingPublishedFileFSIDs(pendingFiles []*pendingPublishedFile) []string {
	fsIDs := make([]string, 0, len(pendingFiles))
	for _, pending := range pendingFiles {
		if pending == nil {
			continue
		}
		fsIDs = append(fsIDs, pending.fsID)
	}
	return fsIDs
}

func pendingPublishedFileInternalBlockIDs(pendingFiles []*pendingPublishedFile) []string {
	blockIDs := make([]string, 0, len(pendingFiles))
	for _, pending := range pendingFiles {
		if pending == nil {
			continue
		}
		blockIDs = append(blockIDs, pending.internalBlockIDs...)
	}
	return blockIDs
}

func newPendingPublishedFile(name string, blockIDs []string, size int64) (*pendingPublishedFile, error) {
	fsID, err := buildFileFSObjectID(blockIDs, size)
	if err != nil {
		return nil, err
	}
	return &pendingPublishedFile{
		fsID:             fsID,
		name:             name,
		size:             size,
		externalBlockIDs: append([]string(nil), blockIDs...),
		cleanupOwnerID:   uuid.NewString(),
		cleanupCreatedAt: time.Now().UTC(),
	}, nil
}

func (h *FSHelper) prepareFileFSObjectForPublish(repoID, name string, size int64, blockIDs []string) (*pendingPublishedFile, error) {
	pending, err := newPendingPublishedFile(name, blockIDs, size)
	if err != nil {
		return nil, err
	}
	return pending, nil
}

func (h *FSHelper) stagePendingPublishedFiles(orgID, repoID, attemptID string, pendingFiles []*pendingPublishedFile) error {
	stagedBlockIDs := make([]string, 0)
	rollbackStagedRefs := func(blockIDs []string, stageErr error) error {
		if len(blockIDs) == 0 {
			return stageErr
		}
		if cleanupErr := stagePendingPublishedFilesRemoveReferencesFn(h.db, orgID, attemptID, blockIDs); cleanupErr != nil {
			return errors.Join(stageErr, fmt.Errorf("rollback staged publish-attempt refs for %s: %w", attemptID, cleanupErr))
		}
		return stageErr
	}
	for _, pending := range pendingFiles {
		if pending == nil {
			continue
		}

		pending.internalBlockIDs = nil
		resolved, err := stagePendingPublishedFilesResolveFn(h, orgID, repoID, pending.externalBlockIDs)
		if err != nil {
			return rollbackStagedRefs(stagedBlockIDs, fmt.Errorf("stage publish-attempt block references for fs_object %s: resolve block IDs: %w", pending.fsID, err))
		}
		resolved = db.NormalizeBlockIDs(resolved)
		pending.internalBlockIDs = append([]string(nil), resolved...)
		pending.cleanupOrgID = orgID
		pending.cleanupAttemptID = attemptID
		if err := stagePendingPublishedFilesPersistFn(h, repoID, pending); err != nil {
			return rollbackStagedRefs(stagedBlockIDs, fmt.Errorf("persist pending fs_object %s: %w", pending.fsID, err))
		}
		if err := stagePendingPublishedFilesAddReferencesFn(h.db, orgID, repoID, attemptID, resolved); err != nil {
			rollbackIDs := append(append([]string(nil), stagedBlockIDs...), pending.internalBlockIDs...)
			return rollbackStagedRefs(rollbackIDs, fmt.Errorf("stage publish-attempt block references for fs_object %s: %w", pending.fsID, err))
		}

		stagedBlockIDs = append(stagedBlockIDs, pending.internalBlockIDs...)
	}

	return nil
}

func (h *FSHelper) promotePendingPublishedFiles(orgID, repoID, attemptID string, pendingFiles []*pendingPublishedFile) error {
	var promoteErr error
	for _, pending := range pendingFiles {
		if pending == nil {
			continue
		}
		if err := db.PromotePublishAttemptReferences(h.db, orgID, attemptID, pending.internalBlockIDs, func() error {
			return h.RegisterFSObjectBlockReferences(orgID, repoID, pending.fsID, pending.externalBlockIDs)
		}); err != nil {
			promoteErr = errors.Join(promoteErr, fmt.Errorf("promote file fs_object %s: %w", pending.fsID, err))
		}
	}
	return promoteErr
}

func (h *FSHelper) copyFSObjectToLibraryForPublish(srcRepoID, dstRepoID, fsID string) (string, []*pendingPublishedFile, error) {
	if fsID == emptyFSID {
		return fsID, nil, nil
	}
	// Read the source fs_object
	var objType, objName, dirEntries string
	var blockIDs []string
	var seafileBlockIDs []string
	var sizeBytes int64
	var mtime int64

	err := h.db.Session().Query(`
		SELECT obj_type, obj_name, dir_entries, block_ids, seafile_block_ids_sha1, size_bytes, mtime
		FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, srcRepoID, fsID).Scan(&objType, &objName, &dirEntries, &blockIDs, &seafileBlockIDs, &sizeBytes, &mtime)
	if err != nil {
		return "", nil, fmt.Errorf("source fs_object not found (library=%s, fs_id=%s): %w", srcRepoID, fsID, err)
	}

	if objType == "file" || objType == "" {
		// prepareFileFSObjectForPublish derives the copied fs_id from the SHA-1 list,
		// so pass the external SHA-1 ids (seafile_block_ids_sha1), not the internal
		// SHA-256 block_ids — staging re-resolves them back to SHA-256.
		externalIDs, ok := seafileFSObjectBlockIDs(blockIDs, seafileBlockIDs)
		if !ok {
			return "", nil, fmt.Errorf("source fs_object %s has SHA-256 block_ids without seafile_block_ids_sha1; cannot derive a Seafile fs_id", fsID)
		}
		pendingFile, err := h.prepareFileFSObjectForPublish(dstRepoID, objName, sizeBytes, externalIDs)
		if err != nil {
			return "", nil, fmt.Errorf("failed to prepare copied file fs_object: %w", err)
		}
		return pendingFile.fsID, []*pendingPublishedFile{pendingFile}, nil
	}

	var entries []FSEntry
	if dirEntries != "" && dirEntries != "[]" {
		if err := json.Unmarshal([]byte(dirEntries), &entries); err != nil {
			return "", nil, fmt.Errorf("invalid directory data: %w", err)
		}
	}

	newEntries := make([]FSEntry, len(entries))
	pendingFiles := make([]*pendingPublishedFile, 0)
	for i, entry := range entries {
		newChildFSID, childPendingFiles, err := h.copyFSObjectToLibraryForPublish(srcRepoID, dstRepoID, entry.ID)
		pendingFiles = append(pendingFiles, childPendingFiles...)
		if err != nil {
			return "", pendingFiles, fmt.Errorf("failed to copy child %q: %w", entry.Name, err)
		}
		newEntries[i] = copiedFileEntry(entry, newChildFSID, entry.Name)
	}

	newDirFSID, err := h.CreateDirectoryFSObject(dstRepoID, newEntries)
	if err != nil {
		return "", pendingFiles, fmt.Errorf("failed to copy directory fs_object: %w", err)
	}

	return newDirFSID, pendingFiles, nil
}

func (h *FSHelper) createPendingPublishedFileRow(repoID string, pending *pendingPublishedFile) error {
	if h == nil || h.db == nil {
		return fmt.Errorf("failed to create tracked fs_object: database not available")
	}
	if pending == nil || pending.fsID == "" {
		return fmt.Errorf("failed to create tracked fs_object: pending file missing fs_id")
	}
	if pending.cleanupOwnerID == "" || pending.cleanupCreatedAt.IsZero() || pending.cleanupOrgID == "" || pending.cleanupAttemptID == "" {
		return fmt.Errorf("failed to create tracked fs_object: pending file metadata is incomplete")
	}
	if err := h.db.UpsertPendingPublishedFSObjectOwner(repoID, pending.fsID, pending.cleanupOwnerID, pending.cleanupCreatedAt, pending.cleanupOrgID, pending.cleanupAttemptID, pending.internalBlockIDs); err != nil {
		return fmt.Errorf("failed to create tracked fs_object: %w", err)
	}
	if err := h.createFileFSObjectRow(repoID, pending.fsID, pending.name, pending.size, pending.internalBlockIDs, pending.externalBlockIDs); err != nil {
		cleanupErr := cleanupPendingPublishedFileOwnerAttempt(h.db, repoID, pending)
		if cleanupErr != nil {
			return errors.Join(fmt.Errorf("failed to create tracked fs_object: %w", err), cleanupErr)
		}
		return fmt.Errorf("failed to create tracked fs_object: %w", err)
	}
	return nil
}

// seafileFSObjectBlockIDs returns the SHA-1 (Seafile-boundary) block-id list for an
// fs_object given its internal block_ids and seafile_block_ids_sha1 columns. After
// the writer flip block_ids holds SHA-256 and seafile_block_ids_sha1 holds the SHA-1
// the client needs; pre-flip rows have SHA-1 in block_ids and an empty SHA-1 column,
// so fall back to block_ids.
//
// ok is false (fail-closed guard) when the SHA-1 column is empty AND block_ids holds
// a non-40-hex (SHA-256) id — the dangerous post-flip state where SHA-256 block_ids
// were written without the SHA-1 column; using those would derive a wrong fs_id.
// Mirrors seafileServeBlockIDs in the api package (kept local to avoid an import
// cycle). See docs/SHA256-CANONICAL-BLOCK-IDS.md.
func seafileFSObjectBlockIDs(blockIDs, seafileSHA1 []string) ([]string, bool) {
	if len(seafileSHA1) > 0 {
		if len(seafileSHA1) != len(blockIDs) {
			return nil, false
		}
		for _, id := range seafileSHA1 {
			if !isHexN(id, 40) {
				return nil, false
			}
		}
		return seafileSHA1, true
	}
	for _, id := range blockIDs {
		if !isHexN(id, 40) {
			return nil, false
		}
	}
	return blockIDs, true
}

func isHexN(s string, n int) bool {
	s = strings.TrimSpace(s)
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validateCanonicalFSObjectBlockIDs(internalBlockIDs, seafileBlockIDsSHA1 []string) error {
	if len(internalBlockIDs) != len(seafileBlockIDsSHA1) {
		return fmt.Errorf("block id list length mismatch: internal=%d seafile=%d", len(internalBlockIDs), len(seafileBlockIDsSHA1))
	}
	for i := range internalBlockIDs {
		if !isHexN(internalBlockIDs[i], 64) {
			return fmt.Errorf("internal block id %d is not SHA-256", i)
		}
		if !isHexN(seafileBlockIDsSHA1[i], 40) {
			return fmt.Errorf("seafile block id %d is not SHA-1", i)
		}
	}
	return nil
}

// createFileFSObjectRow writes a file fs_object row in the SHA-256-canonical layout:
// block_ids holds the internal SHA-256 storage ids and seafile_block_ids_sha1 holds
// the external SHA-1 ids the desktop/mobile client needs (and which derive fs_id).
func (h *FSHelper) createFileFSObjectRow(repoID, fsID, name string, size int64, internalBlockIDs, seafileBlockIDsSHA1 []string) error {
	if err := validateCanonicalFSObjectBlockIDs(internalBlockIDs, seafileBlockIDsSHA1); err != nil {
		return fmt.Errorf("invalid canonical fs_object block ids: %w", err)
	}
	authorized, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), db.FSObjectProjection{
		LibraryID: repoID, FSID: fsID, ObjectType: "file", SizeBytes: size,
		FileLayout: db.FileStoragePairedCanonical, LogicalSHA1IDs: seafileBlockIDsSHA1,
		CanonicalSHA256IDs: internalBlockIDs, ObjectName: &name, MTime: time.Now().Unix(),
	})
	if err != nil {
		return fmt.Errorf("failed to authorize fs_object: %w", err)
	}
	if err := db.MaterializeAuthorizedFSObject(h.db.Session(), authorized); err != nil {
		return fmt.Errorf("failed to create fs_object: %w", err)
	}
	return nil
}
