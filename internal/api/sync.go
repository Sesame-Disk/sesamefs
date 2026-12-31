package api

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/Sesame-Disk/sesamefs/internal/db"
	"github.com/Sesame-Disk/sesamefs/internal/downloadadmission"
	"github.com/Sesame-Disk/sesamefs/internal/httputil"
	"github.com/Sesame-Disk/sesamefs/internal/metrics"
	"github.com/Sesame-Disk/sesamefs/internal/middleware"
	"github.com/Sesame-Disk/sesamefs/internal/storage"
	"github.com/Sesame-Disk/sesamefs/internal/streaming"
	"github.com/Sesame-Disk/sesamefs/internal/traffic"
	"github.com/aws/smithy-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

// ErrHeadConflict indicates that the HEAD was modified concurrently (CAS failure)
var ErrHeadConflict = fmt.Errorf("HEAD was modified concurrently")

var errSyncHeadAutoMergeConflict = errors.New("sync head auto-merge conflict")
var errSyncHeadRepairPending = errors.New("sync head publish pending background repair")
var errSyncHeadCASUncertain = errors.New("sync head CAS outcome uncertain")
var errSyncHeadPostCAS = errors.New("sync head post-CAS repair pending")
var errSeafileBlockIDsUnavailable = errors.New("seafile sha1 block ids unavailable")

type syncHeadConflictError struct {
	expectedHead string
	currentHead  string
}

func (e *syncHeadConflictError) Error() string {
	return fmt.Sprintf("%s: expected %s but found %s", ErrHeadConflict, e.expectedHead, e.currentHead)
}

func (e *syncHeadConflictError) Unwrap() error {
	return ErrHeadConflict
}

// SyncTokenCreator interface for creating sync tokens
type SyncTokenCreator interface {
	CreateSyncToken(orgID, repoID, userID, scope string) (string, error)
}

// SyncTokenValidator resolves a sync token string to its access metadata. The
// production TokenStore implements this; locked-files uses it to authenticate
// each per-repo token the desktop client sends in its request body.
type SyncTokenValidator interface {
	GetToken(tokenStr string, expectedType TokenType) (*AccessToken, bool)
}

// SyncAccountStatusChecker revalidates that the token's user/org are still
// active before a body-authenticated locked-files entry is honored.
// It is intentionally side-effect free: locked-files omits rejected entries
// per repo instead of writing a route-level HTTP error.
type SyncAccountStatusChecker func(userID, orgID string) error

// SyncHandler handles Seafile sync protocol operations
// These endpoints are used by the Seafile Desktop client for file synchronization
type SyncHandler struct {
	db             *db.DB
	storage        *storage.S3Store // Legacy single store
	storageManager *storage.Manager // Multi-backend storage manager
	config         *config.Config
	tokenCreator   SyncTokenCreator   // Token creator for download-info
	tokenValidator SyncTokenValidator // Validates per-repo tokens in locked-files bodies
	accountStatus  SyncAccountStatusChecker
	permMiddleware *middleware.PermissionMiddleware

	// repairSyncHeadDerivedStateIfDriftedFn is an optional test seam used by
	// unit tests to inject a canary repair failure without spinning up a
	// real DB. Production code leaves it nil; the idempotent fast-path then
	// falls back to repairSyncHeadDerivedStateIfDrifted.
	repairSyncHeadDerivedStateIfDriftedFn func(orgID, repoID, targetHead string) error

	// repairPublishedSyncCommitBlockDeltaFn is an optional test seam used by
	// unit tests to observe or fail the idempotent block-reference repair path
	// without a real DB session. Production code leaves it nil; the helper then
	// runs the real block-delta reconciliation.
	repairPublishedSyncCommitBlockDeltaFn func(orgID, repoID, targetHead string) error

	// finalizedBlockDeltas memoizes (repo, head) pairs whose sync block-reference
	// delta this process has fully finalized, so the idempotent retry path can skip
	// the costly full-tree repair. Nil-safe: a handler built without it just always
	// runs the full (idempotent) repair.
	finalizedBlockDeltas *syncFinalizedDeltaSet

	// blockRepresentationIDs memoizes immutable per-library representation IDs so
	// legacy SHA-1 sync reads do not re-read the libraries row on every block
	// request. A miss only falls back to the authoritative DB read.
	blockRepresentationIDs *syncBlockRepresentationIDCache

	// blockInflight bounds how many block uploads may hold a buffered body at
	// once, per user and across this process. Nil when disabled by configuration,
	// in which case sync_block_max_bytes is again only a per-request bound.
	blockInflight *syncBlockInflightLimiter

	// checkBlocksInflight bounds how many check-blocks requests may be resolving
	// metadata at once, per user and across this process (subcontract C / X11).
	// It is a separate instance from blockInflight, with its own capacity: the
	// two routes exhaust different resources, and one storming must not spend the
	// other's budget. Nil when disabled by configuration, in which case
	// check_blocks_max_ids is again only a per-request bound.
	checkBlocksInflight *syncAdmissionLimiter

	// downloadAdmission is the process-wide D coordinator shared with the other
	// download producers. GetBlock uses ProfileBlock; PutBlock and CheckBlocks
	// keep their separate B/C syncAdmissionLimiter budgets.
	downloadAdmission *downloadadmission.Coordinator
}

// NewSyncHandler creates a new sync protocol handler
func NewSyncHandler(database *db.DB, s3Store *storage.S3Store, storageManager *storage.Manager, cfg *config.Config, permMiddleware *middleware.PermissionMiddleware) *SyncHandler {
	return &SyncHandler{
		db:                     database,
		storage:                s3Store,
		storageManager:         storageManager,
		config:                 cfg,
		permMiddleware:         permMiddleware,
		finalizedBlockDeltas:   newSyncFinalizedDeltaSet(),
		blockRepresentationIDs: newSyncBlockRepresentationIDCache(),
		blockInflight:          newSyncBlockInflightLimiter(cfg),
		checkBlocksInflight:    newCheckBlocksInflightLimiter(cfg),
	}
}

// syncFinalizedDeltaShardCap bounds each generation of the finalized-delta memo.
// At most 2x this many entries are retained (current + previous generation), so
// memory stays capped without per-entry timestamps or a background sweeper.
const syncFinalizedDeltaShardCap = 4096

// syncBlockRepresentationIDCache bounds the number of memoized
// (org, repo)->representation_id entries. Representation IDs are immutable for a
// library in the current model, so eviction or restart can only cause an extra
// DB read, never a stale correctness bug.
const syncBlockRepresentationIDCacheCap = 4096

// syncFinalizedDeltaSet is a bounded, thread-safe set of "(repo, head) finalized"
// markers. It exists purely to let handleSyncHeadIdempotentSuccess skip the
// full-tree block-reference repair when this process already finalized the exact
// head. It is intentionally conservative: a missing entry just means the caller
// runs the full (idempotent) reconciliation, so eviction, restarts, and
// multi-instance deployments can never cause incorrect behavior — only an extra
// repair. Entries stay valid for as long as the commit remains the head, because
// finalized fs: references are permanent until a later head transition removes
// them (which also changes the head, so the idempotent path no longer matches).
type syncFinalizedDeltaSet struct {
	mu   sync.Mutex
	cur  map[string]struct{}
	prev map[string]struct{}
}

func newSyncFinalizedDeltaSet() *syncFinalizedDeltaSet {
	return &syncFinalizedDeltaSet{cur: make(map[string]struct{}, syncFinalizedDeltaShardCap)}
}

func (s *syncFinalizedDeltaSet) mark(repoID, commitID string) {
	if s == nil || repoID == "" || commitID == "" {
		return
	}
	key := repoID + ":" + commitID
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cur) >= syncFinalizedDeltaShardCap {
		s.prev = s.cur
		s.cur = make(map[string]struct{}, syncFinalizedDeltaShardCap)
	}
	s.cur[key] = struct{}{}
}

func (s *syncFinalizedDeltaSet) contains(repoID, commitID string) bool {
	if s == nil || repoID == "" || commitID == "" {
		return false
	}
	key := repoID + ":" + commitID
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.cur[key]; ok {
		return true
	}
	_, ok := s.prev[key]
	return ok
}

type syncBlockRepresentationIDCache struct {
	mu   sync.Mutex
	cur  map[string]string
	prev map[string]string
}

func newSyncBlockRepresentationIDCache() *syncBlockRepresentationIDCache {
	return &syncBlockRepresentationIDCache{cur: make(map[string]string, syncBlockRepresentationIDCacheCap)}
}

func (c *syncBlockRepresentationIDCache) get(orgID, repoID string) (string, bool) {
	if c == nil || orgID == "" || repoID == "" {
		return "", false
	}
	key := orgID + ":" + repoID
	c.mu.Lock()
	defer c.mu.Unlock()
	if value, ok := c.cur[key]; ok {
		return value, true
	}
	value, ok := c.prev[key]
	return value, ok
}

func (c *syncBlockRepresentationIDCache) put(orgID, repoID, representationID string) {
	if c == nil || orgID == "" || repoID == "" || representationID == "" {
		return
	}
	key := orgID + ":" + repoID
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cur) >= syncBlockRepresentationIDCacheCap {
		c.prev = c.cur
		c.cur = make(map[string]string, syncBlockRepresentationIDCacheCap)
	}
	c.cur[key] = representationID
}

func (h *SyncHandler) resolveSyncBlockRepresentationID(orgID, repoID string) (string, error) {
	if h == nil || h.db == nil {
		return db.PlainBlockRepresentationID, nil
	}
	if representationID, ok := h.blockRepresentationIDs.get(orgID, repoID); ok {
		return representationID, nil
	}
	representationID, err := db.ResolveBlockRepresentationID(h.db.Session(), orgID, repoID)
	if err != nil {
		return "", err
	}
	h.blockRepresentationIDs.put(orgID, repoID, representationID)
	return representationID, nil
}

// checkSyncPermission verifies the user has the required permission level on the library.
// Returns true if access is granted, false if denied (response already sent).
func (h *SyncHandler) checkSyncPermission(c *gin.Context, repoID string, required middleware.LibraryPermission) bool {
	if h.permMiddleware == nil {
		return true
	}
	if scope, ok := c.Get("api_key_scope"); ok {
		scopeStr, _ := scope.(string)
		switch required {
		case middleware.PermissionRW, middleware.PermissionCloudEdit, middleware.PermissionAdmin, middleware.PermissionOwner:
			if !apikeys.ScopeAllows(scopeStr, apikeys.ScopeReadWrite) {
				c.JSON(http.StatusForbidden, gin.H{"error": "insufficient api key scope"})
				c.Abort()
				return false
			}
		}
	}
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")
	hasAccess, err := h.permMiddleware.HasLibraryAccess(orgID, userID, repoID, required)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check permissions"})
		c.Abort()
		return false
	}
	if !hasAccess {
		c.JSON(http.StatusForbidden, gin.H{"error": "permission denied"})
		c.Abort()
		return false
	}
	return true
}

// SetTokenCreator sets the token creator for download-info endpoint. When the
// creator also implements SyncTokenValidator (the production TokenStore does),
// it doubles as the validator for per-repo tokens sent in locked-files request
// bodies — one wiring point keeps issuance and validation on the same store.
func (h *SyncHandler) SetTokenCreator(tc SyncTokenCreator) {
	h.tokenCreator = tc
	if v, ok := tc.(SyncTokenValidator); ok {
		h.tokenValidator = v
	}
}

// SetAccountStatusChecker injects the same repo-token account/org usability
// check the route-level sync auth middleware applies on :repo_id endpoints.
// The checker must be pure: locked-files treats rejection like any other
// per-entry validation failure and silently omits that repo from the result.
func (h *SyncHandler) SetAccountStatusChecker(checker SyncAccountStatusChecker) {
	h.accountStatus = checker
}

// SetDownloadAdmissionCoordinator makes the process-wide coordinator available
// for the D5 SyncHandler.GetBlock producer. PutBlock and CheckBlocks do not use
// this coordinator.
func (h *SyncHandler) SetDownloadAdmissionCoordinator(coordinator *downloadadmission.Coordinator) {
	h.downloadAdmission = coordinator
}

func (h *SyncHandler) lookupLibraryStorageClass(orgID, repoID string) (string, error) {
	if h == nil || h.db == nil || orgID == "" || repoID == "" {
		return "", nil
	}

	var storageClass string
	if err := h.db.Session().Query(`
		SELECT storage_class FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&storageClass); err != nil {
		return "", err
	}

	return storageClass, nil
}

var lookupLibraryStorageClassForSyncFn = func(h *SyncHandler, orgID, repoID string) (string, error) {
	return h.lookupLibraryStorageClass(orgID, repoID)
}

func (h *SyncHandler) resolvePreferredLibraryStorageClass(c *gin.Context, orgID, repoID string) (string, error) {
	libraryClass, err := lookupLibraryStorageClassForSyncFn(h, orgID, repoID)
	if err != nil {
		return "", fmt.Errorf("lookup library storage class: %w", err)
	}
	if h.storageManager != nil {
		configuredURL := ""
		if h.config != nil {
			configuredURL = h.config.Server.URL
		}
		return h.storageManager.ResolveStorageClass(httputil.GetRoutingHostname(c, configuredURL), libraryClass, "hot")
	}
	if libraryClass != "" {
		return libraryClass, nil
	}
	return "hot", nil
}

func (h *SyncHandler) resolveBlockLookupFallbackClass(c *gin.Context, orgID, repoID, storageClass string) (string, error) {
	preferredClass, err := h.resolvePreferredLibraryStorageClass(c, orgID, repoID)
	if err != nil {
		return "", err
	}
	if preferredClass != "" {
		return preferredClass, nil
	}
	if storageClass != "" {
		return storageClass, nil
	}
	return "hot", nil
}

func (h *SyncHandler) resolveBlockStoreForLookup(c *gin.Context, orgID, repoID, storageClass string) (*storage.BlockStore, string, error) {
	// Raw: the manager resolves the exact label, and a trimmed copy of it would
	// select a namespace under a name nothing ever stored.
	if h.storageManager != nil {
		if storageClass != "" {
			blockStore, err := h.storageManager.GetBlockStoreForOrg(orgID, storageClass)
			if err == nil {
				return blockStore, storageClass, nil
			}
			log.Printf("resolveBlockStoreForLookup: storage class %s unavailable: %v", storageClass, err)
		}

		fallbackClass, err := h.resolveBlockLookupFallbackClass(c, orgID, repoID, storageClass)
		if err != nil {
			return nil, fallbackClass, err
		}
		blockStore, actualClass, err := h.storageManager.GetHealthyBlockStoreForOrg(orgID, fallbackClass)
		if err != nil {
			return nil, fallbackClass, err
		}
		return blockStore, actualClass, nil
	}

	// Fallback: org-scoped store from the raw S3 store; never the org-less singleton.
	if h.storage != nil {
		bs, err := storage.NewOrgBlockStore(h.storage, "blocks/", orgID)
		if err != nil {
			return nil, storageClass, err
		}
		return bs, storageClass, nil
	}

	return nil, storageClass, fmt.Errorf("block storage not available")
}

func (h *SyncHandler) resolvePreferredBlockStore(c *gin.Context, orgID, repoID string) (*storage.BlockStore, string, error) {
	preferredClass, err := h.resolvePreferredLibraryStorageClass(c, orgID, repoID)
	if err != nil {
		return nil, preferredClass, err
	}
	if h.storageManager != nil {
		return h.storageManager.GetHealthyBlockStoreForOrg(orgID, preferredClass)
	}
	// Fallback: org-scoped store from the raw S3 store; never the org-less singleton.
	if h.storage != nil {
		bs, err := storage.NewOrgBlockStore(h.storage, "blocks/", orgID)
		if err != nil {
			return nil, preferredClass, err
		}
		return bs, preferredClass, nil
	}
	return nil, preferredClass, fmt.Errorf("block storage not available")
}

// formatSizeSeafile delegates to httputil.FormatSizeSeafile.
var formatSizeSeafile = httputil.FormatSizeSeafile
var syncBlockExistsFn = func(ctx context.Context, blockStore *storage.BlockStore, hash string) (bool, error) {
	return blockStore.BlockExists(ctx, hash)
}
var syncPutBlockDataFn = func(ctx context.Context, blockStore *storage.BlockStore, block *storage.BlockData) (string, error) {
	return blockStore.PutBlockData(ctx, block)
}
var syncPutBlockAutoDirectFn = func(ctx context.Context, blockStore *storage.BlockStore, storageKey string, data []byte) (string, error) {
	return blockStore.PutObjectAutoDirect(ctx, storageKey, data)
}
var syncProbeUploadedBlockReuseFn = v2.ProbeUploadedBlockReuse
var syncPrepareUploadedBlockProbeFn = v2.PrepareUploadedBlockProbe
var syncResolveNeedsPutBlockStoreFn = v2.ResolveNeedsPutBlockStoreForPhase
var syncPutBlockMaterializationTargetFn = func(ctx context.Context, database *db.DB, orgID, blockID string, target v2.BlockMaterializationTarget, data []byte, put func(context.Context, *storage.BlockStore, string, []byte) (string, error)) (string, error) {
	return v2.PutBlockMaterializationTarget(ctx, database, orgID, blockID, target, data, put, nil)
}
var syncEnsureReusableBlockPresentFn = v2.EnsureReusableBlockPresentForPhase
var registerUploadedBlockTargetAndMappingForSyncFn = v2.RegisterUploadedBlockTargetAndMapping
var syncRetryUploadedBlockMaterializationFn = v2.RetryUploadedBlockMaterializationPhasedContext
var syncNewCanonicalBlockReaderFn = streaming.NewCanonicalBlockReader
var syncNewCanonicalBlockCheckReaderFn = streaming.NewCanonicalBlockCheckReaderWithFanout

// The publication handshake seams. SeafHTTP already routes its stage/promote
// pair through equivalent vars (stageSeafHTTPPublishAttemptReferencesFn,
// promoteSeafHTTPPublishAttemptReferencesFn); sync did not, which is why no test
// could observe that one of its entry points promotes without establishing the
// handshake (R25 in docs/GC-X1-CLOSURE-OPTIONS.md). The normal stage/promote
// targets remain unchanged; published-head repair uses the same stage seam with
// its own attempt ID.
var stageSyncPublishAttemptReferencesFn = db.StagePublishAttemptReferences
var promoteSyncPublishAttemptReferencesFn = db.PromotePublishAttemptReferences
var newSyncPublishAttemptIDFn = uuid.NewString

// syncAfterHeadCASBeforeBlockFinalizeFn is a testable crash-window barrier.
// The production default is inert unless the explicitly opt-in integration
// failpoint is enabled and the request carries its test-only header.
var syncAfterHeadCASBeforeBlockFinalizeFn = func(c *gin.Context, repoID, commitID string) error {
	if os.Getenv(`SESAMEFS_SYNC_W2_CRASH_AFTER_HEAD_CAS_ONCE`) == `1` &&
		strings.TrimSpace(c.GetHeader(`X-SesameFS-Test-Crash-After-Head-CAS`)) == `1` {
		os.Exit(137)
	}
	return nil
}

// buildSyncCommitBlockDeltaFn lets a test supply the delta without a DB session,
// so the handshake property can be asserted over the real control flow of each
// entry point rather than over a reconstruction of it.
var buildSyncCommitBlockDeltaFn = func(h *SyncHandler, repoID, targetCommitID string) (syncCommitBlockDelta, error) {
	return h.buildSyncCommitBlockDelta(repoID, targetCommitID)
}

// resolveSyncBlockIDsPositionalFn preserves one output for every raw input,
// including distinct aliases that resolve to the same canonical block ID.
var resolveSyncBlockIDsPositionalFn = func(h *SyncHandler, orgID, repoID string, blockIDs []string) ([]string, error) {
	return h.resolveSyncBlockIDsPositional(orgID, repoID, blockIDs)
}

// syncGetBlockIDMappingFn is the legacy SHA-1 -> internal SHA-256 resolution
// used by check-blocks. It is a variable both for testing and because the
// context argument is the point: bulk resolution must be abandonable, and the
// contextless db.GetBlockIDMapping cannot be.
var syncGetBlockIDMappingFn = func(ctx context.Context, database *db.DB, orgID, representationID, externalID string) (string, bool, error) {
	return database.GetBlockIDMappingContext(ctx, orgID, representationID, externalID)
}

// syncTouchBlockLastAccessFn runs inside the D5 admission slot, so it takes the
// caller's context: without it a Cassandra stall would hold the slot for the
// gocql driver timeout rather than the configured preparation deadline. The
// write itself keeps its historical placement and best-effort semantics — the
// error is still ignored, and a cancelled context simply skips a bookkeeping
// update on a request that is no longer going to send a body.
var syncTouchBlockLastAccessFn = func(ctx context.Context, database *db.DB, orgID, blockID string, accessedAt time.Time) {
	_ = database.Session().Query(`
		UPDATE blocks SET last_accessed = ? WHERE org_id = ? AND block_id = ?
	`, accessedAt, orgID, blockID).WithContext(ctx).Exec()
}

// recordSyncBlockDownloadTrafficFn is the seam that makes block-GET accounting
// assertable. It is deliberately separate from the SeafHTTP download recorder so
// a test can stub one producer without intercepting the other.
var recordSyncBlockDownloadTrafficFn = func(status traffic.QuotaStatus, orgID, userID string, bytes int64) {
	if rec := traffic.Get(); rec != nil {
		traffic.RecordCheckedTransfer(rec, status, orgID, userID, traffic.SyncDownload, bytes)
	}
}

func isSyncCanonicalBlockNotFound(err error) bool {
	if errors.Is(err, streaming.ErrCanonicalBlockMetadataNotFound) {
		return true
	}

	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "NoSuchKey", "NotFound":
		return true
	default:
		return false
	}
}

// formatRelativeTimeHTML delegates to httputil.FormatRelativeTimeHTML.
var formatRelativeTimeHTML = httputil.FormatRelativeTimeHTML

// RegisterSyncRoutes registers the sync protocol routes
func (h *SyncHandler) RegisterSyncRoutes(router *gin.Engine, authMiddleware gin.HandlerFunc) {
	// Protocol version endpoint (no auth required)
	router.GET("/seafhttp/protocol-version", h.GetProtocolVersion)

	// Multi-repo head commits endpoint (for checking multiple repos at once)
	// NOTE: No auth middleware — the official Seafile fileserver registers this endpoint
	// without any token validation (confirmed in fileserver/sync_api.go v11.0.13).
	// The desktop client calls this every ~30s without any auth headers. The endpoint
	// only returns commit hashes; repo UUIDs are unguessable, so exposure is minimal.
	router.POST("/seafhttp/repo/head-commits-multi", h.GetHeadCommitsMulti)
	router.POST("/seafhttp/repo/head-commits-multi/", h.GetHeadCommitsMulti)

	// Folder permissions — no auth required. SeaDrive sends GET and POST to
	// /seafhttp/repo/folder-perm?repo_id=XXX without any auth token. The response
	// is always [] (no folder-level restrictions), so no auth is needed.
	// Registered before the wildcard group so Gin matches exactly.
	router.GET("/seafhttp/repo/folder-perm", h.GetFolderPerm)
	router.POST("/seafhttp/repo/folder-perm", h.GetFolderPerm)

	// Locked-files polling — no route-level auth middleware because this is a
	// multi-repo endpoint with no :repo_id in the path. It is still
	// authenticated per body entry via the repo token in that JSON payload.
	// Verified live against a genuine Seafile Pro 11.0.16 instance (2026-07-02):
	// only POST is accepted (GET 400s with an empty-body decode error there too).
	router.POST("/seafhttp/repo/locked-files", h.GetLockedFiles)
	router.POST("/seafhttp/repo/locked-files/", h.GetLockedFiles)

	// Sync protocol routes under /seafhttp/repo/
	repo := router.Group("/seafhttp/repo/:repo_id")
	repo.Use(authMiddleware)
	{
		// Commit operations
		repo.GET("/commit/HEAD", h.GetHeadCommit)
		repo.GET("/commit/:commit_id", h.GetCommit)
		repo.PUT("/commit/:commit_id", h.PutCommit)

		// Block operations
		repo.GET("/block/:block_id", h.GetBlock)
		repo.PUT("/block/:block_id", h.PutBlock)
		repo.POST("/check-blocks", h.CheckBlocks)
		repo.POST("/check-blocks/", h.CheckBlocks)

		// Filesystem operations
		repo.GET("/fs-id-list", h.GetFSIDList)
		repo.GET("/fs-id-list/", h.GetFSIDList)
		repo.GET("/fs/:fs_id", h.GetFSObject)
		repo.POST("/pack-fs", h.PackFS)
		repo.POST("/pack-fs/", h.PackFS)
		repo.POST("/recv-fs", h.RecvFS)
		repo.POST("/recv-fs/", h.RecvFS)
		repo.POST("/check-fs", h.CheckFS)
		repo.POST("/check-fs/", h.CheckFS)

		// Permission and quota
		repo.GET("/permission-check", h.PermissionCheck)
		repo.GET("/permission-check/", h.PermissionCheck)
		repo.GET("/quota-check", h.QuotaCheck)
		repo.GET("/quota-check/", h.QuotaCheck)

		// Update branch (for committing changes)
		repo.POST("/update-branch", h.UpdateBranch)
		repo.POST("/update-branch/", h.UpdateBranch)

		// Download info (for encrypted libraries)
		repo.GET("/download-info", h.GetDownloadInfo)
		repo.GET("/download-info/", h.GetDownloadInfo)
	}
}

// GetProtocolVersion returns the sync protocol version
// GET /seafhttp/protocol-version
func (h *SyncHandler) GetProtocolVersion(c *gin.Context) {
	// Seafile protocol version 2 is the current version used by desktop clients
	c.JSON(http.StatusOK, gin.H{
		"version": 2,
	})
}

// GetFolderPerm returns folder-level permission rules for a repository.
// GET/POST /seafhttp/repo/folder-perm
// SeaDrive calls this during sync to check if any sub-folders have restricted
// permissions. Wire format confirmed live against a genuine Seafile Pro 11.0.16
// instance (2026-07-02): POST body is a JSON array of {repo_id, token, ts} and
// the response is a JSON array, not an object — a repo with no folder-level
// restrictions is simply absent from the response (empty array overall). We
// have no folder-permission feature implemented yet, so every request gets
// that same "no restrictions anywhere" answer.
func (h *SyncHandler) GetFolderPerm(c *gin.Context) {
	c.JSON(http.StatusOK, []struct{}{})
}

// lockedFilesRequestEntry is one element of the JSON array the desktop/SeaDrive
// client POSTs to /seafhttp/repo/locked-files. Token is the per-repo sync token
// the client obtained from download-info; each entry is authenticated with it
// before any lock data is returned. Ts is the client's last-seen lock timestamp
// (accepted but unused — we always return current state; the client re-applies
// idempotently).
type lockedFilesRequestEntry struct {
	RepoID string `json:"repo_id"`
	Token  string `json:"token"`
	Ts     int64  `json:"ts"`
}

// maxLockedFilesRepos bounds how many per-repo entries a single locked-files
// request may carry. The desktop client sends one entry per synced library, so
// real requests stay far below this; the cap only exists so an abusive caller
// cannot turn one unauthenticated-route POST into thousands of token lookups.
const maxLockedFilesRepos = 500

// maxLockedFilesBodyBytes bounds the request body before JSON decoding starts.
// 500 entries of {repo_id, token, ts} fit comfortably under 256 KiB; without
// this, a caller could stream an arbitrarily large body into ShouldBindJSON
// on a route that carries no middleware limits.
const maxLockedFilesBodyBytes = 256 * 1024

// readLimitedRequestBody reads the request body with a hard byte cap. It swaps the
// body for an http.MaxBytesReader so an oversized body is never fully buffered in
// memory: on overflow it writes a 413 and returns ok=false; a plain read error
// becomes a 400. The caller MUST return immediately when ok is false — the response
// has already been written.
func readLimitedRequestBody(c *gin.Context, maxBytes int64) ([]byte, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	data, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large", "max_bytes": maxBytes})
			return nil, false
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return nil, false
	}
	return data, true
}

const emptySyncFSID40 = "0000000000000000000000000000000000000000"

// lockedFileEntry is one locked path within a repo's response entry.
type lockedFileEntry struct {
	Path string `json:"path"`
	ByMe bool   `json:"by_me"`
}

// lockedFilesResponseEntry is the per-repo answer.
type lockedFilesResponseEntry struct {
	RepoID      string            `json:"repo_id"`
	Ts          int64             `json:"ts"`
	LockedFiles []lockedFileEntry `json:"locked_files"`
}

type lockedFilesSeenKey struct {
	repoID string
	userID string
	orgID  string
}

// listRepoLocksFn is a test seam for db.ListRepoLocks, so unit tests can exercise
// GetLockedFiles without a real Cassandra session.
var listRepoLocksFn = func(h *SyncHandler, repoID string) ([]db.RepoLockedFile, error) {
	return db.ListRepoLocks(h.db.Session(), repoID)
}

var loadSyncFSObjectFn = func(h *SyncHandler, repoID, fsID string) (string, string, []string, error) {
	var objType string
	var dirEntries string
	var blockIDs []string
	err := h.db.Session().Query(`
		SELECT obj_type, dir_entries, block_ids FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, fsID).Scan(&objType, &dirEntries, &blockIDs)
	if err != nil {
		return "", "", nil, err
	}
	return objType, dirEntries, blockIDs, nil
}

var loadSyncFileBlockIDsFn = func(h *SyncHandler, repoID string, fileIDs []string) (map[string][]string, error) {
	return h.loadSyncFileBlockIDs(repoID, fileIDs)
}

// GetLockedFiles returns the currently locked paths for each requested repo.
// POST /seafhttp/repo/locked-files
// Registered without the route-level auth middleware because it is multi-repo
// (no :repo_id in the path) — but it is NOT unauthenticated: every body entry
// carries the per-repo sync token the client got from download-info, and lock
// data is only returned for entries whose token resolves to that same repo.
// Entries that fail validation are silently omitted, indistinguishable from
// "no locks", so the endpoint never confirms whether a guessed repo_id exists.
// Wire format confirmed live against a genuine Seafile Pro 11.0.16 instance
// (2026-07-02): a repo with no (visible) locks is omitted from the response
// array entirely, rather than included with an empty locked_files list.
// "by_me" compares the lock holder against the user the entry's token was
// issued to.
func (h *SyncHandler) GetLockedFiles(c *gin.Context) {
	body, ok := readLimitedRequestBody(c, maxLockedFilesBodyBytes)
	if !ok {
		return
	}

	var reqs []lockedFilesRequestEntry
	if err := json.Unmarshal(body, &reqs); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON array"})
		return
	}
	if len(reqs) > maxLockedFilesRepos {
		c.JSON(http.StatusBadRequest, gin.H{"error": "too many repos in request"})
		return
	}

	// Fail closed: without a validator there is no way to authenticate the
	// per-repo tokens, so no lock data may be returned at all.
	if h.tokenValidator == nil {
		c.JSON(http.StatusOK, []lockedFilesResponseEntry{})
		return
	}

	now := time.Now().Unix()
	seenRepoUsers := make(map[lockedFilesSeenKey]struct{}, len(reqs))
	respondedRepos := make(map[string]struct{}, len(reqs))
	result := make([]lockedFilesResponseEntry, 0, len(reqs))
	for _, req := range reqs {
		if req.RepoID == "" || req.Token == "" {
			continue
		}

		// Only a repo-level sync token may enumerate a repo's locks.
		// TokenTypeDownload is shared with path-scoped file-download tokens and
		// share-link tokens, and neither of those narrower grants should widen
		// into repo-wide lock visibility.
		//
		// This route has no :repo_id, so the binding is against the repository
		// named in this body entry rather than a route parameter — but the
		// accepted shape is the same one the route-level middleware enforces,
		// so both go through isRepositorySyncToken. Keeping one predicate means
		// a change to what counts as a sync credential cannot apply to one
		// surface and miss the other; this check previously spelled its source
		// clause as "not a link", which would have admitted any future source
		// value that the middleware's allowlist refuses.
		accessToken, valid := h.tokenValidator.GetToken(req.Token, TokenTypeSync)
		if !valid || !isRepositorySyncToken(accessToken, req.RepoID) {
			continue
		}
		// Dedupe repeated work for the same authenticated repo/user/org tuple
		// so identical duplicates do not repeat account checks or lock lookups.
		// Repo-level response dedupe stays separate: a later entry for the same
		// repo but a different authenticated user must still get a chance after
		// this one, because one token could fail account-status while the next
		// remains valid.
		seenKey := lockedFilesSeenKey{
			repoID: req.RepoID,
			userID: accessToken.UserID,
			orgID:  accessToken.OrgID,
		}
		if _, dup := seenRepoUsers[seenKey]; dup {
			continue
		}
		seenRepoUsers[seenKey] = struct{}{}

		if h.accountStatus != nil {
			if err := h.accountStatus(accessToken.UserID, accessToken.OrgID); err != nil {
				continue
			}
		}
		if _, dup := respondedRepos[req.RepoID]; dup {
			continue
		}

		locks, err := listRepoLocksFn(h, req.RepoID)
		if err != nil {
			// Auth/account validation failures are per-entry and omitted.
			// Lock backend failures are global fail-closed: omitting an
			// authorized repo here would falsely report "no locks".
			status := http.StatusInternalServerError
			message := "failed to list locked files"
			if errors.Is(err, db.ErrFileLockStatusUnavailable) {
				status = http.StatusServiceUnavailable
				message = "file lock status unavailable"
			}
			c.JSON(status, gin.H{"error": message})
			return
		}
		respondedRepos[req.RepoID] = struct{}{}
		if len(locks) == 0 {
			continue
		}
		entry := lockedFilesResponseEntry{
			RepoID:      req.RepoID,
			Ts:          now,
			LockedFiles: make([]lockedFileEntry, 0, len(locks)),
		}
		for _, lock := range locks {
			entry.LockedFiles = append(entry.LockedFiles, lockedFileEntry{
				Path: lock.Path,
				ByMe: strings.EqualFold(lock.LockedBy, accessToken.UserID),
			})
		}
		result = append(result, entry)
	}

	c.JSON(http.StatusOK, result)
}

// Commit represents a Seafile commit object
type Commit struct {
	CommitID       string  `json:"commit_id"`
	RepoID         string  `json:"repo_id"`
	RootID         string  `json:"root_id"`          // Root FS object ID
	ParentID       *string `json:"parent_id"`        // Parent commit ID (null for first commit)
	SecondParentID *string `json:"second_parent_id"` // For merge commits (null if none)
	Description    string  `json:"description"`
	Creator        string  `json:"creator"`
	CreatorName    string  `json:"creator_name"`
	Ctime          int64   `json:"ctime"`                      // Creation time (Unix timestamp)
	Version        int     `json:"version"`                    // Commit version (currently 1)
	RepoName       string  `json:"repo_name,omitempty"`        // Repository name
	RepoDesc       string  `json:"repo_desc"`                  // Repository description (always included, even when empty)
	RepoCategory   *string `json:"repo_category"`              // Repository category (null)
	NoLocalHistory int     `json:"no_local_history,omitempty"` // 1 = no local history (only if set)
	Encrypted      string  `json:"encrypted,omitempty"`        // "true" as string, not bool (Seafile compat)
	EncVersion     int     `json:"enc_version,omitempty"`
	Magic          string  `json:"magic,omitempty"`
	Key            string  `json:"key,omitempty"` // Seafile uses "key" not "random_key" in commit
}

// FSObject represents a Seafile filesystem object (file or directory)
type FSObject struct {
	Type     int        `json:"type"` // 1 = file, 3 = directory
	ID       string     `json:"id"`   // SHA-1 hash of contents
	Name     string     `json:"name,omitempty"`
	Mode     int        `json:"mode,omitempty"`      // Unix file mode
	Mtime    int64      `json:"mtime,omitempty"`     // Modification time
	Size     int64      `json:"size,omitempty"`      // File size
	BlockIDs []string   `json:"block_ids,omitempty"` // Block IDs for files
	Entries  *[]FSEntry `json:"dirents,omitempty"`   // Directory entries (pointer to distinguish nil from empty)
}

// FSEntry represents a directory entry
// CRITICAL: Field order MUST be alphabetical to match Seafile JSON format.
// Seafile uses alphabetical key ordering in JSON which affects fs_id hash computation.
type FSEntry struct {
	ID       string `json:"id"`   // FS object ID
	Mode     int    `json:"mode"` // Unix file mode (33188 = regular file, 16384 = directory)
	Modifier string `json:"modifier,omitempty"`
	Mtime    int64  `json:"mtime"`
	Name     string `json:"name"`
	Size     int64  `json:"size,omitempty"`
}

// CorrectedFSObject holds the computed fs_id and properly-formed JSON for an fs_object
type CorrectedFSObject struct {
	ComputedFSID  string // SHA-1 of properly ordered JSON
	StoredFSID    string // Original fs_id from database
	CorrectedJSON []byte // JSON with alphabetical keys and corrected child ids
}

// computeCorrectedObject recursively computes the correct fs_id for an fs_object
// It handles directories by first computing children's correct fs_ids and using those in dirents
// Returns nil if object not found
func (h *SyncHandler) computeCorrectedObject(repoID, storedFSID string, cache map[string]*CorrectedFSObject) (*CorrectedFSObject, error) {
	// Check cache first
	if cached, ok := cache[storedFSID]; ok {
		return cached, nil
	}

	// Query the fs_object
	var fsType string
	var size int64
	var entriesJSON string
	var blockIDs []string
	var seafileBlockIDs []string
	err := h.db.Session().Query(`
		SELECT obj_type, size_bytes, dir_entries, block_ids, seafile_block_ids_sha1 FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, storedFSID).Scan(&fsType, &size, &entriesJSON, &blockIDs, &seafileBlockIDs)

	if err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}

	var jsonObj map[string]interface{}

	if fsType == "dir" {
		// Parse entries and recursively compute children's correct fs_ids
		var dirents []map[string]interface{}
		if entriesJSON != "" && entriesJSON != "[]" {
			var entries []FSEntry
			if err := json.Unmarshal([]byte(entriesJSON), &entries); err != nil {
				return nil, err
			}
			for _, entry := range entries {
				// Recursively compute child's correct fs_id
				childCorrect, err := h.computeCorrectedObject(repoID, entry.ID, cache)
				if err != nil {
					return nil, err
				}
				childID := entry.ID // Default to stored if child not found
				if childCorrect != nil {
					childID = childCorrect.ComputedFSID
				}

				dirent := map[string]interface{}{
					"id":    childID, // Use COMPUTED child id
					"mode":  entry.Mode,
					"mtime": entry.Mtime,
					"name":  entry.Name,
				}
				if entry.Modifier != "" {
					dirent["modifier"] = entry.Modifier
				}
				if entry.Size > 0 {
					dirent["size"] = entry.Size
				}
				dirents = append(dirents, dirent)
			}
		} else {
			dirents = []map[string]interface{}{}
		}
		jsonObj = map[string]interface{}{
			"dirents": dirents,
			"type":    3,
			"version": 1,
		}
	} else {
		// File: no children to fix. The computed fs_id must match what the Seafile
		// client computes, which hashes the SHA-1 block-id list — so serialize the
		// SHA-1 list (seafile_block_ids_sha1), falling back to block_ids when empty.
		// See seafileServeBlockIDs.
		serveBlockIDs, ok := seafileServeBlockIDs(blockIDs, seafileBlockIDs)
		if !ok {
			log.Printf("[computeCorrectedObject] fs_object %s has SHA-256 block_ids without seafile_block_ids_sha1; cannot recompute a Seafile fs_id", storedFSID)
			return nil, errSeafileBlockIDsUnavailable
		}
		jsonObj = map[string]interface{}{
			"block_ids": serveBlockIDs,
			"size":      size,
			"type":      1,
			"version":   1,
		}
	}

	// Serialize and compute hash
	jsonBytes, err := json.Marshal(jsonObj)
	if err != nil {
		return nil, err
	}
	computedHash := sha1.Sum(jsonBytes)
	computedFSID := hex.EncodeToString(computedHash[:])

	result := &CorrectedFSObject{
		ComputedFSID:  computedFSID,
		StoredFSID:    storedFSID,
		CorrectedJSON: jsonBytes,
	}

	// Cache result
	cache[storedFSID] = result

	return result, nil
}

// buildFSIDMapping builds a complete mapping of computed→stored fs_ids for a repo tree
// Starting from a root stored fs_id, recursively computes all correct fs_ids
func (h *SyncHandler) buildFSIDMapping(repoID, rootStoredFSID string) (computedToStored map[string]string, storedToCorrected map[string]*CorrectedFSObject, err error) {
	computedToStored = make(map[string]string)
	storedToCorrected = make(map[string]*CorrectedFSObject)

	// Recursively compute all objects starting from root
	if err := h.collectCorrectedObjects(repoID, rootStoredFSID, storedToCorrected); err != nil {
		return nil, nil, err
	}

	// Build the reverse mapping
	for storedID, corrected := range storedToCorrected {
		computedToStored[corrected.ComputedFSID] = storedID
	}

	return computedToStored, storedToCorrected, nil
}

// collectCorrectedObjects recursively collects all corrected fs_objects
func (h *SyncHandler) collectCorrectedObjects(repoID, storedFSID string, cache map[string]*CorrectedFSObject) error {
	if storedFSID == "" || len(storedFSID) != 40 {
		return nil
	}
	if _, ok := cache[storedFSID]; ok {
		return nil // Already processed
	}

	// Compute this object (will recurse into children)
	_, err := h.computeCorrectedObject(repoID, storedFSID, cache)
	return err
}

// GetHeadCommit returns the HEAD commit for a repository
// GET /seafhttp/repo/:repo_id/commit/HEAD
func (h *SyncHandler) GetHeadCommit(c *gin.Context) {
	repoID := c.Param("repo_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Check if database is available
	if h.db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database not available"})
		return
	}

	// Get head commit from database
	var headCommitID string
	err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries
		WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&headCommitID)

	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		return
	}

	// No HEAD yet: initialize it CONDITIONALLY. createInitialCommit publishes
	// through the HEAD CAS domain (IF head_commit_id = null AND created_at !=
	// null, see v2.InitializeLibraryHeadIfUnset) and returns the
	// canonical HEAD either way, so a datacenter whose replica lags behind a
	// HEAD published elsewhere gets that real HEAD from the Paxos round
	// instead of overwriting it (ISSUE-LIBRARY-INITIAL-HEAD-CONCURRENCY-01).
	// A failure is reported as an error rather than as an empty HEAD.
	if headCommitID == "" {
		headCommitID, err = h.createInitialCommit(repoID, orgID, userID)
		if err != nil {
			log.Printf("GetHeadCommit: failed to initialize head for repo %s: %v", repoID, err)
			if errors.Is(err, v2.ErrLibraryHeadCommitNotVisibleLocally) || errors.Is(err, v2.ErrLibraryHeadPublicationUnknown) {
				c.Header("Retry-After", "1")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "library head initialization pending in this datacenter; retry"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to initialize library head"})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"is_corrupted":   0, // Seafile uses integer 0, not boolean false
		"head_commit_id": headCommitID,
	})
}

// createInitialCommit creates the first commit for an empty repository and
// publishes it as HEAD only if no HEAD exists yet. It returns the canonical
// HEAD: the new commit when this call initialized the library, or the HEAD
// another writer already published.
func (h *SyncHandler) createInitialCommit(repoID, orgID, userID string) (string, error) {
	now := time.Now().UTC()
	emptyDirEntries := "[]"
	emptyDirData := fmt.Sprintf("%d\n%s", 1, emptyDirEntries)
	emptyDirHash := sha1.Sum([]byte(emptyDirData))
	rootID := hex.EncodeToString(emptyDirHash[:])
	emptyName := ""
	root, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), db.FSObjectProjection{
		LibraryID: repoID, FSID: rootID, ObjectType: "dir", ObjectName: &emptyName,
		DirectoryEntries: emptyDirEntries, MTime: now.Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("authorize initial root fs object: %w", err)
	}
	if err := db.MaterializeAuthorizedFSObject(h.db.Session(), root); err != nil {
		return "", fmt.Errorf("failed to create root fs object: %w", err)
	}
	commitID := v2.InitialCommitID(repoID, rootID, now)
	commit, err := db.AuthorizeCommitProjection(context.Background(), h.db.Session(), db.CommitProjection{
		LibraryID: repoID, CommitID: commitID, RootFSID: rootID, CreatorID: userID,
		Description: "Initial commit", CreatedAt: now,
	})
	if err != nil {
		return "", fmt.Errorf("authorize initial commit: %w", err)
	}
	if err := db.MaterializeAuthorizedCommit(h.db.Session(), commit); err != nil {
		return "", fmt.Errorf("failed to create initial commit: %w", err)
	}
	fsHelper := v2.NewFSHelper(h.db)
	head, outcome, err := fsHelper.InitializeLibraryHeadIfUnset(orgID, repoID, commitID, now)
	if err != nil {
		return "", fmt.Errorf("failed to initialize library head: %w", err)
	}
	if outcome == v2.InitialHeadApplied {
		return head, nil
	}
	log.Printf("createInitialCommit: repo %s already has head %s (outcome=%s); keeping it", repoID, head, outcome)
	if err := fsHelper.SettleAdoptedInitialHead(repoID, commitID, head, outcome); err != nil {
		return "", fmt.Errorf("adopted existing library head %s: %w", head, err)
	}
	return head, nil
}

// sha1Hex returns the SHA1 hash of a string as hex (40 chars, Seafile compatible)
func sha1Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	// Return only first 40 chars to match Seafile's SHA-1 format
	return hex.EncodeToString(h[:20])
}

// GetCommit returns a specific commit object
// GET /seafhttp/repo/:repo_id/commit/:commit_id
func (h *SyncHandler) GetCommit(c *gin.Context) {
	repoID := c.Param("repo_id")
	commitID := c.Param("commit_id")
	orgID := c.GetString("org_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Query commit from database
	var commit Commit
	var parentID, rootID, description, creator string
	var ctime time.Time

	err := h.db.Session().Query(`
		SELECT commit_id, parent_id, root_fs_id, description, creator_id, created_at
		FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID).Scan(
		&commit.CommitID, &parentID, &rootID, &description, &creator, &ctime,
	)

	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "commit not found"})
		return
	}

	// Get library info for repo_name, repo_desc, and encryption info
	var repoName, repoDesc string
	var encrypted bool
	var encVersion int
	var magic, randomKey string
	h.db.Session().Query(`
		SELECT name, description, encrypted, enc_version, magic, random_key
		FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&repoName, &repoDesc, &encrypted, &encVersion, &magic, &randomKey)

	commit.RepoID = repoID

	// CRITICAL: Use the STORED root_fs_id from database, not a computed one
	// Computing a "corrected" fs_id breaks sync because the client requests
	// fs_objects using IDs that don't exist in the database.
	// The stored fs_id is what was originally created and matches database records.
	commit.RootID = rootID

	commit.Description = description
	// Seafile uses 40 zeros for creator ID format
	commit.Creator = strings.Repeat("0", 40)
	commit.CreatorName = creator + "@sesamefs.local"
	commit.Ctime = ctime.Unix()
	commit.Version = 1 // Seafile commit format version 1
	commit.RepoName = repoName
	commit.RepoDesc = "" // Seafile returns empty string in commit objects

	// Add encryption fields if library is encrypted
	if encrypted {
		commit.Encrypted = "true" // Seafile uses string "true" not boolean
		// Return enc_version 2 for Seafile client compatibility (we store 12 for dual-mode)
		commit.EncVersion = 2
		commit.Magic = magic
		commit.Key = randomKey // Seafile uses "key" in commit response
		// NOTE: no_local_history is NOT included by stock Seafile server
	}

	// Set pointer fields - null if empty, pointer to value otherwise
	if parentID == "" {
		commit.ParentID = nil
	} else {
		commit.ParentID = &parentID
	}
	commit.SecondParentID = nil // Always null for now

	// CRITICAL: Seafile returns empty string for repo_category, not null
	emptyCategory := ""
	commit.RepoCategory = &emptyCategory

	// Return commit as JSON
	c.JSON(http.StatusOK, commit)
}

func syncCQLTextValue(value interface{}) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", true
	case string:
		return typed, true
	case []byte:
		return string(typed), true
	default:
		return "", false
	}
}

type syncFSObjectIdentity struct {
	objType      string
	sizeBytes    int64
	dirEntries   string
	wireBlockIDs []string // Seafile SHA-1 IDs from the RecvFS payload.
}

type syncFSObjectRowState uint8

const (
	syncFSObjectRowPlaceholder syncFSObjectRowState = iota
	syncFSObjectRowComplete
	syncFSObjectRowConflict
)

var (
	errSyncFSObjectIdentityConflict    = errors.New("fs object identity conflict")
	errSyncFSObjectIdentityUnavailable = errors.New("fs object identity authority unavailable")
)

var storeSyncFSObjectFn = func(h *SyncHandler, repoID, fsID string, identity syncFSObjectIdentity) error {
	return h.storeSyncFSObject(repoID, fsID, identity)
}

func syncCommitParentIdentity(parentID *string) string {
	if parentID == nil {
		return ""
	}
	return *parentID
}

func syncCQLTextField(row map[string]interface{}, key string) (string, bool) {
	value, ok := row[key]
	if !ok || value == nil {
		return "", false
	}
	return syncCQLTextValue(value)
}

func syncCQLInt64Field(row map[string]interface{}, key string) (int64, bool) {
	value, ok := row[key]
	if !ok || value == nil {
		return 0, false
	}
	switch typed := value.(type) {
	case int64:
		return typed, true
	case int:
		return int64(typed), true
	case int32:
		return int64(typed), true
	case uint64:
		return int64(typed), true
	case uint:
		return int64(typed), true
	default:
		return 0, false
	}
}

func syncCQLStringSliceField(row map[string]interface{}, key string) ([]string, bool) {
	if !db.IdentitySourceValuePresent(row, key) {
		return nil, false
	}
	value := row[key]
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...), true
	case []interface{}:
		values := make([]string, len(typed))
		for i, item := range typed {
			text, ok := syncCQLTextValue(item)
			if !ok {
				return nil, false
			}
			values[i] = text
		}
		return values, true
	default:
		return nil, false
	}
}

func syncStringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// classifySyncFSObjectRow compares only immutable object fields. Metadata written
// by directory traversal (obj_name/full_path) is intentionally ignored,
// because it may exist before the child object arrives. For files, the logical
// Seafile identity is the SHA-1 list in seafile_block_ids_sha1 when present;
// block_ids is only the legacy fallback. Directories are identified by their
// exact dir_entries and never by block_ids.
func classifySyncFSObjectRow(row map[string]interface{}, expected syncFSObjectIdentity) syncFSObjectRowState {
	if db.IdentitySourceRowIsMetadataPlaceholder(row) {
		return syncFSObjectRowPlaceholder
	}
	storedType, hasType := syncCQLTextField(row, "obj_type")
	storedSize, hasSize := syncCQLInt64Field(row, "size_bytes")
	storedEntries, hasEntries := syncCQLTextField(row, "dir_entries")
	storedBlockIDs, hasBlockIDs := syncCQLStringSliceField(row, "block_ids")
	storedSeafileBlockIDs, hasSeafileBlockIDs := syncCQLStringSliceField(row, "seafile_block_ids_sha1")
	logicalBlockIDs, hasLogicalBlockIDs := storedBlockIDs, hasBlockIDs
	if hasSeafileBlockIDs {
		logicalBlockIDs, hasLogicalBlockIDs = storedSeafileBlockIDs, true
	}
	if !hasType {
		// Only a row with no semantic payload at all is a completable placeholder.
		if hasSize || hasEntries || hasBlockIDs || hasSeafileBlockIDs {
			return syncFSObjectRowConflict
		}
		return syncFSObjectRowPlaceholder
	}
	if storedType != expected.objType {
		return syncFSObjectRowConflict
	}
	switch expected.objType {
	case "file":
		if hasEntries || !hasSize || storedSize != expected.sizeBytes {
			return syncFSObjectRowConflict
		}
		// Cassandra can expose both nullable LIST columns as typed nil for a
		// valid zero-block file. The wire identity is still explicit: size zero
		// with an empty block list is a complete file, not a placeholder.
		if !hasLogicalBlockIDs && expected.sizeBytes == 0 && len(expected.wireBlockIDs) == 0 && !hasBlockIDs && !hasSeafileBlockIDs {
			return syncFSObjectRowComplete
		}
		if !hasLogicalBlockIDs || !syncStringSlicesEqual(logicalBlockIDs, expected.wireBlockIDs) {
			return syncFSObjectRowConflict
		}
	case "dir":
		if hasSize || hasBlockIDs || hasSeafileBlockIDs || !hasEntries || storedEntries != expected.dirEntries {
			return syncFSObjectRowConflict
		}
	default:
		return syncFSObjectRowConflict
	}
	return syncFSObjectRowComplete
}

// storeSyncFSObject verifies complete existing rows against their actual
// stored layout. A paired canonical row can satisfy Sync when its logical
// SHA-1 list matches; only an empty metadata placeholder is completed. Every
// semantic write is authorized by the global identity claim first.
func (h *SyncHandler) storeSyncFSObject(repoID, fsID string, identity syncFSObjectIdentity) error {
	existing, err := db.ReadFSObjectIdentitySourceRow(context.Background(), h.db.Session(), repoID, fsID)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return fmt.Errorf("read fs object %s: %w", fsID, err)
	}
	state := syncFSObjectRowPlaceholder
	if err == nil {
		state = classifySyncFSObjectRow(existing, identity)
	}
	switch state {
	case syncFSObjectRowComplete:
		storedType, _ := syncCQLTextField(existing, "obj_type")
		projection := db.FSObjectProjection{LibraryID: repoID, FSID: fsID, ObjectType: storedType}
		if storedType == "dir" {
			projection.DirectoryEntries, _ = syncCQLTextField(existing, "dir_entries")
		} else {
			projection.SizeBytes, _ = syncCQLInt64Field(existing, "size_bytes")
			storedBlocks, _ := syncCQLStringSliceField(existing, "block_ids")
			logical, hasPaired := syncCQLStringSliceField(existing, "seafile_block_ids_sha1")
			if hasPaired {
				projection.FileLayout = db.FileStoragePairedCanonical
				projection.LogicalSHA1IDs = logical
				projection.CanonicalSHA256IDs = storedBlocks
			} else {
				projection.FileLayout = db.FileStorageSHA1Only
				projection.LogicalSHA1IDs = storedBlocks
			}
		}
		outcome, verifyErr := db.VerifyFSObjectProjection(context.Background(), h.db.Session(), projection)
		if verifyErr != nil {
			if errors.Is(verifyErr, db.IdentityAuthorityUnavailable) {
				return fmt.Errorf("%w: verify existing fs object %s: %v", errSyncFSObjectIdentityUnavailable, fsID, verifyErr)
			}
			if errors.Is(verifyErr, db.IdentityAuthorityConflict) {
				return fmt.Errorf("%w: verify existing fs object %s: %v", errSyncFSObjectIdentityConflict, fsID, verifyErr)
			}
			return fmt.Errorf("verify existing fs object %s: %w", fsID, verifyErr)
		}
		if outcome != db.IdentityVerificationVerified {
			return fmt.Errorf("%w: existing fs object %s authority is %s", errSyncFSObjectIdentityConflict, fsID, outcome)
		}
		return nil
	case syncFSObjectRowConflict:
		return fmt.Errorf("%w: %s", errSyncFSObjectIdentityConflict, fsID)
	case syncFSObjectRowPlaceholder:
		// Continue and complete only the purely display-only placeholder below.
	default:
		return fmt.Errorf("%w: unsupported existing fs object state %d", errSyncFSObjectIdentityConflict, state)
	}
	projection := db.FSObjectProjection{
		LibraryID: repoID, FSID: fsID, ObjectType: identity.objType,
		SizeBytes: identity.sizeBytes, DirectoryEntries: identity.dirEntries,
		FileLayout: db.FileStorageSHA1Only, LogicalSHA1IDs: identity.wireBlockIDs,
		MTime: time.Now().Unix(),
	}
	if identity.objType == "dir" {
		projection.FileLayout = db.FileStorageLayoutInvalid
		projection.LogicalSHA1IDs = nil
	}
	authorized, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), projection)
	if err != nil {
		if errors.Is(err, db.IdentityAuthorityUnavailable) {
			return fmt.Errorf("%w: authorize fs object %s: %v", errSyncFSObjectIdentityUnavailable, fsID, err)
		}
		if errors.Is(err, db.IdentityAuthorityConflict) {
			return fmt.Errorf("%w: authorize fs object %s: %v", errSyncFSObjectIdentityConflict, fsID, err)
		}
		return fmt.Errorf("authorize fs object %s: %w", fsID, err)
	}
	if err := db.MaterializeAuthorizedFSObject(h.db.Session(), authorized); err != nil {
		return fmt.Errorf("store fs object %s: %w", fsID, err)
	}
	return nil
}

// PutCommit stores a new commit object or updates the HEAD pointer
// PUT /seafhttp/repo/:repo_id/commit/:commit_id
// PUT /seafhttp/repo/:repo_id/commit/HEAD?head=<commit_id> (update HEAD pointer)
func (h *SyncHandler) PutCommit(c *gin.Context) {
	repoID := c.Param("repo_id")
	commitID := c.Param("commit_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")
	if !h.checkSyncPermission(c, repoID, middleware.PermissionRW) {
		return
	}
	if commitID == "HEAD" {
		headCommitID := c.Query("head")
		if headCommitID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing head parameter"})
			return
		}
		h.handleSyncHeadPromotion(c, orgID, userID, repoID, headCommitID, "PutCommit HEAD")
		return
	}
	body, ok := readLimitedRequestBody(c, maxPutCommitBodyBytes)
	if !ok {
		return
	}
	var commit Commit
	if err := json.Unmarshal(body, &commit); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid commit format"})
		return
	}
	if commit.CommitID != "" && commit.CommitID != commitID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "commit ID mismatch"})
		return
	}
	parentID := ""
	if commit.ParentID != nil {
		parentID = *commit.ParentID
	}
	authorized, err := db.AuthorizeCommitProjection(context.Background(), h.db.Session(), db.CommitProjection{
		LibraryID: repoID, CommitID: commitID, ParentID: parentID, RootFSID: commit.RootID,
		CreatorID: userID, Description: commit.Description, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, db.IdentityAuthorityConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": "commit ID already maps to a different immutable projection"})
			return
		}
		log.Printf("PutCommit: identity authorization failed for %s in repo %s: %v", commitID, repoID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to authorize commit"})
		return
	}
	if err := db.MaterializeAuthorizedCommit(h.db.Session(), authorized); err != nil {
		log.Printf("PutCommit: failed to materialize authorized commit %s in repo %s: %v", commitID, repoID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store commit"})
		return
	}
	// HEAD promotion remains a separate protocol step.
	c.Status(http.StatusOK)
}

// GetBlock retrieves a block by ID
// GET /seafhttp/repo/:repo_id/block/:block_id
// Supports both SHA-1 (40 chars, Seafile legacy) and SHA-256 (64 chars, new clients)
func (h *SyncHandler) GetBlock(c *gin.Context) {
	repoID := c.Param("repo_id")
	externalID := c.Param("block_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Client-facing readers are strict: only hex SHA-1 or SHA-256 ids are valid.
	classifiedID, err := classifyClientReadableBlockID(externalID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid block id"})
		return
	}
	var internalID string

	if h.db != nil && classifiedID.isLegacySHA1 {
		representationID, err := h.resolveSyncBlockRepresentationID(orgID, repoID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block mapping"})
			return
		}
		mappedID, ok, err := h.db.GetBlockIDMapping(orgID, representationID, classifiedID.normalized)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block mapping"})
			return
		}
		if !ok || strings.TrimSpace(mappedID) == "" {
			c.JSON(http.StatusNotFound, gin.H{"error": "block not found"})
			return
		}
		internalID, err = normalizeResolvedInternalBlockID(mappedID)
		if err != nil {
			log.Printf("GetBlock: invalid mapped internal id for %s: %q", externalID, mappedID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block mapping"})
			return
		}
		log.Printf("GetBlock: resolved %s → %s\n", externalID, internalID)
	} else {
		internalID = classifiedID.normalized
	}

	lifecycle, ok := h.acquireSyncBlockDownloadAdmission(c, orgID, userID)
	if !ok {
		return
	}
	defer lifecycle.FinishHandler()
	preparationCtx := lifecycle.PreparationContext()

	var (
		blockSize  int64
		openReader func(context.Context) (io.ReadCloser, error)
	)
	if h.db != nil {
		var fallbackStore *storage.BlockStore
		var fallbackClass string
		if h.storageManager == nil {
			fallbackStore, fallbackClass, err = h.resolvePreferredBlockStore(c, orgID, repoID)
			if err != nil || fallbackStore == nil {
				lifecycle.ReleasePreparationError(err)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
				return
			}
		}
		reader, resolveErr := syncNewCanonicalBlockReaderFn(preparationCtx, h.db, h.storageManager, orgID, []string{internalID}, fallbackStore, fallbackClass)
		if resolveErr != nil {
			lifecycle.ReleasePreparationError(resolveErr)
			if errors.Is(resolveErr, streaming.ErrCanonicalBlockMetadataNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "block not found"})
			} else {
				log.Printf("GetBlock: failed to resolve canonical block %s (internal: %s): %v", externalID, internalID, resolveErr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block storage"})
			}
			return
		}
		blockSize, err = reader.GetBlockSize(preparationCtx, internalID)
		if err != nil {
			lifecycle.ReleasePreparationError(err)
			if isSyncCanonicalBlockNotFound(err) {
				log.Printf("GetBlock: block %s (internal: %s) not found: %v\n", externalID, internalID, err)
				c.JSON(http.StatusNotFound, gin.H{"error": "block not found"})
			} else {
				log.Printf("GetBlock: failed to size canonical block %s (internal: %s): %v\n", externalID, internalID, err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read block storage"})
			}
			return
		}
		openReader = func(ctx context.Context) (io.ReadCloser, error) {
			return reader.GetBlockReader(ctx, internalID)
		}
	} else {
		// Preserve the legacy no-metadata routed fallback.
		storageClass, resolveErr := h.resolveBlockLookupFallbackClass(c, orgID, repoID, "")
		if resolveErr != nil {
			lifecycle.ReleasePreparationError(resolveErr)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
			return
		}
		blockStore, _, resolveErr := h.resolveBlockStoreForLookup(c, orgID, repoID, storageClass)
		if resolveErr != nil || blockStore == nil {
			lifecycle.ReleasePreparationError(resolveErr)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
			return
		}
		blockSize, err = blockStore.GetBlockSize(preparationCtx, internalID)
		if err != nil {
			lifecycle.ReleasePreparationError(err)
			log.Printf("GetBlock: block %s (internal: %s) not found: %v\n", externalID, internalID, err)
			c.JSON(http.StatusNotFound, gin.H{"error": "block not found"})
			return
		}
		openReader = func(ctx context.Context) (io.ReadCloser, error) {
			return blockStore.GetBlockReader(ctx, internalID)
		}
	}

	// NOTE: For encrypted libraries, blocks are stored encrypted:
	// - Sync protocol: Client encrypts blocks locally before upload, server stores as-is
	// - Web uploads: Server encrypts blocks before storage
	// In both cases, blocks are returned as-is - NO re-encryption needed.
	// The client will decrypt using its locally-derived file key.

	// Quota pre-check: reject if download traffic quota exceeded.
	downloadTrafficStatus := traffic.QuotaStatus{Allowed: true}
	if checker := traffic.GetChecker(); checker != nil {
		// Bound to the preparation deadline: the quota lookup is Cassandra work
		// done inside the slot, so it must not outlive the admitted preparation
		// phase the way a context.Background() lookup would.
		downloadTrafficStatus, _ = checker.CheckTrafficQuotaContext(preparationCtx, orgID, userID, "download", blockSize)
		if !downloadTrafficStatus.Allowed {
			c.JSON(http.StatusForbidden, gin.H{"error": "download traffic quota exceeded"})
			return
		}
	}

	// Update last accessed time (if DB available) after quota and before the body.
	if h.db != nil {
		syncTouchBlockLastAccessFn(preparationCtx, h.db, orgID, internalID, time.Now())
	}

	streamCtx, err := lifecycle.StartStreaming()
	if err != nil {
		if !c.Writer.Written() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block download temporarily unavailable"})
		}
		return
	}

	blockReader, err := openReader(streamCtx)
	if err != nil {
		lifecycle.FailStreamError(syncBlockDownloadStreamCause(err))
		if !c.Writer.Written() {
			if h.db != nil && !isSyncCanonicalBlockNotFound(err) {
				log.Printf("GetBlock: failed to open canonical block %s (internal: %s): %v\n", externalID, internalID, err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read block storage"})
			} else {
				log.Printf("GetBlock: block %s (internal: %s) not found: %v\n", externalID, internalID, err)
				c.JSON(http.StatusNotFound, gin.H{"error": "block not found"})
			}
		}
		return
	}
	defer blockReader.Close()

	c.Header("Content-Type", "application/octet-stream")
	if blockSize > 0 {
		c.Header("Content-Length", strconv.FormatInt(blockSize, 10))
	}
	c.Status(http.StatusOK)

	bytesBefore := int64(c.Writer.Size())
	copied, copyErr := io.Copy(c.Writer, blockReader)
	bytesWritten := httputil.ResponseBytesSince(c.Writer, bytesBefore)
	if bytesWritten > 0 {
		recordSyncBlockDownloadTrafficFn(downloadTrafficStatus, orgID, userID, bytesWritten)
	}
	// A reader that reaches EOF early returns no error, so a short block would
	// otherwise be released as `completed` while the client received fewer bytes
	// than the Content-Length promised. Content addressing makes that divergence
	// extraordinary; the check is what turns that structural expectation into a
	// verified invariant instead of an assumption.
	if copyErr == nil && copied != blockSize {
		copyErr = fmt.Errorf("block size mismatch: streamed %d bytes, expected %d", copied, blockSize)
	}
	if copyErr != nil {
		lifecycle.FailStreamError(syncBlockDownloadStreamCause(copyErr))
		log.Printf("GetBlock: stream failed for %s (internal: %s) after %d bytes: %v\n", externalID, internalID, bytesWritten, copyErr)
	}
}

// acquireSyncBlockDownloadAdmission starts the shared D5 lifetime after the
// endpoint's authentication, permission, and cheap mapping gates have passed.
func (h *SyncHandler) acquireSyncBlockDownloadAdmission(c *gin.Context, orgID, userID string) (*httputil.DownloadAdmission, bool) {
	cfg := config.DownloadAdmissionConfig{}
	if h != nil && h.config != nil {
		cfg = h.config.DownloadAdmission
	}

	request := downloadadmission.AdmissionRequest{}
	if cfg.Enabled {
		var err error
		request, err = downloadadmission.NewAuthenticatedRequest(downloadadmission.ProfileBlock, orgID, userID)
		if err != nil {
			log.Printf("GetBlock: build download admission request: %v", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block download temporarily unavailable"})
			return nil, false
		}
	}

	lifecycle, reason, err := httputil.AcquireDownloadAdmission(c, h.downloadAdmission, cfg, request)
	if err != nil {
		log.Printf("GetBlock: acquire download admission: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block download temporarily unavailable"})
		return nil, false
	}
	if reason != "" {
		httputil.RenderDownloadAdmissionRefusal(c, h.downloadAdmission)
		return nil, false
	}
	return lifecycle, true
}

func syncBlockDownloadStreamCause(err error) downloadadmission.ReleaseCause {
	if err == nil {
		return downloadadmission.ReleaseResponseError
	}
	if errors.Is(err, streaming.ErrStreamResponse) {
		return downloadadmission.ReleaseResponseError
	}
	if errors.Is(err, context.Canceled) {
		return downloadadmission.ReleaseClientDisconnect
	}
	return downloadadmission.ReleaseStorageError
}

// Body-size bounds for the legacy/sync seafhttp routes. Before these, PutBlock and
// CheckBlocks read the whole request body with an unbounded io.ReadAll, so a client
// could drive memory use arbitrarily high with one oversized body or a huge id list
// (F12). The check-blocks caps bound both the raw body and the number of ids parsed
// from it; the block cap is now configuration, see syncBlockMaxBytes below.
const (
	maxCheckBlocksBodyBytes = 16 * 1024 * 1024 // 16 MiB

	// PutCommit, PackFS and CheckFS were the other three handlers still reading
	// an unbounded body (ISSUE-SYNC-UNBOUNDED-BODIES-01 / X9) — the same defect
	// F12 fixed for PutBlock/CheckBlocks. Plain consts, not configuration: a
	// commit object and an id list (PackFS/CheckFS request the same 40-char hex
	// fs-id shape check-blocks does) are small, protocol-shaped payloads, not a
	// variable-sized bulk payload like recv-fs below.
	maxPutCommitBodyBytes = 1 * 1024 * 1024  // 1 MiB
	maxPackFSBodyBytes    = 16 * 1024 * 1024 // 16 MiB, same shape as check-blocks
	maxCheckFSBodyBytes   = 16 * 1024 * 1024 // 16 MiB, same shape as check-blocks

	// minFSIDWireBytes is the smallest on-the-wire cost of one well-formed 40-hex
	// fs id, which the newline format sets: 40 characters plus one delimiter. JSON
	// is strictly less dense — each id is also quoted, so ~43 bytes — and therefore
	// cannot bind first; TestFSIDCapsCannotCutWellFormedBodies asserts both.
	//
	// Deriving the id caps below from the byte caps above makes them unreachable for
	// any well-formed body — 16 MiB cannot carry more ids than this — so they only
	// ever fire on degenerate input, which is precisely the amplification they exist
	// to stop and not a new limit on real clients.
	//
	// Without them, a body *under* the byte cap still expands ~17x: 16 MiB of bare
	// newlines becomes ~16.7M string headers (~268 MB). See parseBoundedIDList.
	minFSIDWireBytes = 41
	maxPackFSIDs     = maxPackFSBodyBytes / minFSIDWireBytes
	maxCheckFSIDs    = maxCheckFSBodyBytes / minFSIDWireBytes
)

// checkBlocksMaxIDs resolves the accepted id-count cap.
//
// The nil-config fallback is the package default rather than "unlimited", for
// the same reason as syncBlockMaxBytes: a handler without config is a wiring
// bug, and failing open here would restore the unbounded list the cap exists to
// prevent.
func (h *SyncHandler) checkBlocksMaxIDs() int {
	if h == nil || h.config == nil || h.config.SeafHTTP.CheckBlocksMaxIDs <= 0 {
		return config.DefaultCheckBlocksMaxIDs
	}
	return h.config.SeafHTTP.CheckBlocksMaxIDs
}

// checkBlocksLookupFanout resolves the per-request metadata concurrency. It
// bounds both lookup phases, so the node's aggregate budget is
// (check_blocks_max_inflight_per_node x this value) — the product validation
// enforces at boot.
func (h *SyncHandler) checkBlocksLookupFanout() int {
	if h == nil || h.config == nil || h.config.SeafHTTP.CheckBlocksLookupFanout <= 0 {
		return config.DefaultCheckBlocksLookupFanout
	}
	return h.config.SeafHTTP.CheckBlocksLookupFanout
}

// syncBlockMaxBytes resolves the per-request body cap for PutBlock.
//
// It used to be a 257 MiB constant derived from the web uploader's 256 MiB
// adaptive-chunk ceiling — the wrong domain: that ceiling governs browser
// chunking and never applied to this route. The 16 MiB default leaves ample
// headroom over the official client's 4 MiB CDC maximum and SesameFS's related
// 8 MiB server-side split; operators can raise it up to the validated ceiling.
//
// The nil-config fallback is the package default rather than something
// permissive: a handler without config is a wiring bug, and failing open here
// would restore the unbounded read F12 exists to prevent.
func (h *SyncHandler) syncBlockMaxBytes() int64 {
	if h == nil || h.config == nil || h.config.SeafHTTP.SyncBlockMaxBytes <= 0 {
		return config.DefaultSyncBlockMaxBytes
	}
	return h.config.SeafHTTP.SyncBlockMaxBytes
}

// syncRecvFSMaxBytes resolves the per-request body cap for RecvFS.
//
// Unlike maxPutCommitBodyBytes/maxPackFSBodyBytes/maxCheckFSBodyBytes above,
// this is configuration rather than a const: recv-fs carries a real batch of
// packed FS objects, not a small id list, and there is no measured client
// batch size or protocol-documented ceiling to anchor a fixed number on. The
// default is deliberately generous so it is unlikely to cut a legitimate large
// commit; an operator can raise it further without a code change.
//
// The nil-config fallback is the package default rather than something
// permissive, for the same reason as syncBlockMaxBytes: a handler without
// config is a wiring bug, and failing open here would restore the unbounded
// read this cap exists to prevent.
func (h *SyncHandler) syncRecvFSMaxBytes() int64 {
	if h == nil || h.config == nil || h.config.SeafHTTP.RecvFSMaxBytes <= 0 {
		return config.DefaultRecvFSMaxBytes
	}
	return h.config.SeafHTTP.RecvFSMaxBytes
}

func (h *SyncHandler) syncRecvFSMaxObjectBytes() int64 {
	if h == nil || h.config == nil || h.config.SeafHTTP.RecvFSMaxObjectBytes <= 0 {
		return config.DefaultRecvFSMaxObjectBytes
	}
	return h.config.SeafHTTP.RecvFSMaxObjectBytes
}

func (h *SyncHandler) syncRecvFSMaxInflatedBytes() int64 {
	if h == nil || h.config == nil || h.config.SeafHTTP.RecvFSMaxInflatedBytes <= 0 {
		return config.DefaultRecvFSMaxInflatedBytes
	}
	return h.config.SeafHTTP.RecvFSMaxInflatedBytes
}

// errRecvFSInflateLimit reports that a packed fs object would decompress past the
// limit it was given.
var errRecvFSInflateLimit = errors.New("recv-fs: decompressed object exceeds limit")

// inflateRecvFSObject decompresses one packed fs object without ever producing
// more than limit+1 bytes. If the object is larger than limit it returns
// errRecvFSInflateLimit, so a truncated object is never returned as a complete
// one. On any error the bytes already inflated are still returned so the caller
// can count them toward the batch total. Without that, a stream that inflates a
// lot and then fails its checksum would cost work without counting.
func inflateRecvFSObject(compressed []byte, limit int64) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	// Read one sentinel byte past limit to detect an oversized object. At
	// math.MaxInt64 (a valid configuration) limit+1 would overflow to a
	// negative count that reads nothing, so there no sentinel is added; no
	// object can be longer than that anyway.
	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	data, err := io.ReadAll(io.LimitReader(zr, readLimit))
	if int64(len(data)) > limit {
		return data, errRecvFSInflateLimit
	}
	return data, err
}

func (h *SyncHandler) syncBlockAdmittedLifetime() time.Duration {
	if h == nil || h.config == nil || h.config.SeafHTTP.SyncBlockAdmittedLifetime <= 0 {
		return config.DefaultSyncBlockAdmittedLifetime
	}
	return h.config.SeafHTTP.SyncBlockAdmittedLifetime
}

func (h *SyncHandler) checkBlocksAdmittedLifetime() time.Duration {
	if h == nil || h.config == nil || h.config.SeafHTTP.CheckBlocksAdmittedLifetime <= 0 {
		return config.DefaultCheckBlocksAdmittedLifetime
	}
	return h.config.SeafHTTP.CheckBlocksAdmittedLifetime
}

// syncAdmittedLifetime is one route's processing budget plus everything needed
// to report exceeding it. Like the admission limiter, the mechanism is shared
// between the block and check-blocks routes while the numbers and the series
// stay separate, so an operator can always tell which route ran out of time.
type syncAdmittedLifetime struct {
	duration             time.Duration
	timeouts             *prometheus.CounterVec
	deadlineUnsupported  prometheus.Counter
	unprotectedLogSample *rate.Sometimes
	logPrefix            string
	// noun names the work in client-facing messages ("block upload"), so a
	// timeout says which request died rather than "the request".
	// downstreamNoun names what timed out when the deadline came from a backend
	// rather than from this request's own budget, which is a different thing to
	// tell an operator reading a client log.
	noun           string
	downstreamNoun string
}

func (h *SyncHandler) syncBlockLifetime() syncAdmittedLifetime {
	return syncAdmittedLifetime{
		duration:             h.syncBlockAdmittedLifetime(),
		timeouts:             metrics.SyncPutBlockTimeoutsTotal,
		deadlineUnsupported:  metrics.SyncPutBlockReadDeadlineUnsupportedTotal,
		unprotectedLogSample: &syncPutBlockUnprotectedLogSample,
		logPrefix:            "[PutBlock]",
		noun:                 "block upload",
		downstreamNoun:       "block storage",
	}
}

func (h *SyncHandler) checkBlocksLifetime() syncAdmittedLifetime {
	return syncAdmittedLifetime{
		duration:             h.checkBlocksAdmittedLifetime(),
		timeouts:             metrics.SyncCheckBlocksTimeoutsTotal,
		deadlineUnsupported:  metrics.SyncCheckBlocksReadDeadlineUnsupportedTotal,
		unprotectedLogSample: &syncCheckBlocksUnprotectedLogSample,
		logPrefix:            "[CheckBlocks]",
		noun:                 "check-blocks request",
		downstreamNoun:       "check-blocks metadata lookup",
	}
}

var errSyncBlockAdmittedLifetime = errors.New("sync block admitted lifetime exceeded")

// beginSyncBlockAdmittedLifetime starts after admission so queue time does not
// consume the processing budget. Replacing the request context propagates the
// deadline to object-storage I/O; Cassandra callback boundaries also check it,
// while each already-running query remains bounded by the driver's required
// positive timeout.
//
// The request body needs a *connection* deadline, not only a context. Cancelling
// the context cannot interrupt a handler already parked inside a body read:
// net/http's body Read and Close share one mutex, so the reader holds it while
// waiting on the socket and any Close from another goroutine blocks behind it
// rather than unblocking it — and with server.read_timeout deliberately 0 (large
// uploads legitimately take minutes) nothing else would ever break the park. A
// stalled peer would hold its admission indefinitely, which is far more damaging
// now that the admission is a scarce resource: a handful of stalled but
// authenticated connections would deny block upload to every other client on the
// node. SetReadDeadline reaches the connection and makes the pending read fail,
// which is the only mechanism that actually bounds this.
//
// The server rearms its own read deadline at the start of every request on a
// keep-alive connection, so the deadline set here cannot leak into the next one.
func (h *SyncHandler) beginAdmittedLifetime(c *gin.Context, lt syncAdmittedLifetime) (func(), bool) {
	startedAt := time.Now()
	admittedDeadline := startedAt.Add(lt.duration)
	ctx, cancel := context.WithDeadlineCause(c.Request.Context(), admittedDeadline, errSyncBlockAdmittedLifetime)
	c.Request = c.Request.WithContext(ctx)
	effectiveDeadline, _ := ctx.Deadline()

	// Preserve a configured server deadline when its duration is already no
	// greater than the effective request budget. Otherwise an earlier inherited
	// request deadline must reach the socket; context cancellation alone cannot
	// interrupt net/http's blocked body read.
	serverDeadlineIsStronger := h != nil && h.config != nil && h.config.Server.ReadTimeout > 0 &&
		h.config.Server.ReadTimeout <= effectiveDeadline.Sub(startedAt)
	if !serverDeadlineIsStronger {
		if err := http.NewResponseController(c.Writer).SetReadDeadline(effectiveDeadline); err != nil {
			// On a real connection this is the whole guard failing, not a
			// degraded mode: without a socket deadline nothing can interrupt a
			// parked body read, so a stalled peer would hold its admission until
			// the process restarts. That is how a middleware wrapping c.Writer
			// without Unwrap() — gin-contrib/gzip is exactly such a wrapper —
			// would silently disarm subcontract B. Refuse the request instead,
			// loudly — drop the connection and increment a counter — rather than
			// a capacity leak nobody notices. A 503 is not deliverable here while
			// the unread body remains undrained without a socket deadline.
			if isServerHandledRequest(c.Request) {
				cancel()
				rejectAdmittedUnprotected(c, lt)
				return nil, false
			}
			// Synthetic writers (test recorders, exotic ResponseWriters) never
			// had a connection to begin with. Their bodies are ordinary readers
			// whose Close is not bound to net/http's read mutex, so closing on
			// cancellation genuinely does end them.
			return h.closeBodyOnCancel(c, ctx, cancel), true
		}
		return cancel, true
	}
	// An earlier server read timeout already owns the socket and is stricter, so
	// overwriting it would weaken the bound. Keep the body-close fallback for the
	// non-connection cases that still reach here.
	return h.closeBodyOnCancel(c, ctx, cancel), true
}

func (h *SyncHandler) closeBodyOnCancel(c *gin.Context, ctx context.Context, cancel context.CancelFunc) func() {
	body := c.Request.Body
	stopClose := context.AfterFunc(ctx, func() {
		if body != nil {
			_ = body.Close()
		}
	})
	return func() {
		stopClose()
		cancel()
	}
}

// isServerHandledRequest reports whether the request was dispatched by net/http's
// server, which is the only case that has a connection to put a deadline on.
// net/http sets LocalAddrContextKey on every served request; httptest recorders
// and hand-built contexts do not.
func isServerHandledRequest(r *http.Request) bool {
	if r == nil || r.Context() == nil {
		return false
	}
	return r.Context().Value(http.LocalAddrContextKey) != nil
}

// rejectAdmittedUnprotected ends a request whose admitted lifetime could not be
// installed on the connection.
//
// It drops the connection instead of answering 503, because a 503 here is not
// deliverable: the peer announced a body it has not finished sending, and
// net/http drains the unread remainder before the response reaches the socket.
// With no deadline installed, that drain is precisely the unbounded wait being
// refused — the handler would return, the admission would be released, and the
// server goroutine would still sit in the drain forever. Closing the connection
// is the only action that actually ends the situation, and the sync client
// classifies a dropped connection as a transient network error and retries,
// which is the same contract the unreachable 503 would have carried.
//
// The log is sampled: a middleware that broke the unwrap chain would otherwise
// make every affected request write a line.
func rejectAdmittedUnprotected(c *gin.Context, lt syncAdmittedLifetime) {
	lt.deadlineUnsupported.Inc()
	lt.unprotectedLogSample.Do(func() {
		log.Printf("%s dropping %s: the admitted-lifetime read deadline could not be installed on the connection, so a stalled body could hold this admission forever. A middleware is wrapping the response writer without implementing Unwrap(); sampled, see the read_deadline_unsupported_total series for this route", lt.logPrefix, lt.noun)
	})
	c.Abort()
	// gin.ResponseWriter embeds http.Hijacker, so this works even through a
	// wrapper that hid SetReadDeadline from us.
	if conn, _, err := c.Writer.Hijack(); err == nil {
		_ = conn.Close()
		return
	}
	// Nothing to hijack. Say something rather than nothing; if the peer has
	// already sent its whole body this is deliverable, and if it has not, this
	// is no worse than the silence.
	c.Header("Retry-After", "1")
	c.Header("Connection", "close")
	c.Request.Close = true
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": lt.noun + " cannot be time-bounded on this connection; retry"})
}

var (
	syncPutBlockUnprotectedLogSample    = rate.Sometimes{Interval: time.Minute}
	syncCheckBlocksUnprotectedLogSample = rate.Sometimes{Interval: time.Minute}
)

func rejectAdmittedTimeout(c *gin.Context, lt syncAdmittedLifetime, phase string, err error) bool {
	ctxErr := c.Request.Context().Err()
	if errors.Is(context.Cause(c.Request.Context()), errSyncBlockAdmittedLifetime) {
		lt.timeouts.WithLabelValues(phase).Inc()
		c.Header("Retry-After", "1")
		c.Header("Connection", "close")
		c.Request.Close = true
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": lt.noun + " timed out; retry"})
		return true
	}
	// netpoll may report the socket deadline just before the context timer runs.
	// net/http can also cancel the parent request context from that read error
	// before our child timer installs its cause, so this must precede ctxErr.
	// Limit it to body reads: storage transports have independent socket deadlines
	// and can return the same os sentinel while this request is otherwise healthy.
	if phase == "body" && errors.Is(err, os.ErrDeadlineExceeded) {
		lt.timeouts.WithLabelValues(phase).Inc()
		c.Header("Retry-After", "1")
		c.Header("Connection", "close")
		c.Request.Close = true
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": lt.noun + " read timed out; retry"})
		return true
	}
	// An inherited client deadline/disconnect gets no response: the peer has
	// already abandoned the request. Do not infer that from err alone because
	// storage transports have independent deadlines that can return the same
	// sentinel while the request itself is still healthy.
	if ctxErr != nil {
		c.Abort()
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		lt.timeouts.WithLabelValues(phase).Inc()
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": lt.downstreamNoun + " timed out; retry"})
		return true
	}
	return false
}

// readLimitedSyncBlockRequestBody reads an admitted body and, on failure,
// returns the SyncPutBlockRejectedTotal reason the caller should record. That
// reason is empty when the failure was already accounted elsewhere — a timeout
// counted under sync_put_block_timeouts_total, or a client that vanished and got
// no response — because folding those into "read_error" would make the size-cap
// versus read-failure dial read as malformed traffic during ordinary timeouts.
func readLimitedAdmittedRequestBody(c *gin.Context, lt syncAdmittedLifetime, maxBytes int64) ([]byte, string, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	data, err := io.ReadAll(c.Request.Body)
	if err == nil {
		return data, "", true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large", "max_bytes": maxBytes})
		return nil, "too_large", false
	}
	if rejectAdmittedTimeout(c, lt, "body", err) {
		return nil, "", false
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
	return nil, "read_error", false
}

// PutBlock stores a block
// PUT /seafhttp/repo/:repo_id/block/:block_id
// Supports both SHA-1 (40 chars, Seafile legacy) and SHA-256 (64 chars, new clients)
// Internally always stores blocks using SHA-256 for consistency
func (h *SyncHandler) PutBlock(c *gin.Context) {
	repoID := c.Param("repo_id")
	externalID := c.Param("block_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")
	hashType := c.DefaultQuery("hash_type", "") // Optional: "sha256" for new clients

	if !h.checkSyncPermission(c, repoID, middleware.PermissionRW) {
		return
	}

	log.Printf("PutBlock: externalID=%s, len=%d\n", externalID, len(externalID))

	// Quota pre-check: reject early on upload traffic; storage quota is enforced
	// only if this block is new after deduplication lookup.
	uploadTrafficStatus := traffic.QuotaStatus{Allowed: true}
	if checker := getAPIQuotaChecker(); checker != nil {
		contentLen := c.Request.ContentLength
		if contentLen > 0 {
			uploadTrafficStatus, _ = traffic.CheckTrafficQuotaWithChecker(checker, orgID, userID, "upload", contentLen)
			if !uploadTrafficStatus.Allowed {
				c.JSON(http.StatusForbidden, gin.H{"error": "upload traffic quota exceeded"})
				return
			}
		}
	}

	classifiedID, err := classifySyncUploadBlockID(externalID, hashType)
	if err != nil {
		log.Printf("PutBlock: invalid block id %q (hash_type=%q)\n", externalID, hashType)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid block id"})
		return
	}

	maxBlockBytes := h.syncBlockMaxBytes()

	// Reject an oversized block before reading it. The declared length is a fast
	// path for honest clients; the MaxBytesReader in readLimitedRequestBody is the
	// hard enforcement for a chunked or lying ContentLength.
	if c.Request.ContentLength > maxBlockBytes {
		metrics.SyncPutBlockRejectedTotal.WithLabelValues("too_large").Inc()
		log.Printf("PutBlock: declared body %d exceeds max %d for block %s\n", c.Request.ContentLength, maxBlockBytes, externalID)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "block too large", "max_bytes": maxBlockBytes})
		return
	}

	// Take an in-flight admission before anything buffers the body. Everything
	// above this point is a cheap rejection — no permission, an unparseable id,
	// an over-cap declared length — and none of it should wait for a slot or
	// consume one.
	//
	// The admission is held until the handler returns, not until the read
	// finishes: `data` stays live through hashing and the storage write, and that
	// whole span is what the memory bound covers.
	releaseInflight, admitted := h.acquireSyncBlockInflight(c, orgID, userID)
	if !admitted {
		return
	}
	defer releaseInflight()
	lifetime := h.syncBlockLifetime()
	endLifetime, protected := h.beginAdmittedLifetime(c, lifetime)
	if !protected {
		return
	}
	defer endLifetime()

	// Read block data (bounded per request; bounded in aggregate by the
	// admission above)
	data, rejectReason, ok := readLimitedAdmittedRequestBody(c, lifetime, maxBlockBytes)
	if !ok {
		// The body reader has already written 413 (over the cap), 503 (admitted
		// lifetime), or 400 (another read failure), and reports which of those is
		// a SyncPutBlockRejectedTotal reason. An empty reason means it was
		// already counted under a metric that fits it better.
		if rejectReason != "" {
			metrics.SyncPutBlockRejectedTotal.WithLabelValues(rejectReason).Inc()
		}
		return
	}

	// Observed after the read succeeds, so the histogram describes request bodies
	// that passed the size gate. Rejected oversize attempts are counted separately
	// above; mixing them in would bias the distribution used to size the cap.
	metrics.SyncPutBlockBodyBytes.Observe(float64(len(data)))

	log.Printf("PutBlock: received %d bytes for block %s\n", len(data), externalID)
	if rejectAdmittedTimeout(c, lifetime, "hash", c.Request.Context().Err()) {
		return
	}

	// Always compute SHA-256 as the internal storage ID
	sha256Hash := sha256.Sum256(data)
	internalID := hex.EncodeToString(sha256Hash[:])
	if rejectAdmittedTimeout(c, lifetime, "hash", c.Request.Context().Err()) {
		return
	}

	// Verify hash for SHA-256 clients
	if classifiedID.isDirectSHA256 && classifiedID.normalized != internalID {
		log.Printf("PutBlock: SHA-256 hash mismatch, expected %s got %s\n", externalID, internalID)
		c.JSON(http.StatusBadRequest, gin.H{"error": "block hash mismatch"})
		return
	}

	blockStore, storageClass, err := h.resolvePreferredBlockStore(c, orgID, repoID)
	if err != nil || blockStore == nil {
		log.Printf("PutBlock: block storage not available\n")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
		return
	}

	log.Printf("PutBlock: storing block external=%s internal=%s in storage class %s\n",
		externalID, internalID, storageClass)

	// Store block using internal SHA-256 ID
	blockData := &storage.BlockData{
		Data: data,
		Hash: internalID, // Always use SHA-256 for storage
	}
	errSyncStorageQuotaExceeded := errors.New("sync storage quota exceeded")
	errSyncBlockExistenceCheck := errors.New("sync block existence check failed")
	errSyncStoreBackend := errors.New("sync store backend failed")

	// Store block metadata and mapping (if DB available)
	if h.db != nil {
		// Store block metadata + a deterministic provisional reference so the
		// later sync head publish can promote or release exactly this upload pin,
		// then write the legacy SHA-1 mapping only if the client needs it.
		operationID := syncBlockUploadOperationID(repoID, internalID)
		externalMappingID := ""
		if classifiedID.isLegacySHA1 {
			externalMappingID = classifiedID.normalized
		}
		var materializationTarget v2.BlockMaterializationTarget
		// IMPORTANT: this store callback can be re-invoked by
		// RetryUploadedBlockMaterialization (the retry path fires when store or
		// materialize returns a retryable sentinel: ErrBlockDeleteInProgress or
		// ErrBlockMaterializationTransient). It is therefore only safe to write a
		// gin response (c.JSON) here because every branch that writes one returns a
		// NON-retryable sentinel (errSyncStorageQuotaExceeded,
		// errSyncBlockExistenceCheck, errSyncStoreBackend) — those short-circuit
		// the retry loop, so the callback runs exactly once and never double-writes.
		// The retryable returns write no response. If you add a new response-writing
		// branch, it MUST return a non-retryable error or the response will be
		// written twice on retry.
		if err := syncRetryUploadedBlockMaterializationFn(c.Request.Context(), "PutBlock", internalID, func(phase v2.BlockMaterializationPhase) error {
			if err := c.Request.Context().Err(); err != nil {
				return err
			}
			materializationTarget = v2.BlockMaterializationTarget{}
			probe, probeErr := syncProbeUploadedBlockReuseFn(h.db, orgID, internalID)
			if probeErr != nil {
				return fmt.Errorf("probe block reuse for %s: %w", internalID, probeErr)
			}
			if err := c.Request.Context().Err(); err != nil {
				return err
			}
			probe, probeErr = syncPrepareUploadedBlockProbeFn(h.db, orgID, internalID, probe)
			if probeErr != nil {
				return probeErr
			}
			if err := c.Request.Context().Err(); err != nil {
				return err
			}
			switch probe.Decision {
			case db.BlockReuseReusable:
				storageKey, ensureErr := syncEnsureReusableBlockPresentFn(c.Request.Context(), h.db, internalID, probe, data, h.storageManager, blockStore, storageClass, orgID, phase)
				materializationTarget = v2.BlockMaterializationTarget{StorageClass: probe.StorageClass, StorageKey: storageKey}
				return ensureErr
			case db.BlockReuseNeedsPut:
				if phase == v2.BlockMaterializationInitial {
					if checker := getAPIQuotaChecker(); checker != nil {
						if qs, _ := checker.CheckStorageQuota(orgID, userID, int64(len(data))); !qs.Allowed {
							c.JSON(http.StatusForbidden, gin.H{"error": "storage quota exceeded"})
							return errSyncStorageQuotaExceeded
						}
					}
				}
				target, resolveErr := syncResolveNeedsPutBlockStoreFn(h.storageManager, blockStore, storageClass, probe, orgID, internalID, phase)
				if resolveErr != nil {
					return resolveErr
				}
				materializationTarget = target
				_, putErr := syncPutBlockMaterializationTargetFn(c.Request.Context(), h.db, orgID, internalID, target, data, syncPutBlockAutoDirectFn)
				if putErr != nil {
					return fmt.Errorf("%w: %w", errSyncStoreBackend, putErr)
				}
				return nil
			case db.BlockReuseBlockedByGC:
				return v2.ErrBlockDeleteInProgress
			}
			return fmt.Errorf("unexpected block reuse decision %d for %s", probe.Decision, internalID)
		}, func() error {
			// Checked before the write, never after it. The register is not
			// cancellable once issued, so a deadline that expires mid-flight
			// leaves it durable, and re-reporting that as this callback's failure
			// only obscures where the request actually stopped.
			//
			// It does NOT make the outcome a 200: the reconfirming store() phase
			// of store→materialize→store still refuses to run on a dead context,
			// so the request ends 503. That is deliberate — the second store is
			// the GC-race reconfirmation, and reporting success without it would
			// fail open. A committed register plus a 503 costs a redundant
			// re-upload; the alternative costs correctness.
			if err := c.Request.Context().Err(); err != nil {
				return err
			}
			return registerUploadedBlockTargetAndMappingForSyncFn(c.Request.Context(), h.db, orgID, repoID, internalID, operationID, len(data), materializationTarget, externalMappingID)
		}, nil, nil); err != nil {
			if rejectAdmittedTimeout(c, lifetime, "storage", err) {
				return
			}
			if errors.Is(err, v2.ErrBlockMappingWriteFailed) {
				log.Printf("PutBlock: failed to store block mapping org=%s ext=%s int=%s: %v", orgID, externalID, internalID, err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create block mapping"})
				return
			}
			log.Printf("PutBlock: failed to store block metadata org=%s block=%s: %v", orgID, internalID, err)
			if errors.Is(err, v2.ErrBlockDeleteInProgress) {
				c.JSON(http.StatusConflict, gin.H{"error": "block is being deleted; retry the upload"})
			} else if errors.Is(err, v2.ErrBlockCanonicalStateNotVisible) {
				// Same retryable class as the fence above: the block is installed and
				// durable, only its canonical row stayed invisible for this request's
				// whole confirmation budget. A 500 would tell the desktop client this
				// was a server fault and make a healthy block indistinguishable from a
				// real failure in monitoring (finding F2).
				c.Header("Retry-After", "1")
				c.JSON(http.StatusConflict, gin.H{"error": "block state is still converging; retry the upload"})
			} else if errors.Is(err, errSyncStorageQuotaExceeded) {
				return
			} else if errors.Is(err, errSyncBlockExistenceCheck) {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check block existence"})
			} else if errors.Is(err, errSyncStoreBackend) {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store block"})
			} else {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store block metadata"})
			}
			return
		}

		// If the client addressed the upload by legacy SHA-1, we stored the
		// representation-scoped SHA-1 → SHA-256 mapping above.
		if classifiedID.isLegacySHA1 {
			log.Printf("PutBlock: stored mapping %s → %s\n", externalID, internalID)
		}
	} else {
		exists, err := syncBlockExistsFn(c.Request.Context(), blockStore, internalID)
		if err != nil {
			log.Printf("PutBlock: failed to check block existence: %v\n", err)
			if rejectAdmittedTimeout(c, lifetime, "storage", err) {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check block existence"})
			return
		}
		if !exists {
			if checker := getAPIQuotaChecker(); checker != nil {
				if qs, _ := checker.CheckStorageQuota(orgID, userID, int64(len(data))); !qs.Allowed {
					c.JSON(http.StatusForbidden, gin.H{"error": "storage quota exceeded"})
					return
				}
			}
			_, err = syncPutBlockDataFn(c.Request.Context(), blockStore, blockData)
			if err != nil {
				log.Printf("PutBlock: failed to store in backend: %v\n", err)
				if rejectAdmittedTimeout(c, lifetime, "storage", err) {
					return
				}
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store block"})
				return
			}
		}
	}

	// No timeout check here on purpose. Every phase above stops work that has not
	// happened yet; by this point the bytes are stored and the mapping is
	// registered, so a deadline that expired during the last of them has nothing
	// left to prevent. Answering 503 for committed work would only buy a needless
	// re-upload of the whole block.
	c.Status(http.StatusOK)

	// Record sync upload traffic — fire-and-forget.
	if rec := traffic.Get(); rec != nil {
		traffic.RecordCheckedTransfer(rec, uploadTrafficStatus, orgID, userID, traffic.SyncUpload, int64(len(data)))
	}
}

// CheckBlocksRequest represents the request to check which blocks exist
type CheckBlocksRequest struct {
	BlockIDs []string `json:"block_ids"`
}

// idListSpec describes one route's id-list parse: how many ids it accepts and how
// it names them when it refuses. The naming is per-route rather than generic
// because check-blocks' 413 body — {"error":"too many block ids","max_block_ids":N}
// — is an existing client-visible shape, and generalizing this parser must not
// silently change it.
type idListSpec struct {
	route      string // log prefix on a malformed body, e.g. "check-blocks"
	maxIDs     int
	tooManyMsg string // 413 "error" text, e.g. "too many block ids"
	maxField   string // 413 field carrying the cap, e.g. "max_block_ids"
}

// checkBlocksIDListSpec preserves check-blocks' pre-existing 413 body verbatim
// ({"error":"too many block ids","max_block_ids":N}); the cap stays configuration.
func checkBlocksIDListSpec(maxIDs int) idListSpec {
	return idListSpec{route: "check-blocks", maxIDs: maxIDs, tooManyMsg: "too many block ids", maxField: "max_block_ids"}
}

// packFSIDListSpec and checkFSIDListSpec name the id-list parse for the two fs
// routes. Their 413 shape is new (neither route bounded id count before), so it is
// named for fs ids rather than borrowing check-blocks' block-id wording, and their
// caps are derived consts rather than configuration — see minFSIDWireBytes.
func packFSIDListSpec() idListSpec {
	return idListSpec{route: "pack-fs", maxIDs: maxPackFSIDs, tooManyMsg: "too many fs ids", maxField: "max_fs_ids"}
}

func checkFSIDListSpec() idListSpec {
	return idListSpec{route: "check-fs", maxIDs: maxCheckFSIDs, tooManyMsg: "too many fs ids", maxField: "max_fs_ids"}
}

// parseBoundedIDList parses a newline-separated or JSON-array id body into ids,
// bounding the id count *before* the list is materialized. Checking the count
// after the parse would allocate exactly what the cap exists to bound: within a
// 16 MiB body cap a caller can still reach ~16.7M ids via one-byte entries
// ("a\n\n\n…\na", which TrimSpace cannot collapse because both ends are
// non-space), and strings.Split pre-sizes the slice in a single make — ~272 MB of
// string headers. The JSON path is the same class (~5.6M empty strings, ~198 MB)
// because json.Unmarshal grows the slice to completion first.
//
// A byte cap alone does not close this: readLimitedRequestBody bounds the body,
// this bounds what the body can expand into. check-fs and pack-fs carry the same
// 40-hex id shape as check-blocks and reached this parser late (their byte caps
// landed first, in ISSUE-SYNC-UNBOUNDED-BODIES-01 / X9), which is why the parser
// is shared rather than reimplemented per route.
//
// Returns ok=false after writing the response; the caller must return immediately.
func parseBoundedIDList(c *gin.Context, body []byte, spec idListSpec) ([]string, bool) {
	tooMany := func() ([]string, bool) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": spec.tooManyMsg, spec.maxField: spec.maxIDs})
		return nil, false
	}
	invalid := func(err error) ([]string, bool) {
		log.Printf("%s: failed to parse JSON array: %v", spec.route, err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON array"})
		return nil, false
	}

	bodyStr := strings.TrimSpace(string(body))

	// Newline-separated format: count the delimiters first, since strings.Split
	// allocates one slice entry per id up front.
	if !strings.HasPrefix(bodyStr, "[") {
		if strings.Count(bodyStr, "\n")+1 > spec.maxIDs {
			return tooMany()
		}
		return strings.Split(bodyStr, "\n"), true
	}

	// JSON array format: decode element by element so an oversized array is
	// rejected without ever materializing it.
	dec := json.NewDecoder(strings.NewReader(bodyStr))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return invalid(err)
	}
	externalIDs := make([]string, 0, 64)
	for dec.More() {
		if len(externalIDs) >= spec.maxIDs {
			return tooMany()
		}
		var id string
		if err := dec.Decode(&id); err != nil {
			return invalid(err)
		}
		externalIDs = append(externalIDs, id)
	}
	// Require the closing bracket and reject trailing content, preserving the
	// strictness json.Unmarshal enforced before.
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return invalid(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return invalid(err)
	}
	return externalIDs, true
}

// checkBlocksRequestedBlock keeps one requested id next to its classification so
// the response can be built in request order without re-classifying.
type checkBlocksRequestedBlock struct {
	external   string
	classified classifiedClientBlockID
}

// classifyCheckBlockIDs validates every requested id and reports the distinct
// legacy SHA-1 ids among them.
//
// The distinct set is the whole point: the request list is client-supplied and
// nothing stops it from being one id repeated to the cap. Resolving per
// occurrence made that list cost as much as a list of distinct ids while being
// far cheaper to send.
//
// Returns ok=false after writing the response; the caller must return
// immediately.
func classifyCheckBlockIDs(c *gin.Context, externalIDs []string) ([]checkBlocksRequestedBlock, []string, bool) {
	requestedBlocks := make([]checkBlocksRequestedBlock, 0, len(externalIDs))
	uniqueLegacyIDs := make([]string, 0, 16)
	seenLegacy := make(map[string]struct{}, 16)

	for _, extID := range externalIDs {
		if strings.TrimSpace(extID) == "" {
			continue
		}
		classifiedID, classifyErr := classifyClientReadableBlockID(extID)
		if classifyErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid block id"})
			return nil, nil, false
		}
		requestedBlocks = append(requestedBlocks, checkBlocksRequestedBlock{
			external:   extID,
			classified: classifiedID,
		})
		if !classifiedID.isLegacySHA1 {
			continue
		}
		if _, seen := seenLegacy[classifiedID.normalized]; seen {
			continue
		}
		seenLegacy[classifiedID.normalized] = struct{}{}
		uniqueLegacyIDs = append(uniqueLegacyIDs, classifiedID.normalized)
	}
	return requestedBlocks, uniqueLegacyIDs, true
}

// resolveCheckBlockMappings resolves distinct legacy SHA-1 ids to their internal
// SHA-256 identities, at most fanout reads at a time.
//
// Absent mappings are recorded as an empty internal id rather than as an error:
// "we have never seen this block" is the ordinary answer for an id the client is
// about to upload. A malformed *stored* id is an error, because that is
// corruption rather than absence and the fail-closed contract of this route says
// so.
//
// Cancellation is the property that matters as much as the bound. Every worker
// checks the group context before issuing a read, so a client that disconnects
// or a request that exceeds its admitted lifetime stops the remaining lookups
// instead of driving them to completion for nobody.
func (h *SyncHandler) resolveCheckBlockMappings(ctx context.Context, orgID, representationID string, externalIDs []string, fanout int) (map[string]string, error) {
	resolved := make(map[string]string, len(externalIDs))
	if len(externalIDs) == 0 {
		return resolved, nil
	}
	if fanout < 1 {
		fanout = 1
	}

	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	slots := make(chan struct{}, fanout)
dispatchMappings:
	for _, id := range externalIDs {
		if err := gctx.Err(); err != nil {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-gctx.Done():
			break dispatchMappings
		}
		if err := gctx.Err(); err != nil {
			<-slots
			break
		}
		externalID := id
		g.Go(func() error {
			defer func() { <-slots }()
			if err := gctx.Err(); err != nil {
				return err
			}
			metrics.SyncCheckBlocksLookupsTotal.WithLabelValues("mapping").Inc()
			mappedID, ok, err := syncGetBlockIDMappingFn(gctx, h.db, orgID, representationID, externalID)
			if err != nil {
				return fmt.Errorf("read block id mapping for %s: %w", externalID, err)
			}
			internalID := ""
			if ok && strings.TrimSpace(mappedID) != "" {
				internalID, err = normalizeResolvedInternalBlockID(mappedID)
				if err != nil {
					log.Printf("CheckBlocks: invalid mapped internal id for %s: %q", externalID, mappedID)
					return fmt.Errorf("invalid mapped internal id for %s: %w", externalID, err)
				}
			}
			mu.Lock()
			resolved[externalID] = internalID
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return resolved, nil
}

// CheckBlocks checks which blocks already exist (for deduplication)
// POST /seafhttp/repo/:repo_id/check-blocks
// Supports both SHA-1 (40 chars, Seafile legacy) and SHA-256 (64 chars, new clients)
// Translates SHA-1 external IDs to internal SHA-256 IDs for storage lookup
//
// Subcontract C (= registry X11) of ISSUE-RATE-LIMIT-UPLOAD-DOWNLOAD-01 is what
// gives this handler its shape. The id cap bounds the *parse*; it never bounded
// the work an accepted list triggers. Four things do, and they are all here:
//
//  1. Admission before the body read, so an over-capacity node refuses at a cost
//     of one parked goroutine instead of buffering 16 MiB and then resolving
//     100k ids.
//  2. An admitted lifetime, so a slot is always recoverable and the metadata
//     work stops when the deadline passes.
//  3. Deduplication, so the cost tracks *unique* ids. A list of one id repeated
//     100k times used to cost 100k Cassandra reads.
//  4. A bounded fan-out on both lookup phases, so per-request latency improves
//     without handing one request an unbounded slice of the driver pool. With
//     the node cap this is the aggregate bound: node cap x fan-out.
func (h *SyncHandler) CheckBlocks(c *gin.Context) {
	repoID := c.Param("repo_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Everything above is a cheap rejection and must not wait for a slot or
	// consume one. Everything below is the work being bounded.
	releaseInflight, admitted := h.acquireCheckBlocksInflight(c, orgID, userID)
	if !admitted {
		return
	}
	defer releaseInflight()

	lifetime := h.checkBlocksLifetime()
	endLifetime, protected := h.beginAdmittedLifetime(c, lifetime)
	if !protected {
		return
	}
	defer endLifetime()

	// Read block IDs from body (bounded per request; bounded in aggregate by the
	// admission above)
	body, _, ok := readLimitedAdmittedRequestBody(c, lifetime, maxCheckBlocksBodyBytes)
	if !ok {
		return
	}
	// Parse the body - can be JSON array or newline-separated
	externalIDs, ok := parseBoundedIDList(c, body, checkBlocksIDListSpec(h.checkBlocksMaxIDs()))
	if !ok {
		return
	}
	// Observe the parsed cardinality even when classification later rejects a
	// malformed id. This series is operational evidence for lowering the cap;
	// excluding rejected bodies would hide precisely the traffic most likely to
	// exercise that cap.
	metrics.SyncCheckBlocksIDsPerRequest.Observe(float64(len(externalIDs)))

	requestedBlocks, uniqueLegacyIDs, ok := classifyCheckBlockIDs(c, externalIDs)
	if !ok {
		return
	}

	fanout := h.checkBlocksLookupFanout()

	// Resolve the legacy SHA-1 domain first, once per unique id.
	legacyToInternal := map[string]string{}
	if h.db != nil && len(uniqueLegacyIDs) > 0 {
		representationID, err := h.resolveSyncBlockRepresentationID(orgID, repoID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block mapping"})
			return
		}
		legacyToInternal, err = h.resolveCheckBlockMappings(c.Request.Context(), orgID, representationID, uniqueLegacyIDs, fanout)
		if err != nil {
			if rejectAdmittedTimeout(c, lifetime, "mapping", err) {
				return
			}
			log.Printf("CheckBlocks: failed to resolve block id mappings: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve block mapping"})
			return
		}
	}

	// Project the resolution back onto every requested id, and collect the unique
	// internal ids the existence phase has to look at. An id that resolves to
	// nothing is already known to be needed and is not looked up at all.
	externalToInternal := make(map[string]string, len(requestedBlocks))
	internalIDs := make([]string, 0, len(requestedBlocks))
	seenInternal := make(map[string]struct{}, len(requestedBlocks))
	for _, reqBlock := range requestedBlocks {
		internalID := reqBlock.classified.normalized
		if h.db != nil && reqBlock.classified.isLegacySHA1 {
			internalID = legacyToInternal[reqBlock.classified.normalized]
		}
		externalToInternal[reqBlock.external] = internalID
		if internalID == "" {
			continue
		}
		if _, seen := seenInternal[internalID]; seen {
			continue
		}
		seenInternal[internalID] = struct{}{}
		internalIDs = append(internalIDs, internalID)
	}

	var existMap map[string]bool
	var err error
	if h.db != nil {
		var fallbackStore *storage.BlockStore
		var fallbackClass string
		if h.storageManager == nil {
			fallbackStore, fallbackClass, err = h.resolvePreferredBlockStore(c, orgID, repoID)
			if err != nil || fallbackStore == nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
				return
			}
		}
		// The location phase is dispatched by the canonical reader below. Count
		// this branch only; the legacy fallback has no location phase.
		metrics.SyncCheckBlocksLookupsTotal.WithLabelValues("location").Add(float64(len(internalIDs)))
		reader, resolveErr := syncNewCanonicalBlockCheckReaderFn(c.Request.Context(), h.db, h.storageManager, orgID, internalIDs, fallbackStore, fallbackClass, fanout)
		if resolveErr != nil {
			if rejectAdmittedTimeout(c, lifetime, "location", resolveErr) {
				return
			}
			log.Printf("CheckBlocks: failed to resolve canonical block locations: %v", resolveErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check blocks"})
			return
		}
		metrics.SyncCheckBlocksLookupsTotal.WithLabelValues("existence").Add(float64(len(internalIDs)))
		existMap, err = reader.CheckBlocksExist(c.Request.Context(), internalIDs, fanout)
	} else {
		// Preserve the legacy no-metadata routed fallback.
		blockStore, _, resolveErr := h.resolvePreferredBlockStore(c, orgID, repoID)
		if resolveErr != nil || blockStore == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "block storage not available"})
			return
		}
		metrics.SyncCheckBlocksLookupsTotal.WithLabelValues("existence").Add(float64(len(internalIDs)))
		existMap, err = blockStore.CheckBlocksParallel(c.Request.Context(), internalIDs, fanout)
	}
	if err != nil {
		if rejectAdmittedTimeout(c, lifetime, "existence", err) {
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check blocks"})
		return
	}

	// Return list of missing blocks using external IDs (client expects these)
	// Initialize as empty slice so JSON serializes as [] not null
	needed := make([]string, 0)
	for _, reqBlock := range requestedBlocks {
		internalID := externalToInternal[reqBlock.external]
		if internalID == "" {
			needed = append(needed, reqBlock.external)
			continue
		}
		if !existMap[internalID] {
			needed = append(needed, reqBlock.external)
		}
	}

	// Return as JSON array (Seafile format)
	c.JSON(http.StatusOK, needed)
}

// GetFSIDList returns the list of FS object IDs for sync
// GET /seafhttp/repo/:repo_id/fs-id-list
// Must return ALL fs_ids recursively: directories AND files (seafile objects)
func (h *SyncHandler) GetFSIDList(c *gin.Context) {
	repoID := c.Param("repo_id")
	serverHead := c.Query("server-head")
	clientHead := c.Query("client-head")
	dirOnly := c.Query("dir-only") == "1"

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	_ = clientHead // Used for incremental sync

	// Get FS object IDs by traversing from server head commit
	// Initialize as empty slice (not nil) so JSON serializes as [] not null
	fsIDs := make([]string, 0)

	if serverHead != "" {
		// Query root FS ID from commit
		var rootFSID string
		err := h.db.Session().Query(`
			SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
		`, repoID, serverHead).Scan(&rootFSID)

		if err == nil && rootFSID != "" && rootFSID != strings.Repeat("0", 40) {
			// Recursively collect all fs_ids starting from root
			h.collectFSIDs(repoID, rootFSID, dirOnly, &fsIDs)
		}
	}

	// Return as JSON array (matches stock Seafile server)
	c.JSON(http.StatusOK, fsIDs)
}

// collectFSIDs recursively collects all fs_ids from a directory tree
// CRITICAL: Must return STORED fs_ids from database, not computed ones
// CRITICAL: Must return parent (root) FIRST, then children (breadth-first order)
func (h *SyncHandler) collectFSIDs(repoID, storedFSID string, dirOnly bool, fsIDs *[]string) {
	if storedFSID == "" || len(storedFSID) != 40 {
		return
	}

	// Track which IDs have been added to avoid duplicates
	added := make(map[string]bool)
	h.collectStoredFSIDsWithFilter(repoID, storedFSID, dirOnly, fsIDs, added)
}

// collectStoredFSIDsWithFilter recursively collects STORED fs_ids from database with dir-only filter support
// IMPORTANT: Returns parent (root) FIRST, then children (breadth-first order)
// This matches Seafile server behavior and ensures client can build directory tree in order
func (h *SyncHandler) collectStoredFSIDsWithFilter(repoID, storedFSID string, dirOnly bool, fsIDs *[]string, added map[string]bool) {
	if storedFSID == "" || len(storedFSID) != 40 {
		return
	}

	// Query the object type first
	var fsType string
	var entriesJSON string
	err := h.db.Session().Query(`
		SELECT obj_type, dir_entries FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, storedFSID).Scan(&fsType, &entriesJSON)

	if err != nil {
		return
	}

	// Parse entries for directories
	var entries []FSEntry
	if fsType == "dir" && entriesJSON != "" && entriesJSON != "[]" {
		json.Unmarshal([]byte(entriesJSON), &entries)
	}

	// Add THIS object (parent) FIRST if not already added
	if !added[storedFSID] {
		*fsIDs = append(*fsIDs, storedFSID)
		added[storedFSID] = true
	}

	// Then add children AFTER parent
	for _, entry := range entries {
		if entry.ID == "" || len(entry.ID) != 40 {
			continue
		}
		isDir := (entry.Mode & 0040000) != 0
		if dirOnly && !isDir {
			continue
		}

		// Add this child's STORED ID (from directory entry)
		if !added[entry.ID] {
			*fsIDs = append(*fsIDs, entry.ID)
			added[entry.ID] = true
		}

		// Recursively collect grandchildren
		h.collectStoredFSIDsWithFilter(repoID, entry.ID, dirOnly, fsIDs, added)
	}
}

// seafileServeBlockIDs returns the SHA-1 block-id list for any Seafile-boundary
// file fs_object operation: serializing an object to the desktop/mobile client
// (GetFSObject/PackFS) AND recomputing a Seafile-compatible fs_id
// (computeCorrectedObject/CheckFS). In both cases the client identifies a file
// object by its fs_id (= SHA-1 of the object JSON, which embeds the block-id
// list), so the list MUST be the SHA-1 one. After the SHA-256 canonicalization
// that list lives in fs_objects.seafile_block_ids_sha1 while fs_objects.block_ids
// holds the internal SHA-256 ids. Falls back to block_ids when the SHA-1 column
// is empty (rows written before the PR4 writer flip), which is still SHA-1 then.
//
// ok is false (fail-closed guard) when the SHA-1 column is empty AND block_ids
// already holds a non-40-hex (SHA-256) id: that is the dangerous post-flip state
// where a writer stored SHA-256 block_ids without the SHA-1 column, and serving
// or hashing those would hand the client an id it cannot parse / that does not
// match the requested fs_id. Callers MUST refuse to serve in that case rather
// than silently corrupt. See docs/SHA256-CANONICAL-BLOCK-IDS.md.
func seafileServeBlockIDs(blockIDs, seafileSHA1 []string) ([]string, bool) {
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

// GetFSObject retrieves a filesystem object
// GET /seafhttp/repo/:repo_id/fs/:fs_id
// Returns zlib-compressed JSON in Seafile format:
// - For dirs: {"version": 1, "type": 3, "dirents": [...]}
// - For files: {"version": 1, "type": 1, "block_ids": [...], "size": N}
func (h *SyncHandler) GetFSObject(c *gin.Context) {
	repoID := c.Param("repo_id")
	fsID := c.Param("fs_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Query FS object from database
	var fsType string
	var name string
	var size int64
	var mtime int64
	var entriesJSON string
	var blockIDs []string
	var seafileBlockIDs []string

	err := h.db.Session().Query(`
		SELECT obj_type, obj_name, size_bytes, mtime, dir_entries, block_ids, seafile_block_ids_sha1
		FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, fsID).Scan(&fsType, &name, &size, &mtime, &entriesJSON, &blockIDs, &seafileBlockIDs)

	if err != nil {
		log.Printf("[GetFSObject] fs_object %s not found in repo %s: %v", fsID, repoID, err)
		c.JSON(http.StatusNotFound, gin.H{"error": "fs object not found"})
		return
	}

	// Build JSON object matching Seafile's exact format
	var jsonObj interface{}

	if fsType == "dir" {
		// Directory format: {"version": 1, "type": 3, "dirents": [...]}
		var dirents []map[string]interface{}
		if entriesJSON != "" && entriesJSON != "[]" {
			if err := json.Unmarshal([]byte(entriesJSON), &dirents); err != nil {
				log.Printf("[GetFSObject] failed to parse dirents for %s: %v", fsID, err)
				dirents = []map[string]interface{}{}
			}
		} else {
			dirents = []map[string]interface{}{}
		}
		jsonObj = map[string]interface{}{
			"version": 1,
			"type":    3, // SEAF_METADATA_TYPE_DIR
			"dirents": dirents,
		}
	} else {
		// File format: {"version": 1, "type": 1, "block_ids": [...], "size": N}
		// Serve the SHA-1 list (Seafile boundary); see seafileServeBlockIDs.
		serveBlockIDs, ok := seafileServeBlockIDs(blockIDs, seafileBlockIDs)
		if !ok {
			log.Printf("[GetFSObject] fs_object %s has SHA-256 block_ids without seafile_block_ids_sha1; refusing to serve a non-SHA-1 list", fsID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "fs object block ids unavailable"})
			return
		}
		jsonObj = map[string]interface{}{
			"version":   1,
			"type":      1, // SEAF_METADATA_TYPE_FILE
			"block_ids": serveBlockIDs,
			"size":      size,
		}
	}

	// Serialize to JSON
	jsonBytes, err := json.Marshal(jsonObj)
	if err != nil {
		log.Printf("[GetFSObject] failed to marshal fs_object %s: %v", fsID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to serialize object"})
		return
	}

	// Compress with zlib (Seafile client expects zlib-compressed data)
	var compressed bytes.Buffer
	zlibWriter := zlib.NewWriter(&compressed)
	zlibWriter.Write(jsonBytes)
	zlibWriter.Close()

	log.Printf("[GetFSObject] Returning fs_object %s (type=%s, compressed=%d bytes)", fsID, fsType, compressed.Len())

	c.Data(http.StatusOK, "application/octet-stream", compressed.Bytes())
}

// PackFS packs multiple FS objects into a single response
// POST /seafhttp/repo/:repo_id/pack-fs
// Returns binary packed format that Seafile client expects:
// For each object: 40-byte hex ID + object size (4 bytes BE) + zlib-compressed JSON
// NOTE: Seafile server stores fs objects compressed, so pack-fs sends compressed data.
// Client stores as-is and decompresses when reading.
func (h *SyncHandler) PackFS(c *gin.Context) {
	repoID := c.Param("repo_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Read FS IDs from body
	body, ok := readLimitedRequestBody(c, maxPackFSBodyBytes)
	if !ok {
		return
	}

	// Parse the body - can be JSON array or newline-separated
	requestedFSIDs, ok := parseBoundedIDList(c, body, packFSIDListSpec())
	if !ok {
		return
	}

	// Build binary response
	var buf bytes.Buffer

	for _, requestedFSID := range requestedFSIDs {
		if requestedFSID == "" || len(requestedFSID) != 40 {
			continue
		}

		// Query fs_object directly from database using the requested fs_id
		var fsType string
		var size int64
		var entriesJSON string
		var blockIDs []string
		var seafileBlockIDs []string

		err := h.db.Session().Query(`
			SELECT obj_type, size_bytes, dir_entries, block_ids, seafile_block_ids_sha1
			FROM fs_objects WHERE library_id = ? AND fs_id = ?
		`, repoID, requestedFSID).Scan(&fsType, &size, &entriesJSON, &blockIDs, &seafileBlockIDs)

		if err != nil {
			log.Printf("pack-fs: object %s not found: %v", requestedFSID, err)
			continue
		}

		// Build JSON matching Seafile format
		var jsonObj map[string]interface{}
		if fsType == "dir" {
			var dirents []map[string]interface{}
			if entriesJSON != "" && entriesJSON != "[]" {
				// Parse entries and return them as-is (using STORED child IDs)
				if err := json.Unmarshal([]byte(entriesJSON), &dirents); err != nil {
					log.Printf("pack-fs: failed to parse dirents for %s: %v", requestedFSID, err)
					dirents = []map[string]interface{}{}
				}
			} else {
				dirents = []map[string]interface{}{}
			}
			jsonObj = map[string]interface{}{
				"dirents": dirents,
				"type":    3,
				"version": 1,
			}
		} else {
			serveBlockIDs, ok := seafileServeBlockIDs(blockIDs, seafileBlockIDs)
			if !ok {
				log.Printf("pack-fs: object %s has SHA-256 block_ids without seafile_block_ids_sha1; refusing to serve a non-SHA-1 list", requestedFSID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "fs object block ids unavailable"})
				return
			}
			jsonObj = map[string]interface{}{
				"block_ids": serveBlockIDs,
				"size":      size,
				"type":      1,
				"version":   1,
			}
		}

		jsonBytes, err := json.Marshal(jsonObj)
		if err != nil {
			log.Printf("pack-fs: failed to marshal object %s: %v", requestedFSID, err)
			continue
		}

		// Compress with zlib
		var compressed bytes.Buffer
		zlibWriter := zlib.NewWriter(&compressed)
		zlibWriter.Write(jsonBytes)
		zlibWriter.Close()

		// Write the REQUESTED fs_id (same as what's stored)
		buf.WriteString(requestedFSID)

		// Write object size (4 bytes, network byte order)
		binary.Write(&buf, binary.BigEndian, uint32(compressed.Len()))

		// Write zlib-compressed content
		buf.Write(compressed.Bytes())
	}

	c.Data(http.StatusOK, "application/octet-stream", buf.Bytes())
}

// RecvFS receives and stores FS objects from client
// POST /seafhttp/repo/:repo_id/recv-fs
// Seafile sends packed FS objects in binary format:
// For each object: 40-byte hex ID + 4-byte size (BE) + zlib-compressed JSON
func (h *SyncHandler) RecvFS(c *gin.Context) {
	repoID := c.Param("repo_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionRW) {
		return
	}

	// Read FS objects from body
	body, ok := readLimitedRequestBody(c, h.syncRecvFSMaxBytes())
	if !ok {
		return
	}

	if len(body) < 44 { // At least 40 (ID) + 4 (size)
		c.JSON(http.StatusBadRequest, gin.H{"error": "body too short"})
		return
	}

	// Parse packed FS objects
	// Format: each object is [40-char hex ID][4-byte size][zlib-compressed JSON]
	offset := 0
	objectsStored := 0

	// The body cap above bounds the compressed bytes only. Bound the
	// decompressed side too: each object, and the batch as a whole
	// (ISSUE-RECVFS-DECOMPRESSION-AMPLIFICATION-01).
	maxObjectBytes := h.syncRecvFSMaxObjectBytes()
	maxInflatedBytes := h.syncRecvFSMaxInflatedBytes()
	var inflatedBytes int64

	for offset+44 <= len(body) {
		// Read 40-char hex FS ID
		fsID := string(body[offset : offset+40])
		offset += 40

		// Read 4-byte size (big-endian)
		objSize := binary.BigEndian.Uint32(body[offset : offset+4])
		offset += 4

		// Read the compressed object data
		if offset+int(objSize) > len(body) {
			log.Printf("recv-fs: truncated object data for %s", fsID)
			break
		}
		compressedData := body[offset : offset+int(objSize)]
		offset += int(objSize)

		// Decompress with zlib, never past the smaller of the per-object cap
		// and what is left of the batch cap. Over the limit is rejected, not
		// truncated: a partial object must not be parsed or stored as whole.
		limit := maxObjectBytes
		batchLimited := false
		if remaining := maxInflatedBytes - inflatedBytes; remaining < limit {
			limit = remaining
			batchLimited = true
		}
		jsonData, err := inflateRecvFSObject(compressedData, limit)
		inflatedBytes += int64(len(jsonData))
		if errors.Is(err, errRecvFSInflateLimit) {
			if batchLimited {
				log.Printf("recv-fs: batch exceeds %d decompressed bytes at object %s", maxInflatedBytes, fsID)
				c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "recv-fs batch too large when decompressed", "max_inflated_bytes": maxInflatedBytes})
			} else {
				log.Printf("recv-fs: object %s exceeds %d decompressed bytes", fsID, maxObjectBytes)
				c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "fs object too large when decompressed", "max_object_bytes": maxObjectBytes})
			}
			return
		}
		if err != nil {
			log.Printf("recv-fs: failed to decompress object %s: %v", fsID, err)
			continue
		}

		// The wire identity is content-addressed: reject a claimed fs_id before
		// parsing or persisting anything for this object.
		hash := sha1.Sum(jsonData)
		computedFSID := hex.EncodeToString(hash[:])
		if fsID != computedFSID {
			log.Printf("recv-fs: fs_id %s does not match decompressed JSON hash %s", fsID, computedFSID)
			c.JSON(http.StatusBadRequest, gin.H{"error": "fs ID does not match object content"})
			return
		}
		fsID = computedFSID

		// CRITICAL: We must preserve the EXACT JSON bytes for dirents because
		// the fs_id is the SHA1 hash of the exact JSON content. Re-marshaling
		// would change the key order and break hash verification.
		//
		// Use json.RawMessage to extract the dirents without re-marshaling.
		var rawObj struct {
			Type     int             `json:"type"`
			Version  int             `json:"version"`
			Dirents  json.RawMessage `json:"dirents,omitempty"`
			BlockIDs []string        `json:"block_ids,omitempty"`
			Size     int64           `json:"size,omitempty"`
		}
		if err := json.Unmarshal(jsonData, &rawObj); err != nil {
			log.Printf("recv-fs: failed to parse JSON for %s: %v", fsID, err)
			continue
		}

		fsType := "dir"
		var size int64
		var blockIDs []string
		var entriesJSON string

		if rawObj.Type == 1 {
			// File object
			fsType = "file"
			size = rawObj.Size
			blockIDs = rawObj.BlockIDs
		} else if rawObj.Type == 3 {
			// Directory object - preserve exact bytes of dirents.
			entriesJSON = "[]"
			if len(rawObj.Dirents) > 0 {
				entriesJSON = string(rawObj.Dirents)
			}
		}

		identity := syncFSObjectIdentity{
			objType:      fsType,
			sizeBytes:    size,
			dirEntries:   entriesJSON,
			wireBlockIDs: blockIDs,
		}
		if identity.wireBlockIDs == nil {
			identity.wireBlockIDs = []string{}
		}

		err = storeSyncFSObjectFn(h, repoID, fsID, identity)
		if err != nil {
			if errors.Is(err, errSyncFSObjectIdentityConflict) {
				log.Printf("recv-fs: conflicting immutable object %s", fsID)
				c.JSON(http.StatusConflict, gin.H{"error": "fs object ID already maps to different content"})
				return
			}
			if errors.Is(err, errSyncFSObjectIdentityUnavailable) || errors.Is(err, db.IdentityAuthorityUnavailable) {
				log.Printf("recv-fs: identity authority unavailable for object %s: %v", fsID, err)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "identity authority temporarily unavailable"})
				return
			}
			log.Printf("recv-fs: failed to store object %s: %v", fsID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store fs object"})
			return
		} else {
			objectsStored++
		}
	}

	log.Printf("recv-fs: Stored %d objects for repo %s", objectsStored, repoID)
	c.Status(http.StatusOK)
}

// isHexString checks if bytes are valid hex characters
func isHexString(b []byte) bool {
	for _, c := range b {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// CheckFS checks which FS objects already exist
// POST /seafhttp/repo/:repo_id/check-fs
func (h *SyncHandler) CheckFS(c *gin.Context) {
	repoID := c.Param("repo_id")
	orgID := c.GetString("org_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Read FS IDs from body
	body, ok := readLimitedRequestBody(c, maxCheckFSBodyBytes)
	if !ok {
		return
	}

	// Parse the body - can be JSON array or newline-separated
	fsIDs, ok := parseBoundedIDList(c, body, checkFSIDListSpec())
	if !ok {
		return
	}

	// CRITICAL: Client sends COMPUTED fs_ids (SHA-1 of corrected JSON),
	// but we store objects with their ORIGINAL (stored) fs_ids.
	// We need to build the computed→stored mapping to check correctly.

	// Get HEAD commit's root_fs_id to build the mapping
	var headCommitID string
	err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&headCommitID)
	if err != nil {
		log.Printf("check-fs: failed to get HEAD commit for repo %s (org %s): %v", repoID, orgID, err)
		// Fallback: check without mapping (will likely fail but better than error)
		c.JSON(http.StatusOK, fsIDs)
		return
	}

	var rootFSID string
	err = h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, headCommitID).Scan(&rootFSID)
	if err != nil || rootFSID == "" || rootFSID == strings.Repeat("0", 40) {
		log.Printf("check-fs: failed to get root_fs_id for commit %s: %v", headCommitID, err)
		// Fallback: check without mapping
		rootFSID = ""
	}

	// Build the computed→stored mapping
	computedToStored := make(map[string]string)
	if rootFSID != "" {
		var mapErr error
		computedToStored, _, mapErr = h.buildFSIDMapping(repoID, rootFSID)
		if mapErr != nil {
			log.Printf("check-fs: failed to build fs_id mapping for repo %s root %s: %v", repoID, rootFSID, mapErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to validate fs objects"})
			return
		}
	}

	log.Printf("[CheckFS] Checking %d FS IDs for repo %s (have %d mappings)", len(fsIDs), repoID, len(computedToStored))

	// Check which FS objects DON'T exist on server
	// Returns array of IDs that the server doesn't have
	// Initialize as empty slice so JSON serializes as [] not null
	missing := make([]string, 0)
	for _, computedFSID := range fsIDs {
		if computedFSID == "" || len(computedFSID) != 40 {
			continue
		}

		// EMPTY_SHA1 is Seafile's canonical empty root directory.
		// The desktop client never uploads it via recv-fs, so reporting
		// it as missing creates a permanent sync stall.
		if computedFSID == strings.Repeat("0", 40) {
			continue
		}

		// Map computed ID → stored ID
		storedFSID, hasMapping := computedToStored[computedFSID]
		if !hasMapping {
			// Fallback: maybe the requested ID is already a stored ID (for compatibility)
			storedFSID = computedFSID
		}

		// Check if the STORED ID exists in database
		var exists string
		err := h.db.Session().Query(`
			SELECT fs_id FROM fs_objects WHERE library_id = ? AND fs_id = ? LIMIT 1
		`, repoID, storedFSID).Scan(&exists)

		if err != nil {
			// FS object doesn't exist on server
			log.Printf("[CheckFS] Missing: computed=%s, stored=%s", computedFSID, storedFSID)
			missing = append(missing, computedFSID)
		}
	}

	log.Printf("[CheckFS] Result: %d missing out of %d requested", len(missing), len(fsIDs))

	// Return as JSON array (Seafile format)
	c.JSON(http.StatusOK, missing)
}

// PermissionCheck checks user permissions for the repository
// GET /seafhttp/repo/:repo_id/permission-check
// Seafile desktop client expects 200 OK (empty body) for access, 403 for denied.
func (h *SyncHandler) PermissionCheck(c *gin.Context) {
	repoID := c.Param("repo_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if h.permMiddleware == nil {
		c.Status(http.StatusOK)
		return
	}

	perm, err := h.permMiddleware.GetLibraryPermission(orgID, userID, repoID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to check permissions"})
		return
	}
	if perm == middleware.PermissionNone {
		c.JSON(http.StatusForbidden, gin.H{"error": "no access"})
		return
	}
	c.Status(http.StatusOK)
}

// QuotaCheck checks if user has enough quota for upload
// GET /seafhttp/repo/:repo_id/quota-check
func (h *SyncHandler) QuotaCheck(c *gin.Context) {
	repoID := c.Param("repo_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	orgID := c.GetString("org_id")

	checker := traffic.GetChecker()
	if checker == nil {
		// Quota system not initialized — allow (graceful degradation).
		c.JSON(http.StatusOK, gin.H{"has_quota": true})
		return
	}

	// Check storage quota with 0 additional bytes to see if the org is already over limit.
	userID := c.GetString("user_id")
	st, _ := checker.CheckStorageQuota(orgID, userID, 0)
	c.JSON(http.StatusOK, gin.H{"has_quota": st.Allowed})
}

// GetHeadCommitsMulti returns head commits for multiple repositories at once
// POST /seafhttp/repo/head-commits-multi
// This endpoint is public (no auth middleware) — mirrors official Seafile fileserver behavior.
// The desktop client calls this every ~30s without any auth headers. Repo UUIDs are
// unguessable and only commit hashes are returned, so exposure is minimal.
func (h *SyncHandler) GetHeadCommitsMulti(c *gin.Context) {
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")
	isAuthenticated := userID != ""

	// Stock Seafile expects JSON array: ["repo-id-1", "repo-id-2"]
	// Verified: 2026-01-18 against app.nihaoconsult.com
	var repoIDs []string
	if err := c.BindJSON(&repoIDs); err != nil {
		log.Printf("[GetHeadCommitsMulti] Failed to parse JSON array: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON array"})
		return
	}

	if len(repoIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty repo list"})
		return
	}

	log.Printf("[GetHeadCommitsMulti] Checking %d repos (authenticated=%v, org=%s)", len(repoIDs), isAuthenticated, orgID)

	// Build response map of repo_id -> head_commit_id
	result := make(map[string]string)

	for _, repoID := range repoIDs {
		if repoID == "" {
			continue
		}

		// Permission check only when we have a user context (authenticated requests).
		// Unauthenticated callers (desktop client polling) get results from libraries_by_id
		// without ACL filtering — matching stock Seafile fileserver behavior.
		if isAuthenticated && h.permMiddleware != nil {
			hasAccess, err := h.permMiddleware.HasLibraryAccess(orgID, userID, repoID, middleware.PermissionR)
			if err != nil || !hasAccess {
				continue
			}
		}

		var headCommitID string
		var err error

		// Authenticated: query by org_id partition (fast path).
		// Unauthenticated: skip directly to libraries_by_id (no org context available).
		if isAuthenticated && orgID != "" {
			err = h.db.Session().Query(`
				SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
			`, orgID, repoID).Scan(&headCommitID)
		}

		// Fallback to org lookup + canonical head when unauthenticated or the
		// authenticated org partition missed. This keeps HEAD reads anchored on the
		// authoritative libraries row even if libraries_by_id lags transiently.
		if !isAuthenticated || err != nil || headCommitID == "" {
			var lookupOrgID string
			err = h.db.Session().Query(`
				SELECT org_id FROM libraries_by_id WHERE library_id = ?
			`, repoID).Scan(&lookupOrgID)
			if err == nil && lookupOrgID != "" {
				err = h.db.Session().Query(`
					SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
				`, lookupOrgID, repoID).Scan(&headCommitID)
			}
		}

		if err == nil && headCommitID != "" {
			result[repoID] = headCommitID
			log.Printf("[GetHeadCommitsMulti] Repo %s HEAD: %s", repoID[:8], headCommitID[:8])
		} else {
			log.Printf("[GetHeadCommitsMulti] Repo %s not found or no HEAD (err=%v)", repoID[:8], err)
		}
	}

	c.JSON(http.StatusOK, result)
}

// UpdateBranch updates the head commit of a repository branch
// POST /seafhttp/repo/:repo_id/update-branch
func (h *SyncHandler) UpdateBranch(c *gin.Context) {
	repoID := c.Param("repo_id")
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionRW) {
		return
	}

	// Get new head commit from query params
	newHead := c.Query("head")
	if newHead == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing head parameter"})
		return
	}

	h.handleSyncHeadPromotion(c, orgID, userID, repoID, newHead, "UpdateBranch")
}

// GetDownloadInfo returns repository sync information for desktop client
// GET /seafhttp/repo/:repo_id/download-info
func (h *SyncHandler) GetDownloadInfo(c *gin.Context) {
	repoID := c.Param("repo_id")
	if repoID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "repo_id is required"})
		return
	}
	orgID := c.GetString("org_id")
	userID := c.GetString("user_id")

	if !h.checkSyncPermission(c, repoID, middleware.PermissionR) {
		return
	}

	// Get library info from database
	var libID, ownerID, name, description, headCommitID string
	var encrypted bool
	var encVersion int
	var magic, randomKey string
	var sizeBytes int64
	var updatedAt time.Time

	err := h.db.Session().Query(`
		SELECT library_id, owner_id, name, description, encrypted, enc_version,
		       magic, random_key, head_commit_id, size_bytes, updated_at
		FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(
		&libID, &ownerID, &name, &description, &encrypted, &encVersion,
		&magic, &randomKey, &headCommitID, &sizeBytes, &updatedAt,
	)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "library not found"})
		return
	}

	// Generate a sync token if we have a token creator
	token := ""
	scope, _ := v2.SyncTokenScope(c, repoID)
	if h.tokenCreator != nil {
		token, _ = h.tokenCreator.CreateSyncToken(orgID, repoID, userID, scope)
	}

	// Format repo size in Seafile's human-readable format
	repoSizeFormatted := formatSizeSeafile(sizeBytes)

	// Format mtime as relative time HTML (Seafile format)
	mtimeRelative := formatRelativeTimeHTML(updatedAt)

	// Resolve actual permission for the user
	perm := "rw"
	if h.permMiddleware != nil {
		actualPerm, err := h.permMiddleware.GetLibraryPermission(orgID, userID, repoID)
		if err == nil && actualPerm != "" {
			perm = string(actualPerm)
			if perm == "owner" {
				perm = "rw"
			}
		}
	}
	if scope == apikeys.ScopeRead && perm != string(middleware.PermissionPreview) {
		perm = string(middleware.PermissionR)
	}

	// Build response in Seafile format
	// Convert encrypted bool to int (Seafile uses 1/0, not true/false in download-info)
	encryptedInt := 0
	if encrypted {
		encryptedInt = 1
	}
	configuredURL := ""
	if h.config != nil {
		configuredURL = h.config.Server.URL
	}
	relayHost := getEffectiveHostname(c, configuredURL)
	response := gin.H{
		"relay_id":            relayHost,
		"relay_addr":          relayHost,
		"relay_port":          getRelayPortFromRequest(c, configuredURL),
		"email":               userID + "@sesamefs.local",
		"token":               token,
		"repo_id":             repoID,
		"repo_name":           name,
		"repo_desc":           "", // Seafile returns empty string in download-info
		"repo_size":           sizeBytes,
		"repo_size_formatted": repoSizeFormatted,
		"repo_version":        1, // Standard Seafile repo version
		"mtime":               updatedAt.Unix(),
		"mtime_relative":      mtimeRelative,
		"encrypted":           encryptedInt, // Seafile uses int (1/0), not bool
		"permission":          perm,
		"head_commit_id":      headCommitID,
		// NOTE: is_corrupted is NOT included in download-info, only in commit/HEAD
	}

	// Add encryption fields if encrypted
	// Translate enc_version for Seafile desktop client compatibility
	if encrypted {
		clientEncVersion := encVersion
		if encVersion == 12 || encVersion == 10 {
			clientEncVersion = 2
		}
		response["enc_version"] = clientEncVersion
		// CRITICAL: For Seafile v2, salt must be empty string (not null)
		response["salt"] = ""
		response["magic"] = magic
		response["random_key"] = randomKey
	}

	c.JSON(http.StatusOK, response)
}

// updateFullPaths traverses the directory tree from root and updates obj_name and full_path
// for all fs_objects. This is called after a commit is received to ensure search indexing works.
// It runs asynchronously to not block the sync response.
func (h *SyncHandler) updateFullPaths(libraryID, rootFSID string) {
	if rootFSID == "" || rootFSID == strings.Repeat("0", 40) {
		return
	}

	// Recursive function to traverse directory tree
	var traverseDir func(fsID, parentPath string) int
	traverseDir = func(fsID, parentPath string) int {
		updated := 0

		// Get directory entries
		var dirEntries string
		err := h.db.Session().Query(`
			SELECT dir_entries FROM fs_objects WHERE library_id = ? AND fs_id = ?
		`, libraryID, fsID).Scan(&dirEntries)
		if err != nil || dirEntries == "" || dirEntries == "[]" {
			return 0
		}

		// Parse entries - try both formats
		var content struct {
			Dirents []FSEntry `json:"dirents"`
		}
		if err := json.Unmarshal([]byte(dirEntries), &content); err != nil {
			var entries []FSEntry
			if err := json.Unmarshal([]byte(dirEntries), &entries); err != nil {
				return 0
			}
			content.Dirents = entries
		}

		// Update each child
		for _, entry := range content.Dirents {
			if entry.Name == "" || entry.ID == "" {
				continue
			}

			// Compute full path
			var fullPath string
			if parentPath == "/" {
				fullPath = "/" + entry.Name
			} else {
				fullPath = parentPath + "/" + entry.Name
			}

			// Update obj_name and full_path
			err := h.db.Session().Query(`
				UPDATE fs_objects SET obj_name = ?, full_path = ? WHERE library_id = ? AND fs_id = ?
			`, entry.Name, fullPath, libraryID, entry.ID).Exec()
			if err == nil {
				updated++
			}

			// If this is a directory (mode 16384 = directory), recurse
			if entry.Mode == 16384 {
				updated += traverseDir(entry.ID, fullPath)
			}
		}

		return updated
	}

	// Start traversal from root
	updated := traverseDir(rootFSID, "/")
	if updated > 0 {
		log.Printf("updateFullPaths: updated %d paths for library %s", updated, libraryID)
	}
}

// updateLibraryHeadWithStats advances the canonical head plus canonical stats in
// one conditional update, applies the matching storage-counter delta, then
// synchronizes the derived projection rows. The baseline for the counter delta
// is derived from the previous commit's immutable tree rather than from
// libraries.size_bytes / file_count: a stale-read of those mutable columns
// (the same lag this function's notBefore retry guards against on the read
// side) would otherwise produce an incorrect delta. Counters run before the
// projection because counters are accumulative and cannot be safely re-applied
// from a fresh caller after the ErrHeadConflict the retry would now hit; the
// projection sync is fail-hard so the integration contract that "after 200,
// libraries_by_id and the admin projection are visible" is preserved.
//
// A CAS that ends in an error is settled before it is reported
// (v2.SettleLibraryHeadUpdate); errSyncHeadCASUncertain means that failed.
//
// Several requests can publish the same desktop commit, and only the one that
// won may count its storage. commitIsOwn says that no other request can publish
// commitID, as with an auto-merge.
func (h *SyncHandler) updateLibraryHeadWithStats(orgID, repoID, commitID, userID, expectedHead string, commitIsOwn bool) error {
	now := time.Now().Truncate(time.Millisecond)
	previousCommitID := expectedHead
	previousSize, previousFileCount := h.commitTreeStats(repoID, previousCommitID)
	totalSize, fileCount, err := h.commitTreeStatsStrict(repoID, commitID)
	if err != nil {
		return err
	}
	publish := func() (bool, string, error) {
		casState := map[string]interface{}{}
		applied, err := h.db.Session().Query(`
			UPDATE libraries SET head_commit_id = ?, updated_at = ?, size_bytes = ?, file_count = ?
			WHERE org_id = ? AND library_id = ?
			IF head_commit_id = ?
		`, commitID, now, totalSize, fileCount, orgID, repoID, expectedHead).
			SerialConsistency(db.LibraryHeadSerialConsistency).
			MapScanCAS(casState)
		currentHead, _ := casState["head_commit_id"].(string)
		commitIsOwn = commitIsOwn || (applied && err == nil)
		return applied, currentHead, err
	}
	applied, currentHead, err := publish()
	if err != nil {
		settlement, observedHead, settleErr := v2.NewFSHelper(h.db).SettleLibraryHeadUpdate(v2.LibraryHeadUpdate{
			OrgID: orgID, RepoID: repoID, CommitID: commitID, ExpectedHead: expectedHead, Publish: publish,
		}, err)
		if settlement == v2.LibraryHeadUnsettled {
			return fmt.Errorf("%w: conditional head update failed: %w", errSyncHeadCASUncertain, errors.Join(err, settleErr))
		}
		if settlement == v2.LibraryHeadPublished {
			return h.finishSettledSyncHead(orgID, repoID, commitID, userID, expectedHead, now, commitIsOwn, totalSize-previousSize, fileCount-previousFileCount)
		}
		applied, currentHead = false, observedHead
	}
	if !applied {
		return &syncHeadConflictError{expectedHead: expectedHead, currentHead: currentHead}
	}

	if err := h.applySyncHeadPostCASMutations(orgID, repoID, userID, commitID, now, totalSize, fileCount, totalSize-previousSize, fileCount-previousFileCount); err != nil {
		return fmt.Errorf("%w: %w", errSyncHeadPostCAS, err)
	}

	log.Printf("[updateLibraryStats] Updated library %s: size=%d bytes, files=%d", repoID, totalSize, fileCount)
	return nil
}

// finishSettledSyncHead does the work that follows a publication whose HEAD
// update ended in an error. The update also wrote publishedAt, so while the
// commit is HEAD the row tells whether this request won. If another one did, it
// counts the storage, and this one answers like any other request that finds its
// commit published.
//
// Once HEAD has moved on nothing tells who won, and the storage is not added a
// second time. An idempotent retry may already have repaired any total, so the
// library's is set from its row, and the ones of the owner, the organization and
// the platform are always queued for reconciliation.
func (h *SyncHandler) finishSettledSyncHead(orgID, repoID, commitID, userID, expectedHead string, publishedAt time.Time, commitIsOwn bool, deltaBytes, deltaFiles int64) error {
	headCommitID, row, err := db.ReadSettledLibraryHeadRow(h.db.Session(), orgID, repoID)
	if err != nil {
		return fmt.Errorf("%w: read the settled head of %s: %w", errSyncHeadCASUncertain, repoID, err)
	}
	state := syncLibraryDerivedState{HeadCommitID: headCommitID, ProjectionRow: row}
	if headCommitID == commitID && !commitIsOwn {
		if !row.UpdatedAt.Equal(publishedAt) {
			return &syncHeadConflictError{expectedHead: expectedHead, currentHead: commitID}
		}
		commitIsOwn = true
	}

	var countErr error
	if commitIsOwn {
		countErr = traffic.AdjustStorageCountersByDeltaSync(h.db, orgID, userID, "", deltaBytes, deltaFiles)
	}
	if err := h.queueAggregateStorageReconciliation(orgID, row.OwnerID); err != nil {
		return fmt.Errorf("%w: %w", errSyncHeadPostCAS, errors.Join(countErr, err))
	}
	if err := h.reconcilePublishedSyncLibraryStorage(orgID, repoID, state); err != nil {
		return fmt.Errorf("%w: %w", errSyncHeadPostCAS, errors.Join(countErr, err))
	}
	if err := h.writeSyncLibraryDerivedState(repoID, state); err != nil {
		return fmt.Errorf("%w: sync derived state for %s: %w", errSyncHeadPostCAS, repoID, errors.Join(countErr, err))
	}
	if countErr != nil {
		return fmt.Errorf("%w: sync storage counters for %s: %w", errSyncHeadRepairPending, repoID, countErr)
	}
	return nil
}

func (h *SyncHandler) applySyncHeadPostCASMutations(orgID, repoID, userID, commitID string, notBefore time.Time, totalSize, fileCount, deltaBytes, deltaFiles int64) error {
	if err := traffic.AdjustStorageCountersByDeltaSync(h.db, orgID, userID, repoID, deltaBytes, deltaFiles); err != nil {
		if repairErr := h.repairPublishedSyncHeadAfterCounterFailure(orgID, repoID, commitID, notBefore, totalSize, fileCount); repairErr != nil {
			return errors.Join(
				fmt.Errorf("sync storage counters for %s: %w", repoID, err),
				repairErr,
			)
		}
		return errors.Join(
			errSyncHeadRepairPending,
			fmt.Errorf("sync storage counters for %s: %w", repoID, err),
		)
	}

	if err := h.syncLibraryHeadDerivedState(orgID, repoID, commitID, notBefore, totalSize, fileCount); err != nil {
		if retryErr := h.syncLibraryHeadDerivedState(orgID, repoID, commitID, notBefore, totalSize, fileCount); retryErr != nil {
			return errors.Join(
				fmt.Errorf("sync derived state for %s: %w", repoID, err),
				retryErr,
			)
		}
	}
	return nil
}

func (h *SyncHandler) readLibraryHead(orgID, repoID string) (string, error) {
	var currentHead string
	if err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&currentHead); err != nil {
		return "", err
	}
	return currentHead, nil
}

func (h *SyncHandler) readSyncTargetCommit(repoID, commitID string) (string, string, error) {
	var parentID *string
	var rootFSID string
	if err := h.db.Session().Query(`
		SELECT parent_id, root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID).Scan(&parentID, &rootFSID); err != nil {
		return "", "", err
	}
	commitParent := ""
	if parentID != nil {
		commitParent = *parentID
	}
	return commitParent, rootFSID, nil
}

func (h *SyncHandler) readCommitRootFSID(repoID, commitID string) (string, error) {
	if commitID == "" {
		return "", nil
	}

	var rootFSID string
	if err := h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID).Scan(&rootFSID); err != nil {
		return "", err
	}
	return rootFSID, nil
}

func (h *SyncHandler) syncCommitHasAncestor(repoID, commitID, ancestorID string) (bool, error) {
	if commitID == "" || ancestorID == "" {
		return false, nil
	}

	current := commitID
	for depth := 0; depth < 1024; depth++ {
		if current == ancestorID {
			return true, nil
		}

		var parentID *string
		if err := h.db.Session().Query(`
			SELECT parent_id FROM commits WHERE library_id = ? AND commit_id = ?
		`, repoID, current).Scan(&parentID); err != nil {
			return false, err
		}
		if parentID == nil || *parentID == "" {
			return false, nil
		}
		current = *parentID
	}

	return false, fmt.Errorf("commit ancestry walk exceeded limit for repo %s from %s toward %s", repoID, commitID, ancestorID)
}

func (h *SyncHandler) readSyncDirectoryEntries(repoID, fsID string) ([]FSEntry, error) {
	if fsID == "" || fsID == strings.Repeat("0", 40) {
		return []FSEntry{}, nil
	}

	var objType string
	var entriesJSON string
	err := h.db.Session().Query(`
		SELECT obj_type, dir_entries FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, fsID).Scan(&objType, &entriesJSON)
	if err != nil {
		return nil, err
	}
	if objType != "dir" {
		return nil, fmt.Errorf("fs_object %s is %s, want dir", fsID, objType)
	}
	if entriesJSON == "" || entriesJSON == "[]" {
		return []FSEntry{}, nil
	}

	var entries []FSEntry
	if err := json.Unmarshal([]byte(entriesJSON), &entries); err != nil {
		return nil, fmt.Errorf("failed to parse dir entries for %s: %w", fsID, err)
	}
	return entries, nil
}

func (h *SyncHandler) createSyncDirectoryFSObject(repoID string, entries []FSEntry) (string, error) {
	ordered := append([]FSEntry(nil), entries...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	entriesJSON, err := json.Marshal(ordered)
	if err != nil {
		return "", fmt.Errorf("failed to marshal merged directory entries: %w", err)
	}
	fsContent := map[string]interface{}{"version": 1, "type": 3, "dirents": json.RawMessage(entriesJSON)}
	fsContentJSON, err := json.Marshal(fsContent)
	if err != nil {
		return "", fmt.Errorf("failed to marshal merged directory object: %w", err)
	}
	hash := sha1.Sum(fsContentJSON)
	fsID := hex.EncodeToString(hash[:])
	authorized, err := db.AuthorizeFSObjectProjection(context.Background(), h.db.Session(), db.FSObjectProjection{
		LibraryID: repoID, FSID: fsID, ObjectType: "dir", DirectoryEntries: string(entriesJSON), MTime: time.Now().Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("authorize merged directory %s: %w", fsID, err)
	}
	if err := db.MaterializeAuthorizedFSObject(h.db.Session(), authorized); err != nil {
		return "", fmt.Errorf("failed to store merged directory %s: %w", fsID, err)
	}
	return fsID, nil
}

func (h *SyncHandler) createSyncAutoMergeCommit(repoID, userID, parentCommitID, rootFSID, description string) (string, error) {
	attemptID := strings.TrimSpace(newSyncPublishAttemptIDFn())
	if attemptID == "" {
		return "", errors.New("create auto-merge commit: empty attempt ID")
	}
	commitData := fmt.Sprintf("%s:%s:%s:%s", repoID, rootFSID, description, attemptID)
	hash := sha1.Sum([]byte(commitData))
	commitID := hex.EncodeToString(hash[:])
	authorized, err := db.AuthorizeCommitProjection(context.Background(), h.db.Session(), db.CommitProjection{
		LibraryID: repoID, CommitID: commitID, ParentID: parentCommitID, RootFSID: rootFSID,
		CreatorID: userID, Description: description, CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		return "", fmt.Errorf("authorize auto-merge commit: %w", err)
	}
	if err := db.MaterializeAuthorizedCommit(h.db.Session(), authorized); err != nil {
		return "", fmt.Errorf("failed to create auto-merge commit: %w", err)
	}
	return commitID, nil
}

func syncEntryEquivalent(a, b *FSEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.Mode == b.Mode
}

func syncEntrySlicesEquivalent(left, right []FSEntry) bool {
	if len(left) != len(right) {
		return false
	}

	leftOrdered := append([]FSEntry(nil), left...)
	rightOrdered := append([]FSEntry(nil), right...)
	sort.SliceStable(leftOrdered, func(i, j int) bool {
		return leftOrdered[i].Name < leftOrdered[j].Name
	})
	sort.SliceStable(rightOrdered, func(i, j int) bool {
		return rightOrdered[i].Name < rightOrdered[j].Name
	})

	for idx := range leftOrdered {
		if leftOrdered[idx].Name != rightOrdered[idx].Name {
			return false
		}
		if !syncEntryEquivalent(&leftOrdered[idx], &rightOrdered[idx]) {
			return false
		}
	}

	return true
}

func syncEntryIsDir(entry *FSEntry) bool {
	if entry == nil {
		return false
	}
	return (entry.Mode & 0040000) != 0
}

func preferredSyncMergeEntry(current, target, base *FSEntry, mergedID string) FSEntry {
	chosen := current
	if chosen == nil {
		chosen = target
	}
	if chosen == nil {
		chosen = base
	}
	entry := *chosen
	if target != nil && (current == nil || target.Mtime > current.Mtime) {
		entry = *target
	}
	if mergedID != "" {
		entry.ID = mergedID
	}
	return entry
}

func (h *SyncHandler) mergeSyncDirectoryEntry(repoID string, base, current, target *FSEntry) (FSEntry, bool, error) {
	switch {
	case base == nil && current == nil && target == nil:
		return FSEntry{}, false, nil
	case base == nil && current != nil && target == nil:
		return *current, true, nil
	case base == nil && current == nil && target != nil:
		return *target, true, nil
	case base == nil && current != nil && target != nil:
		if syncEntryEquivalent(current, target) {
			return preferredSyncMergeEntry(current, target, nil, current.ID), true, nil
		}
		if syncEntryIsDir(current) && syncEntryIsDir(target) {
			mergedChildFSID, err := h.mergeSyncDirectoryTrees(repoID, "", current.ID, target.ID)
			if err != nil {
				return FSEntry{}, false, err
			}
			return preferredSyncMergeEntry(current, target, nil, mergedChildFSID), true, nil
		}
		return FSEntry{}, false, errSyncHeadAutoMergeConflict
	case base != nil && current == nil && target == nil:
		return FSEntry{}, false, nil
	case base != nil && current != nil && target == nil:
		if syncEntryEquivalent(current, base) {
			return FSEntry{}, false, nil
		}
		return FSEntry{}, false, errSyncHeadAutoMergeConflict
	case base != nil && current == nil && target != nil:
		if syncEntryEquivalent(target, base) {
			return FSEntry{}, false, nil
		}
		return FSEntry{}, false, errSyncHeadAutoMergeConflict
	default:
		if syncEntryEquivalent(current, base) && syncEntryEquivalent(target, base) {
			return *base, true, nil
		}
		if syncEntryEquivalent(current, base) {
			return *target, true, nil
		}
		if syncEntryEquivalent(target, base) {
			return *current, true, nil
		}
		if syncEntryEquivalent(current, target) {
			return preferredSyncMergeEntry(current, target, base, current.ID), true, nil
		}
		if syncEntryIsDir(base) && syncEntryIsDir(current) && syncEntryIsDir(target) {
			mergedChildFSID, err := h.mergeSyncDirectoryTrees(repoID, base.ID, current.ID, target.ID)
			if err != nil {
				return FSEntry{}, false, err
			}
			return preferredSyncMergeEntry(current, target, base, mergedChildFSID), true, nil
		}
		return FSEntry{}, false, errSyncHeadAutoMergeConflict
	}
}

func (h *SyncHandler) mergeSyncDirectoryTrees(repoID, baseFSID, currentFSID, targetFSID string) (string, error) {
	baseEntries, err := h.readSyncDirectoryEntries(repoID, baseFSID)
	if err != nil {
		return "", fmt.Errorf("failed to read base dir %s: %w", baseFSID, err)
	}
	currentEntries, err := h.readSyncDirectoryEntries(repoID, currentFSID)
	if err != nil {
		return "", fmt.Errorf("failed to read current dir %s: %w", currentFSID, err)
	}
	targetEntries, err := h.readSyncDirectoryEntries(repoID, targetFSID)
	if err != nil {
		return "", fmt.Errorf("failed to read target dir %s: %w", targetFSID, err)
	}

	baseByName := make(map[string]FSEntry, len(baseEntries))
	for _, entry := range baseEntries {
		baseByName[entry.Name] = entry
	}
	currentByName := make(map[string]FSEntry, len(currentEntries))
	for _, entry := range currentEntries {
		currentByName[entry.Name] = entry
	}
	targetByName := make(map[string]FSEntry, len(targetEntries))
	for _, entry := range targetEntries {
		targetByName[entry.Name] = entry
	}

	nameSet := make(map[string]struct{}, len(baseByName)+len(currentByName)+len(targetByName))
	for name := range baseByName {
		nameSet[name] = struct{}{}
	}
	for name := range currentByName {
		nameSet[name] = struct{}{}
	}
	for name := range targetByName {
		nameSet[name] = struct{}{}
	}

	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)

	mergedEntries := make([]FSEntry, 0, len(names))
	for _, name := range names {
		var baseEntry, currentEntry, targetEntry *FSEntry
		if entry, ok := baseByName[name]; ok {
			entryCopy := entry
			baseEntry = &entryCopy
		}
		if entry, ok := currentByName[name]; ok {
			entryCopy := entry
			currentEntry = &entryCopy
		}
		if entry, ok := targetByName[name]; ok {
			entryCopy := entry
			targetEntry = &entryCopy
		}

		mergedEntry, keep, err := h.mergeSyncDirectoryEntry(repoID, baseEntry, currentEntry, targetEntry)
		if err != nil {
			return "", err
		}
		if keep {
			mergedEntries = append(mergedEntries, mergedEntry)
		}
	}

	if syncEntrySlicesEquivalent(mergedEntries, currentEntries) {
		return currentFSID, nil
	}
	if syncEntrySlicesEquivalent(mergedEntries, targetEntries) {
		return targetFSID, nil
	}

	return h.createSyncDirectoryFSObject(repoID, mergedEntries)
}

func shortSyncCommitID(commitID string) string {
	if len(commitID) <= 8 {
		return commitID
	}
	return commitID[:8]
}

func isEmptySyncFSID(fsID string) bool {
	fsID = strings.TrimSpace(fsID)
	return fsID == "" || fsID == emptySyncFSID40
}

type syncCommitFileReference struct {
	fsID     string
	blockIDs []string
}

const syncReachableFileBatchSize = 128

type syncCommitBlockDelta struct {
	addedFiles                   []syncCommitFileReference
	removedFiles                 []syncCommitFileReference
	canonicalAddedBlockIDsByFile map[string][]string
	resolvedAddedBlockIDs        []string
	publishAttemptID             string // fresh pub: identity; never the target commit ID
}

func (d syncCommitBlockDelta) addedBlockIDs() []string {
	if len(d.addedFiles) == 0 {
		return nil
	}
	blockIDs := make([]string, 0)
	for _, file := range d.addedFiles {
		blockIDs = append(blockIDs, file.blockIDs...)
	}
	return blockIDs
}

// syncFlattenCanonicalBlockIDs returns one deterministic, de-duplicated flat
// list from the per-file canonical mapping. Staging and finalize both consume
// this result so the publish attempt never needs a second SHA-1 mapping pass.
func syncFlattenCanonicalBlockIDs(canonicalByFile map[string][]string) []string {
	if len(canonicalByFile) == 0 {
		return nil
	}
	fsIDs := make([]string, 0, len(canonicalByFile))
	for fsID, blockIDs := range canonicalByFile {
		if len(blockIDs) == 0 {
			continue
		}
		fsIDs = append(fsIDs, fsID)
	}
	sort.Strings(fsIDs)
	seen := make(map[string]struct{})
	flat := make([]string, 0)
	for _, fsID := range fsIDs {
		for _, blockID := range canonicalByFile[fsID] {
			blockID = db.NormalizeBlockID(blockID)
			if blockID == "" {
				continue
			}
			if _, ok := seen[blockID]; ok {
				continue
			}
			seen[blockID] = struct{}{}
			flat = append(flat, blockID)
		}
	}
	return flat
}

func syncBlockUploadOperationID(repoID, blockID string) string {
	return "sync:" + repoID + ":" + blockID
}

func (h *SyncHandler) loadSyncFileBlockIDs(repoID string, fileIDs []string) (map[string][]string, error) {
	resolved := make(map[string][]string, len(fileIDs))
	if len(fileIDs) == 0 {
		return resolved, nil
	}

	want := make(map[string]struct{}, len(fileIDs))
	ordered := make([]string, 0, len(fileIDs))
	for _, fileID := range fileIDs {
		fileID = strings.TrimSpace(fileID)
		if fileID == "" {
			continue
		}
		if _, seen := want[fileID]; seen {
			continue
		}
		want[fileID] = struct{}{}
		ordered = append(ordered, fileID)
	}

	for start := 0; start < len(ordered); start += syncReachableFileBatchSize {
		end := start + syncReachableFileBatchSize
		if end > len(ordered) {
			end = len(ordered)
		}

		iter := h.db.Session().Query(`
			SELECT fs_id, obj_type, block_ids FROM fs_objects WHERE library_id = ? AND fs_id IN ?
		`, repoID, ordered[start:end]).Iter()

		var fsID string
		var objType string
		var blockIDs []string
		for iter.Scan(&fsID, &objType, &blockIDs) {
			if objType != "file" {
				_ = iter.Close()
				return nil, fmt.Errorf("unsupported fs_object type %q for %s", objType, fsID)
			}
			normalized := db.NormalizeBlockIDs(blockIDs)
			if len(normalized) == 0 {
				resolved[fsID] = nil
				continue
			}
			resolved[fsID] = normalized
		}
		if err := iter.Close(); err != nil {
			return nil, fmt.Errorf("load file fs_objects %v: %w", ordered[start:end], err)
		}
	}

	for _, fileID := range ordered {
		if _, ok := resolved[fileID]; !ok {
			return nil, fmt.Errorf("load fs_object %s: not found", fileID)
		}
	}

	return resolved, nil
}

func (h *SyncHandler) collectSyncReachableFiles(repoID, rootFSID string) (map[string][]string, error) {
	files := make(map[string][]string)
	if isEmptySyncFSID(rootFSID) {
		return files, nil
	}
	visited := make(map[string]struct{})
	var walk func(string) error
	walk = func(fsID string) error {
		if isEmptySyncFSID(fsID) {
			return nil
		}
		fsID = strings.TrimSpace(fsID)
		if _, seen := visited[fsID]; seen {
			return nil
		}
		visited[fsID] = struct{}{}

		objType, dirEntries, blockIDs, err := loadSyncFSObjectFn(h, repoID, fsID)
		if err != nil {
			return fmt.Errorf("load fs_object %s: %w", fsID, err)
		}

		switch objType {
		case "file":
			normalized := db.NormalizeBlockIDs(blockIDs)
			if len(normalized) != 0 {
				files[fsID] = normalized
			}
			return nil
		case "dir":
			if dirEntries == "" || dirEntries == "[]" {
				return nil
			}
			var entries []FSEntry
			if err := json.Unmarshal([]byte(dirEntries), &entries); err != nil {
				return fmt.Errorf("parse dir_entries for %s: %w", fsID, err)
			}
			fileIDs := make([]string, 0, len(entries))
			dirIDs := make([]string, 0, len(entries))
			fallbackIDs := make([]string, 0)
			for _, entry := range entries {
				if isEmptySyncFSID(entry.ID) {
					continue
				}
				switch entry.Mode {
				case 33188:
					fileIDs = append(fileIDs, entry.ID)
				case 16384:
					dirIDs = append(dirIDs, entry.ID)
				default:
					fallbackIDs = append(fallbackIDs, entry.ID)
				}
			}
			fileBlockIDs, err := loadSyncFileBlockIDsFn(h, repoID, fileIDs)
			if err != nil {
				return err
			}
			for fileID, resolvedBlockIDs := range fileBlockIDs {
				if len(resolvedBlockIDs) == 0 {
					continue
				}
				files[fileID] = append([]string(nil), resolvedBlockIDs...)
			}
			for _, childID := range dirIDs {
				if err := walk(childID); err != nil {
					return err
				}
			}
			for _, childID := range fallbackIDs {
				if err := walk(childID); err != nil {
					return err
				}
			}
			return nil
		default:
			return fmt.Errorf("unsupported fs_object type %q for %s", objType, fsID)
		}
	}

	if err := walk(rootFSID); err != nil {
		return nil, err
	}
	return files, nil
}

func (h *SyncHandler) collectSyncCommitFiles(repoID, commitID string) (map[string][]string, error) {
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return map[string][]string{}, nil
	}
	rootFSID, err := h.readCommitRootFSID(repoID, commitID)
	if err != nil {
		return nil, fmt.Errorf("read root fs_id for commit %s: %w", commitID, err)
	}
	return h.collectSyncReachableFiles(repoID, rootFSID)
}

// buildSyncCommitBlockDelta computes the file-level block reference delta between
// targetCommitID and its immediate parent.
//
// INVARIANT (load-bearing): the head only ever advances by exactly one generation
// — either a direct fast-forward where the target's parent IS the current head
// (enforced in handleSyncHeadPromotion) or an auto-merge commit whose parent IS
// the current head (createSyncAutoMergeCommit). A single-generation diff therefore
// captures every newly-reachable file, so registering fs: references for the added
// files covers the whole transition. If a future change ever allows the head to
// jump multiple generations at once, files added by skipped intermediate commits
// would never get their permanent references and this delta must be revisited.
func (h *SyncHandler) buildSyncCommitBlockDelta(repoID, targetCommitID string) (syncCommitBlockDelta, error) {
	parentCommitID, _, err := h.readSyncTargetCommit(repoID, targetCommitID)
	if err != nil {
		return syncCommitBlockDelta{}, fmt.Errorf("read target commit %s: %w", targetCommitID, err)
	}

	parentFiles, err := h.collectSyncCommitFiles(repoID, parentCommitID)
	if err != nil {
		return syncCommitBlockDelta{}, fmt.Errorf("collect parent commit %s files: %w", parentCommitID, err)
	}
	targetFiles, err := h.collectSyncCommitFiles(repoID, targetCommitID)
	if err != nil {
		return syncCommitBlockDelta{}, fmt.Errorf("collect target commit %s files: %w", targetCommitID, err)
	}

	delta := syncCommitBlockDelta{}
	for fsID, blockIDs := range targetFiles {
		if _, existed := parentFiles[fsID]; existed {
			continue
		}
		delta.addedFiles = append(delta.addedFiles, syncCommitFileReference{fsID: fsID, blockIDs: append([]string(nil), blockIDs...)})
	}
	for fsID, blockIDs := range parentFiles {
		if _, stillPresent := targetFiles[fsID]; stillPresent {
			continue
		}
		delta.removedFiles = append(delta.removedFiles, syncCommitFileReference{fsID: fsID, blockIDs: append([]string(nil), blockIDs...)})
	}
	sort.Slice(delta.addedFiles, func(i, j int) bool { return delta.addedFiles[i].fsID < delta.addedFiles[j].fsID })
	sort.Slice(delta.removedFiles, func(i, j int) bool { return delta.removedFiles[i].fsID < delta.removedFiles[j].fsID })
	return delta, nil
}

func (h *SyncHandler) resolveSyncBlockIDsPositional(orgID, repoID string, blockIDs []string) ([]string, error) {
	if len(blockIDs) == 0 {
		return nil, nil
	}
	representationID, err := h.resolveSyncBlockRepresentationID(orgID, repoID)
	if err != nil {
		return nil, err
	}
	return streaming.BatchResolveBlockIDs(h.db, orgID, representationID, blockIDs)
}

func (h *SyncHandler) stageSyncCommitBlockDelta(orgID, repoID, targetCommitID string) (syncCommitBlockDelta, error) {
	delta, err := buildSyncCommitBlockDeltaFn(h, repoID, targetCommitID)
	if err != nil {
		return syncCommitBlockDelta{}, err
	}
	delta.publishAttemptID = strings.TrimSpace(newSyncPublishAttemptIDFn())
	if delta.publishAttemptID == "" {
		return syncCommitBlockDelta{}, fmt.Errorf("create publish attempt ID for sync commit %s: empty ID", targetCommitID)
	}
	canonicalByFile, err := h.resolveSyncCommitAddedFilesCanonical(orgID, repoID, delta.addedFiles)
	if err != nil {
		return syncCommitBlockDelta{}, err
	}
	delta.canonicalAddedBlockIDsByFile = canonicalByFile
	resolved, err := stageSyncPublishAttemptReferencesFn(h.db, orgID, repoID, delta.publishAttemptID, syncFlattenCanonicalBlockIDs(canonicalByFile), nil)
	if err != nil {
		return syncCommitBlockDelta{}, fmt.Errorf("stage publish-attempt refs for sync commit %s: %w", targetCommitID, err)
	}
	delta.resolvedAddedBlockIDs = resolved
	return delta, nil
}

func (h *SyncHandler) removeSyncCommitFileReferences(orgID, repoID string, removedFiles []syncCommitFileReference) error {
	// fs:* references track persisted fs_objects, not membership in the current
	// HEAD. The retention/reachability GC owns removing these rows after the
	// fs_object itself is no longer retained.
	return nil
}

func (h *SyncHandler) finalizeSyncCommitBlockDelta(orgID, repoID, targetCommitID string, delta syncCommitBlockDelta) error {
	if strings.TrimSpace(delta.publishAttemptID) == "" {
		return fmt.Errorf("finalize sync commit %s: missing publication attempt ID", targetCommitID)
	}
	if len(delta.resolvedAddedBlockIDs) == 0 && len(delta.addedBlockIDs()) > 0 {
		if len(delta.canonicalAddedBlockIDsByFile) == 0 {
			return fmt.Errorf("finalize sync commit %s: missing canonical added block IDs", targetCommitID)
		}
		delta.resolvedAddedBlockIDs = syncFlattenCanonicalBlockIDs(delta.canonicalAddedBlockIDsByFile)
	}

	fsHelper := v2.NewFSHelper(h.db)
	if err := promoteSyncPublishAttemptReferencesFn(h.db, orgID, delta.publishAttemptID, delta.resolvedAddedBlockIDs, func() error {
		for _, file := range delta.addedFiles {
			blockIDs := file.blockIDs
			if canonical, ok := delta.canonicalAddedBlockIDsByFile[file.fsID]; ok {
				blockIDs = canonical
			}
			if err := fsHelper.RegisterFSObjectBlockReferences(orgID, repoID, file.fsID, blockIDs); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("promote publish-attempt refs for sync commit %s: %w", targetCommitID, err)
	}
	if err := h.removeSyncCommitFileReferences(orgID, repoID, delta.removedFiles); err != nil {
		return err
	}
	// Sync upload up: references remain until Cassandra TTL. Phase 0 discovers
	// their trackers after expiry; permanent fs: refs now own published liveness.
	h.finalizedBlockDeltas.mark(repoID, targetCommitID)
	return nil
}

// --- W2 Sync PutBlock -> HEAD publication continuity -----------------------
//
// The pieces below close the scoped pre-HEAD gap, for currently observable
// PutBlock provenance, in the two CONDITIONAL rows of the R3 provenance
// inventory (docs/R3-LIVENESS-CONTINUITY.md) for the Sync funnel: "Sync
// PutBlock followed by HEAD" and "Sync retry from another pod within the
// same provisional TTL". Those rows stay CONDITIONAL, not PROVEN_CONTINUOUS —
// provenance that has already lapsed before this gate runs is a separate,
// still-open case (ISSUE-SYNC-PUTBLOCK-EXPIRED-PROVENANCE-01). Before this,
// own liveness for a block a client
// PutBlock'd was a single fire-and-forget up:sync:<repo>:<block> reference
// with a fixed 48h TTL (db.ProvisionalBlockReferenceTTLSeconds) that HEAD
// never renewed, verified, or re-checked against the block's physical
// placement. This mirrors the pattern already proven for CreateFileFromBlocks
// (PR #205, internal/api/v2/publish_repair.go): own liveness renewed (never
// fabricated from an absent observation) and exact physical placement
// re-validated fail-closed during the final pre-HEAD readiness phase, durable
// repair intent staged only after that readiness phase succeeds, and
// post-HEAD settlement that only ever promotes on positive reachability.
//
// Only blocks with an observed up:sync:<repo>:<block> are renewed. Exact
// placement validation covers every canonical block in the added-file delta,
// including CheckBlocks dedup with no PutBlock. The captured placements are
// checked again after durable repair acquisition so a late repair cannot
// authorize publication of a placement GC already condemned or retired.

// syncBlockUploadReferrer is the up: referrer key PutBlock establishes for a
// block's own upload-provisional liveness (syncBlockUploadOperationID).
func syncBlockUploadReferrer(repoID, blockID string) string {
	return db.BlockReferrerForUpload(syncBlockUploadOperationID(repoID, blockID))
}

// syncBlockReferenceExistsLocalQuorumFn is the fast-path exact-referrer
// check: same-DC, zero WAN. A hit or an error both settle the scope-gate
// answer without ever reaching the global fallback below.
var syncBlockReferenceExistsLocalQuorumFn = func(h *SyncHandler, orgID, blockID, referrer string) (bool, error) {
	return h.db.BlockReferenceExistsLocalQuorum(orgID, blockID, referrer)
}

// syncBlockReferenceExistsEachQuorumFn is the cross-DC fallback, reached only
// when the local read cleanly reports absent (see syncBlockHasOwnLivenessProvenanceFn).
// It resolves ISSUE-SYNC-PUTBLOCK-CROSS-DC-PROVENANCE-VISIBILITY-01: a local
// LOCAL_QUORUM miss does not prove PutBlock never happened elsewhere, only
// that this datacenter has not yet observed it.
var syncBlockReferenceExistsEachQuorumFn = func(h *SyncHandler, orgID, blockID, referrer string) (bool, error) {
	return h.db.BlockReferenceExistsEachQuorum(orgID, blockID, referrer)
}

// syncBlockHasOwnLivenessProvenanceFn reports whether blockID currently has a
// live up:sync:<repo>:<block> reference, anywhere. This is the PRE-HEAD scope
// gate for renewal: only blocks that pass it have their upload pin renewed before the HEAD CAS
// (ensureSyncCommitBlockPublicationReadiness). It must never be used to
// create a reference — only to decide whether one already exists. The
// POST-HEAD best-effort renewal path uses
// syncBlockHasOwnLivenessProvenanceLocalOnlyFn instead, deliberately -- see
// that var's doc comment for why the two must not share this one.
//
// A local LOCAL_QUORUM hit or a local read error both settle the answer
// immediately -- the same-DC path pays zero added WAN, and a local error
// fails closed exactly as before, with no fallback attempted. Only a clean
// local "not found" is ambiguous (real absence vs. cross-DC replication not
// yet converged) and escalates to the EACH_QUORUM fallback, whose own
// result (found, absent, or error) is returned as-is: a global miss means
// there is no currently observable live up:sync:<repo>:<block> provenance
// (not the same as "PutBlock never happened" -- provenance past its 48h
// TTL is indistinguishable from never-existed, see
// ISSUE-SYNC-PUTBLOCK-EXPIRED-PROVENANCE-01), and the block stays untouched
// by the readiness pipeline below (never fabricate one from the commit
// delta); a global error fails closed, exactly like a local error.
var syncBlockHasOwnLivenessProvenanceFn = func(h *SyncHandler, orgID, repoID, blockID string) (bool, error) {
	referrer := syncBlockUploadReferrer(repoID, blockID)
	found, err := syncBlockReferenceExistsLocalQuorumFn(h, orgID, blockID, referrer)
	if err != nil || found {
		return found, err
	}
	return syncBlockReferenceExistsEachQuorumFn(h, orgID, blockID, referrer)
}

// syncBlockHasOwnLivenessProvenanceLocalOnlyFn is the POST-HEAD analog of
// syncBlockHasOwnLivenessProvenanceFn, used only by
// renewSyncCommitBlockOwnLivenessBestEffort. It is LOCAL_QUORUM only,
// deliberately never escalating to the EACH_QUORUM fallback, matching this
// package's behavior before ISSUE-SYNC-PUTBLOCK-CROSS-DC-PROVENANCE-VISIBILITY-01's
// fix (which is scoped to the pre-HEAD gate only, not this best-effort path).
//
// Why the split: syncCommitProvenancedBlockIDs is called from both the
// pre-HEAD gate and this post-HEAD renewal, so adding the EACH_QUORUM
// fallback to the shared syncBlockHasOwnLivenessProvenanceFn would silently
// have given this path a new cross-DC availability dependency it never had
// and does not need. Unlike the pre-HEAD gate -- a one-shot decision before
// an irreversible HEAD CAS, where a false "not provenanced" permanently
// skips renewal and exact-placement validation for that commit -- this
// path runs on repairPublishedSyncCommitBlockDelta's idempotent retry path,
// which stages its own fresh pub: handshake before this call and reconciles
// under that protection regardless of whether this specific renewal
// succeeds; it does NOT assume the commit's permanent block_references
// already exist here (this repair exists precisely to heal a prior publish
// whose finalize did not complete, so they may not). ISSUE-SYNC-PUTBLOCK-CROSS-DC-PROVENANCE-VISIBILITY-01
// closes a gap in the pre-HEAD gate specifically; this post-HEAD renewal
// had no such gap on main (it was already LOCAL_QUORUM-only, and nothing
// about that was broken), so the correct move is to preserve its exact
// prior behavior rather than fold it into the pre-HEAD fix's scope. A
// LOCAL_QUORUM miss just means this pass does not renew the up: pin for
// that block; it is not itself logged (only an error return is, by
// renewSyncCommitBlockOwnLivenessBestEffort's caller) and does not block
// the repair -- exactly as it already behaved before this issue existed.
var syncBlockHasOwnLivenessProvenanceLocalOnlyFn = func(h *SyncHandler, orgID, repoID, blockID string) (bool, error) {
	return h.db.BlockReferenceExistsLocalQuorum(orgID, blockID, syncBlockUploadReferrer(repoID, blockID))
}

// syncCommitBlockPlacement is the physical placement of one canonical block,
// resolved fresh at publication-readiness time. It mirrors the shape of v2's
// commitBlockPlacement (internal/api/v2/file_from_blocks.go) but stays
// package-local: sync's up: referrer identity (syncBlockUploadOperationID) is
// its own, distinct from v2's per-session/per-borrow identities, so the two
// are resolved independently rather than sharing an unexported v2 type.
type syncCommitBlockPlacement struct {
	blockID      string
	storageClass string
	storageKey   string
}

const syncCommitBlockPlacementConcurrency = 20

var syncProbeBlockReuseForPlacementFn = func(h *SyncHandler, orgID, blockID string) (db.BlockReuseProbe, error) {
	return h.db.ProbeBlockReuse(orgID, blockID)
}

var syncValidateBorrowedFSPublicationAuthorityFn = func(database *db.DB, orgID, blockID string, expected db.BlockPhysicalLocation) (db.BlockRepairAuthorityOutcome, error) {
	return database.ValidateBorrowedFSPublicationAuthority(orgID, blockID, expected)
}

// resolveSyncCommitAddedFilesCanonical resolves every added file's block IDs
// to canonical form with one positional batch call over the flat, per-file-
// ordered list, then splits the result back into the original per-file
// boundaries in memory. stageSyncCommitBlockDelta reuses this same mapping for
// pub: staging, readiness, repair rows, and finalization. This is
// required by the durable repair row below: published_block_reference_repairs
// must carry each file's own canonical (internal) block IDs, never the raw
// per-file list from fs_objects and never a flattened cross-file aggregate,
// or the repair worker would promote fs: references keyed by the wrong IDs.
func (h *SyncHandler) resolveSyncCommitAddedFilesCanonical(orgID, repoID string, addedFiles []syncCommitFileReference) (map[string][]string, error) {
	result := make(map[string][]string, len(addedFiles))
	if len(addedFiles) == 0 {
		return result, nil
	}

	union := make([]string, 0)
	seen := make(map[string]struct{})
	for _, file := range addedFiles {
		for _, blockID := range file.blockIDs {
			blockID = strings.TrimSpace(blockID)
			if blockID == "" {
				continue
			}
			if _, ok := seen[blockID]; ok {
				continue
			}
			seen[blockID] = struct{}{}
			union = append(union, blockID)
		}
	}
	if len(union) == 0 {
		for _, file := range addedFiles {
			result[file.fsID] = nil
		}
		return result, nil
	}

	canonical, err := h.resolveSyncRawToCanonicalMap(orgID, repoID, union)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical block ids for repo %s: %w", repoID, err)
	}

	for _, file := range addedFiles {
		fileCanonical := make([]string, 0, len(file.blockIDs))
		fileSeen := make(map[string]struct{}, len(file.blockIDs))
		for _, raw := range file.blockIDs {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			mapped, ok := canonical[raw]
			if !ok {
				return nil, fmt.Errorf("resolve canonical block id for repo %s fs_object %s: missing mapping for %s", repoID, file.fsID, raw)
			}
			if _, dup := fileSeen[mapped]; dup {
				continue
			}
			fileSeen[mapped] = struct{}{}
			fileCanonical = append(fileCanonical, mapped)
		}
		result[file.fsID] = fileCanonical
	}
	return result, nil
}

// resolveSyncRawToCanonicalMap resolves every distinct raw block ID in union
// to its canonical form as a positional raw -> canonical map. The positional
// resolver preserves one output per input, including aliases that map to the
// same canonical block, so the association stays exact without an O(N) fallback.
func (h *SyncHandler) resolveSyncRawToCanonicalMap(orgID, repoID string, union []string) (map[string]string, error) {
	resolved, err := resolveSyncBlockIDsPositionalFn(h, orgID, repoID, union)
	if err != nil {
		return nil, err
	}
	canonical := make(map[string]string, len(union))
	if len(resolved) != len(union) {
		return nil, fmt.Errorf("resolve canonical block id batch returned %d results for %d raw IDs", len(resolved), len(union))
	}
	for i, raw := range union {
		canonical[raw] = resolved[i]
	}
	return canonical, nil
}

// syncCommitBlockIDUnion flattens canonicalByFile into its distinct,
// sorted canonical block IDs. Shared by syncCommitProvenancedBlockIDs and
// syncCommitProvenancedBlockIDsLocalOnly so the two provenance-check
// variants below stay simple, direct, statically-analyzable calls to their
// own named package-level var -- see
// syncBlockHasOwnLivenessProvenanceLocalOnlyFn's doc comment for why a
// shared implementation parameterized by which check function to run was
// deliberately rejected in favor of this small duplication: it broke
// TestR3SyncPutBlockReadinessDeclaredExceptionIsFrozen's static call-graph
// walk, which cannot resolve a function value passed as a parameter back to
// its concrete callee the way it resolves a direct call to a named
// package-level var.
func syncCommitBlockIDUnion(canonicalByFile map[string][]string) []string {
	union := make([]string, 0)
	seen := make(map[string]struct{})
	for _, blockIDs := range canonicalByFile {
		for _, blockID := range blockIDs {
			if _, ok := seen[blockID]; ok {
				continue
			}
			seen[blockID] = struct{}{}
			union = append(union, blockID)
		}
	}
	sort.Strings(union)
	return union
}

// syncCommitProvenancedBlockIDs returns the distinct canonical block IDs in
// canonicalByFile that already have a real up:sync:<repo>:<block> reference
// per syncBlockHasOwnLivenessProvenanceFn — the PRE-HEAD renewal scope gate, which
// can escalate to the EACH_QUORUM cross-DC fallback. Used only by
// ensureSyncCommitBlockPublicationReadiness. The POST-HEAD best-effort
// renewal path uses syncCommitProvenancedBlockIDsLocalOnly instead,
// deliberately a separate function rather than a shared one parameterized
// by which check to run -- see syncCommitBlockIDUnion's doc comment.
//
// Bounded fail-fast: a local miss that escalates to the EACH_QUORUM
// cross-DC fallback can fail for every block in a large commit when a
// remote datacenter is unavailable or slow. errgroup.WithContext cancels
// ctx the first time any goroutine returns an error; each goroutine checks
// ctx.Done() before issuing its own (possibly slow) block check, so once
// the first fatal error lands, cancellation prevents every not-yet-started
// block's goroutine from issuing any DB work at all (the
// errgroup.SetLimit(20) admission loop keeps creating them, they just
// return immediately from the ctx.Done() check). Precisely bounded: at
// most syncCommitBlockPlacementConcurrency (20) block-level provenance
// checks are already admitted/in flight when cancellation lands, not "20
// DB reads" -- a check already past its own ctx.Done() gate is not
// cancelled and runs to completion, and each such check may itself issue
// both a LOCAL_QUORUM read and, on a clean local miss, an EACH_QUORUM
// fallback read.
func (h *SyncHandler) syncCommitProvenancedBlockIDs(orgID, repoID string, canonicalByFile map[string][]string) ([]string, error) {
	union := syncCommitBlockIDUnion(canonicalByFile)
	hasProvenance := make([]bool, len(union))
	g, ctx := errgroup.WithContext(context.Background())
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for i, blockID := range union {
		i, blockID := i, blockID
		g.Go(func() error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			has, err := syncBlockHasOwnLivenessProvenanceFn(h, orgID, repoID, blockID)
			if err != nil {
				return fmt.Errorf("check own-liveness provenance for block %s: %w", blockID, err)
			}
			hasProvenance[i] = has
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	provenanced := make([]string, 0, len(union))
	for i, blockID := range union {
		if hasProvenance[i] {
			provenanced = append(provenanced, blockID)
		}
	}
	return provenanced, nil
}

// syncCommitProvenancedBlockIDsLocalOnly is syncCommitProvenancedBlockIDs'
// POST-HEAD analog: same union/bounded-concurrency shape, but calls
// syncBlockHasOwnLivenessProvenanceLocalOnlyFn (LOCAL_QUORUM only, never
// EACH_QUORUM) instead. Used only by renewSyncCommitBlockOwnLivenessBestEffort
// -- see that function's and syncBlockHasOwnLivenessProvenanceLocalOnlyFn's
// doc comments for why this path must not share the pre-HEAD gate's
// cross-DC fallback.
func (h *SyncHandler) syncCommitProvenancedBlockIDsLocalOnly(orgID, repoID string, canonicalByFile map[string][]string) ([]string, error) {
	union := syncCommitBlockIDUnion(canonicalByFile)
	hasProvenance := make([]bool, len(union))
	g, ctx := errgroup.WithContext(context.Background())
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for i, blockID := range union {
		i, blockID := i, blockID
		g.Go(func() error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			has, err := syncBlockHasOwnLivenessProvenanceLocalOnlyFn(h, orgID, repoID, blockID)
			if err != nil {
				return fmt.Errorf("check own-liveness provenance for block %s: %w", blockID, err)
			}
			hasProvenance[i] = has
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	provenanced := make([]string, 0, len(union))
	for i, blockID := range union {
		if hasProvenance[i] {
			provenanced = append(provenanced, blockID)
		}
	}
	return provenanced, nil
}

// resolveSyncCommitBlockPlacements resolves the current physical placement
// (storage_class/storage_key) of every block in blockIDs, bounded-concurrency,
// via ProbeBlockReuse -- which inherits the session's configured consistency
// rather than pinning one itself; production runs that session at
// LOCAL_QUORUM. Fail-closed: any block not currently confirmed reusable
// aborts the whole call, matching section 7's "fail-closed if own liveness
// cannot be re-demonstrated" rather than guessing a placement from the hash.
func (h *SyncHandler) resolveSyncCommitBlockPlacements(orgID string, blockIDs []string) ([]syncCommitBlockPlacement, error) {
	if len(blockIDs) == 0 {
		return nil, nil
	}
	placements := make([]syncCommitBlockPlacement, len(blockIDs))
	g := new(errgroup.Group)
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for i, blockID := range blockIDs {
		i, blockID := i, blockID
		g.Go(func() error {
			probe, err := syncProbeBlockReuseForPlacementFn(h, orgID, blockID)
			if err != nil {
				return fmt.Errorf("probe placement for block %s: %w", blockID, err)
			}
			if probe.Decision != db.BlockReuseReusable {
				return fmt.Errorf("block %s is not currently reusable (decision=%v): %w", blockID, probe.Decision, v2.ErrBlockDeleteInProgress)
			}
			placements[i] = syncCommitBlockPlacement{blockID: blockID, storageClass: probe.StorageClass, storageKey: probe.StorageKey}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return placements, nil
}

var syncAddProvisionalBlockReferenceFn = func(database *db.DB, orgID, blockID, referrer, libraryID, storageClass string, expiresAt time.Time) error {
	return database.AddProvisionalBlockReferenceWithExpiry(orgID, blockID, referrer, libraryID, storageClass, expiresAt)
}

// ensureSyncCommitBlockOwnLiveness renews the up: reference for each
// placement. It never fabricates provenance from an absent observation -- the
// caller only reaches here for blocks the scope gate already confirmed have a
// live reference -- but the write itself is an idempotent upsert with no CAS,
// so it can recreate the same row if it expired after being observed
// positively. Concurrent renewals may resolve by Cassandra last-write-wins
// and leave a stale expiry projection; Phase 0 treats such projection states
// conservatively/fail-closed.
func (h *SyncHandler) ensureSyncCommitBlockOwnLiveness(orgID, repoID string, placements []syncCommitBlockPlacement) error {
	if len(placements) == 0 {
		return nil
	}
	expiresAt := time.Now().UTC().Add(time.Duration(db.ProvisionalBlockReferenceTTLSeconds) * time.Second)
	g := new(errgroup.Group)
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for _, placement := range placements {
		placement := placement
		g.Go(func() error {
			referrer := syncBlockUploadReferrer(repoID, placement.blockID)
			if err := syncAddProvisionalBlockReferenceFn(h.db, orgID, placement.blockID, referrer, repoID, placement.storageClass, expiresAt); err != nil {
				return fmt.Errorf("renew own liveness for block %s: %w", placement.blockID, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// validateSyncCommitBlockPublicationFences re-validates, during the final
// pre-HEAD readiness phase, that each placement is still the exact physical
// incarnation about to be published. Advisory LOCAL_QUORUM only (db.BlockAuthorityAdvisory) —
// never SERIAL/EACH_QUORUM. Fail-closed on anything but Authorized: a commit
// already reachable through HEAD must never be re-validated this way (see
// renewSyncCommitBlockOwnLivenessBestEffort), only a not-yet-applied attempt.
func (h *SyncHandler) validateSyncCommitBlockPublicationFences(orgID string, placements []syncCommitBlockPlacement) error {
	g := new(errgroup.Group)
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for _, placement := range placements {
		placement := placement
		g.Go(func() error {
			outcome, err := syncValidateBorrowedFSPublicationAuthorityFn(h.db, orgID, placement.blockID, db.BlockPhysicalLocation{
				StorageClass: placement.storageClass,
				StorageKey:   placement.storageKey,
			})
			if outcome != db.BlockRepairAuthorityAuthorized {
				return fmt.Errorf("block %s publication fence rejected placement (outcome=%v): %w", placement.blockID, outcome, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// ensureSyncCommitBlockPublicationReadiness prepares the pre-HEAD gate:
// renew only provenanced upload pins and validate every added block's exact
// placement. Callers must acquire durable repair and revalidate the captured
// placements before HEAD. Called before the HEAD CAS in both
// handleSyncHeadPromotion and tryAutoMergeSyncHeadPromotion so both paths
// carry exactly the same guarantee. Any failure here means the mutation has
// not been attempted yet, so callers can always safely release their own
// pub:<attempt> stage on error.
func (h *SyncHandler) ensureSyncCommitBlockPublicationReadiness(orgID, repoID string, canonicalByFile map[string][]string) error {
	_, err := h.prepareSyncCommitBlockPublicationReadiness(orgID, repoID, canonicalByFile)
	return err
}

// prepareSyncCommitBlockPublicationReadiness retains every added block's exact
// placement for a second authority check AFTER durable repair acquisition.
// Provenance scopes only upload-pin renewal, never publication authority.
// Carry these placements across acquisition: neither expiry nor a replacement
// placement may turn the observed dependency into an unchecked one.
func (h *SyncHandler) prepareSyncCommitBlockPublicationReadiness(orgID, repoID string, canonicalByFile map[string][]string) ([]syncCommitBlockPlacement, error) {
	provenanced, err := h.syncCommitProvenancedBlockIDs(orgID, repoID, canonicalByFile)
	if err != nil {
		return nil, err
	}
	placements, err := h.resolveSyncCommitBlockPlacements(orgID, syncCommitBlockIDUnion(canonicalByFile))
	if err != nil {
		return nil, err
	}
	provenance := make(map[string]bool, len(provenanced))
	for _, blockID := range provenanced {
		provenance[blockID] = true
	}
	ownPlacements := make([]syncCommitBlockPlacement, 0, len(provenanced))
	for _, placement := range placements {
		if provenance[placement.blockID] {
			ownPlacements = append(ownPlacements, placement)
		}
	}
	if err := h.ensureSyncCommitBlockOwnLiveness(orgID, repoID, ownPlacements); err != nil {
		return nil, fmt.Errorf("renew own liveness: %w", err)
	}
	if err := h.validateSyncCommitBlockPublicationFences(orgID, placements); err != nil {
		return nil, err
	}
	return placements, nil
}

// renewSyncCommitBlockOwnLivenessBestEffort is the post-HEAD analog used only
// by repairPublishedSyncCommitBlockDelta, where targetCommitID is already
// reachable through HEAD. It only renews; it never runs the fail-closed
// placement fence, because an already-reachable commit cannot be rejected
// retroactively. Best-effort: a failure here does not block the repair.
// Deliberately calls syncCommitProvenancedBlockIDsLocalOnly, not
// syncCommitProvenancedBlockIDs: this path has no need for the pre-HEAD
// gate's EACH_QUORUM cross-DC fallback (see
// syncBlockHasOwnLivenessProvenanceLocalOnlyFn's doc comment), so it must
// not inherit that fallback's availability dependency just because both
// paths otherwise do the same union/bounded-concurrency work.
// TestRenewSyncCommitBlockOwnLivenessBestEffortNeverEscalatesToEachQuorum
// freezes this.
func (h *SyncHandler) renewSyncCommitBlockOwnLivenessBestEffort(orgID, repoID string, canonicalByFile map[string][]string) error {
	provenanced, err := h.syncCommitProvenancedBlockIDsLocalOnly(orgID, repoID, canonicalByFile)
	if err != nil {
		return err
	}
	if len(provenanced) == 0 {
		return nil
	}
	placements, err := h.resolveSyncCommitBlockPlacements(orgID, provenanced)
	if err != nil {
		return err
	}
	return h.ensureSyncCommitBlockOwnLiveness(orgID, repoID, placements)
}

// queueSyncCommitBlockReferenceRepairsFn durably stages a repair row per
// added file (published_block_reference_repairs), one row per fs_id, using
// each file's own canonical block IDs — reusing the exact schema and
// exported helpers PR #205 introduced for CreateFileFromBlocks
// (internal/api/v2/publish_repair.go) and internal/api/seafhttp.go already
// call. This covers every added file regardless of own-liveness provenance:
// it is pure crash-recovery bookkeeping mirroring what is already staged in
// pub:, and never itself rejects a commit.
var publishRepairQueueFn = v2.QueuePublishedFSObjectBlockReferenceRepair
var publishRepairClearFn = v2.ClearPublishedFSObjectBlockReferenceRepair
var publishRepairScheduleFn = v2.SchedulePublishedFSObjectBlockReferenceRepair

// syncRepairRowFSIDs returns the sorted, non-empty fs_ids of canonicalByFile.
// Sorting keeps queue/clear order deterministic for tests and logs even
// though the calls themselves now run concurrently.
func syncRepairRowFSIDs(canonicalByFile map[string][]string) []string {
	fsIDs := make([]string, 0, len(canonicalByFile))
	for fsID, blockIDs := range canonicalByFile {
		if len(blockIDs) == 0 {
			continue
		}
		fsIDs = append(fsIDs, fsID)
	}
	sort.Strings(fsIDs)
	return fsIDs
}

var queueSyncCommitBlockReferenceRepairsFn = func(database *db.DB, orgID, repoID, commitID string, canonicalByFile map[string][]string) error {
	fsIDs := syncRepairRowFSIDs(canonicalByFile)
	g := new(errgroup.Group)
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for _, fsID := range fsIDs {
		fsID, blockIDs := fsID, canonicalByFile[fsID]
		g.Go(func() error {
			if err := publishRepairQueueFn(database, orgID, repoID, commitID, fsID, blockIDs); err != nil {
				// INSERT may have applied before Cassandra reported the error. The
				// repair row is shared by every direct-HEAD writer for commitID, so a
				// request-local rollback could delete another writer's authority.
				// Leave all rows durable; the caller only cleans its own pub: attempt.
				return fmt.Errorf("queue durable publish repair for fs_object %s: %w", fsID, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// clearSyncCommitBlockReferenceRepairsFn requires an ownership proof:
// successful settlement of a published commit, or cleanup of an auto-merge
// attempt whose commit ID is structurally unique. Direct-HEAD repair rows are
// shared by all writers for the target commit and must never be cleared from
// request-local queue, readiness, or CAS-conflict outcomes.
//
// Do not walk canonical block IDs here to DELETE repair-owned pub: identities.
// That identity is per repair row, created only if the worker actually renewed
// an unresolved repair, and expires by TTL
// (ISSUE-PUBLISH-REPAIR-OWNED-PUB-CLEANUP-RACE-01). Ordinary Sync success
// must not pay a sequential per-block Cassandra DELETE for refs that almost
// never exist.
var clearSyncCommitBlockReferenceRepairsFn = func(database *db.DB, orgID, repoID, commitID string, canonicalByFile map[string][]string) error {
	fsIDs := syncRepairRowFSIDs(canonicalByFile)
	var mu sync.Mutex
	var clearErr error
	g := new(errgroup.Group)
	g.SetLimit(syncCommitBlockPlacementConcurrency)
	for _, fsID := range fsIDs {
		fsID := fsID
		g.Go(func() error {
			if err := publishRepairClearFn(database, orgID, repoID, commitID, fsID); err != nil {
				mu.Lock()
				clearErr = errors.Join(clearErr, fmt.Errorf("clear queued publish repair for fs_object %s: %w", fsID, err))
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	return clearErr
}

// scheduleSyncCommitBlockReferenceRepairs stays sequential: publishRepairScheduleFn
// only registers an in-memory retry-hint callback (no Cassandra I/O of its own),
// unlike queue/clear above which each perform one durable write per fs_id.
func scheduleSyncCommitBlockReferenceRepairs(database *db.DB, orgID, repoID, commitID string, canonicalByFile map[string][]string, label string) {
	// One reconciliation-failure / repair-handoff event for this invocation,
	// however many fs_objects it schedules below; an idempotent retry of the
	// same commit that fails again is another event.
	metrics.PublishRepairPostHeadReconciliationFailuresTotal.WithLabelValues(label).Inc()
	for _, fsID := range syncRepairRowFSIDs(canonicalByFile) {
		publishRepairScheduleFn(database, orgID, repoID, commitID, fsID, label, canonicalByFile[fsID])
	}
}

// finalizeSyncCommitBlockDeltaAndSettleRepairIntent wraps the frozen
// finalizeSyncCommitBlockDelta root (kept pure so the R3 hot-path guards do
// not need to reclassify it) with the same clear-on-success/schedule-on-
// failure bookkeeping v2/SeafHTTP already do at their own call sites
// (cleanupSeafHTTPFailedPublishAttempt, finalizeSeafHTTPPublishedBlockReferences
// in internal/api/seafhttp.go).
func (h *SyncHandler) finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, targetCommitID string, delta syncCommitBlockDelta, canonicalByFile map[string][]string, label string) error {
	if err := h.finalizeSyncCommitBlockDelta(orgID, repoID, targetCommitID, delta); err != nil {
		scheduleSyncCommitBlockReferenceRepairs(h.db, orgID, repoID, targetCommitID, canonicalByFile, label)
		return err
	}
	if err := clearSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, targetCommitID, canonicalByFile); err != nil {
		log.Printf("[%s] WARNING: published repo=%s commit=%s but failed to clear queued publish repair: %v", label, repoID, targetCommitID, err)
	}
	return nil
}

// repairPublishedSyncCommitBlockDelta re-runs the block-reference reconciliation
// for an already-published head on the idempotent retry path, healing a prior
// publish whose finalize did not complete. It is a no-op when this process already
// finalized the exact (repo, head): the full-tree reachability walk is the costly
// part, so skipping it spares every idempotent retry once finalize has succeeded
// here. A miss (cold process, another instance, evicted entry) safely falls back
// to the full reconciliation, which is idempotent.
//
// It STAGES pub: references before it finalizes, exactly like a first publish,
// using a fresh attempt ID so a partial rollback can only remove this repair's
// own rows. This used to build the delta and go straight to finalize, which made
// it the one production path that wrote permanent fs: references without ever
// holding this attempt's pub: rows — and PromotePublishAttemptReferences does not
// require them to exist, so it failed silently rather than erroring. Every
// publication safety check the X1 work adds (R3's post-write validation of the
// canonical incarnation) hangs off this handshake, so a path that skips it is a
// path those checks cannot see.
// Filed as R25 in docs/GC-X1-CLOSURE-OPTIONS.md.
//
// This closes R25 only. It does not add a publication fence check to this
// already-published retry path: that publication cannot be rejected
// retroactively, so this path retains its existing best-effort liveness and
// reconciliation behavior. The direct and auto-merge pre-HEAD paths now run
// exact-placement validation during their final readiness phase; R3 and X1
// remain open for the broader post-stage/reconciliation contract.
//
// The extra cost is one staged pub: reference per added block, on a retry that
// already committed to the full-tree reconciliation. Today that is one statement
// each: addPublishAttemptReferencesRows writes them in a loop rather than a
// batch (internal/db/block_references.go:460-473). Stated as an implementation
// cost on purpose — if that loop ever becomes a batch, this comment is what
// stops the figure being quoted as a protocol-level per-block round trip. The
// memo above still absorbs the common warm case before either step runs.
func (h *SyncHandler) repairPublishedSyncCommitBlockDelta(orgID, repoID, targetCommitID string) error {
	if h == nil {
		return nil
	}
	if h.finalizedBlockDeltas.contains(repoID, targetCommitID) {
		return nil
	}
	if h.repairPublishedSyncCommitBlockDeltaFn != nil {
		return h.repairPublishedSyncCommitBlockDeltaFn(orgID, repoID, targetCommitID)
	}
	if h.db == nil {
		return nil
	}
	delta, err := h.stageSyncCommitBlockDelta(orgID, repoID, targetCommitID)
	if err != nil {
		return err
	}
	canonicalByFile := delta.canonicalAddedBlockIDsByFile
	if err := queueSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, targetCommitID, canonicalByFile); err != nil {
		return err
	}
	if livenessErr := h.renewSyncCommitBlockOwnLivenessBestEffort(orgID, repoID, canonicalByFile); livenessErr != nil {
		log.Printf("repairPublishedSyncCommitBlockDelta: best-effort own-liveness renewal failed for repo %s commit %s: %v", repoID, targetCommitID, livenessErr)
	}
	return h.finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, targetCommitID, delta, canonicalByFile, "repairPublishedSyncCommitBlockDelta")
}

type syncAutoMergeRepairQueueError struct {
	err error
}

func (e *syncAutoMergeRepairQueueError) Error() string {
	return e.err.Error()
}

func (e *syncAutoMergeRepairQueueError) Unwrap() error {
	return e.err
}

// ensureAndQueueAutoMergeSyncPublication makes the readiness -> queue order
// explicit and testable. The caller owns staged-pub cleanup and distinguishes a
// queue error from a readiness error so partial durable inserts are handled
// conservatively.
func (h *SyncHandler) ensureAndQueueAutoMergeSyncPublication(orgID, repoID, commitID string, canonicalByFile map[string][]string) error {
	placements, err := h.prepareSyncCommitBlockPublicationReadiness(orgID, repoID, canonicalByFile)
	if err != nil {
		return err
	}
	v2.W2PublicationBeforeRepairBarrier(repoID)
	if err := queueSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, commitID, canonicalByFile); err != nil {
		return &syncAutoMergeRepairQueueError{err: err}
	}
	if err := h.validateSyncCommitBlockPublicationFences(orgID, placements); err != nil {
		return &syncAutoMergeRepairQueueError{err: err}
	}
	return nil
}

func (h *SyncHandler) tryAutoMergeSyncHeadPromotion(c *gin.Context, orgID, userID, repoID, currentHead, targetHead, baseHead, operation string) (bool, error) {
	baseRootFSID, err := h.readCommitRootFSID(repoID, baseHead)
	if err != nil {
		return false, fmt.Errorf("read base root fs_id: %w", err)
	}
	currentRootFSID, err := h.readCommitRootFSID(repoID, currentHead)
	if err != nil {
		return false, fmt.Errorf("read current root fs_id: %w", err)
	}
	targetRootFSID, err := h.readCommitRootFSID(repoID, targetHead)
	if err != nil {
		return false, fmt.Errorf("read target root fs_id: %w", err)
	}

	mergedRootFSID, err := h.mergeSyncDirectoryTrees(repoID, baseRootFSID, currentRootFSID, targetRootFSID)
	if err != nil {
		return false, err
	}

	if mergedRootFSID == currentRootFSID {
		log.Printf("%s: auto-merge found repo %s already converged (current=%s target=%s mergedRoot=%s)",
			operation, repoID, shortSyncCommitID(currentHead), shortSyncCommitID(targetHead), shortSyncCommitID(mergedRootFSID))
		c.Status(http.StatusOK)
		return true, nil
	}

	mergedSize := int64(-1)
	if traffic.GetChecker() != nil {
		mergedSize = h.syncCommitPublishedSize(repoID, mergedRootFSID)
	}
	if !h.checkSyncCommitStorageQuotaWithNewSize(c, orgID, userID, repoID, currentHead, mergedSize) {
		return true, nil
	}

	description := fmt.Sprintf("Auto merged concurrent sync update (%s + %s)", shortSyncCommitID(currentHead), shortSyncCommitID(targetHead))
	mergedCommitID, err := h.createSyncAutoMergeCommit(repoID, userID, currentHead, mergedRootFSID, description)
	if err != nil {
		return false, err
	}

	delta, err := h.stageSyncCommitBlockDelta(orgID, repoID, mergedCommitID)
	if err != nil {
		return false, err
	}
	canonicalByFile := delta.canonicalAddedBlockIDsByFile
	cleanupStaged := true
	repairQueued := false
	defer func() {
		if !cleanupStaged {
			return
		}
		if cleanupErr := db.RemovePublishAttemptReferences(h.db, orgID, delta.publishAttemptID, delta.resolvedAddedBlockIDs); cleanupErr != nil {
			log.Printf("%s: failed to cleanup staged refs for auto-merged commit %s in repo %s: %v", operation, mergedCommitID, repoID, cleanupErr)
		}
		if !repairQueued {
			return
		}
		// mergedCommitID is minted fresh per attempt (createSyncAutoMergeCommit
		// mixes a fresh newSyncPublishAttemptIDFn UUID into the commit hash
		// material), so unlike handleSyncHeadPromotion's shared targetHead
		// identity, no concurrent attempt can ever share this exact commit_id.
		// Clearing the repair row here can never remove a row another writer's
		// crash recovery still needs.
		if clearErr := clearSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, mergedCommitID, canonicalByFile); clearErr != nil {
			log.Printf("%s: failed to clear repair intent for auto-merged commit %s in repo %s: %v", operation, mergedCommitID, repoID, clearErr)
		}
	}()

	if err := h.ensureAndQueueAutoMergeSyncPublication(orgID, repoID, mergedCommitID, canonicalByFile); err != nil {
		var queueErr *syncAutoMergeRepairQueueError
		if !errors.As(err, &queueErr) {
			log.Printf("%s: publication readiness check failed for auto-merged commit %s in repo %s: %v", operation, mergedCommitID, repoID, err)
			return false, err
		}
		// Queueing can partially apply before returning an error. Auto-merge IDs
		// are unique, so clear any rows from this attempt and release its staged
		// refs; do not leave cleanup to the defer because these errors are part of
		// the request result.
		cleanupErr := db.RemovePublishAttemptReferences(h.db, orgID, delta.publishAttemptID, delta.resolvedAddedBlockIDs)
		clearErr := clearSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, mergedCommitID, canonicalByFile)
		cleanupStaged = false
		return false, errors.Join(queueErr.err, cleanupErr, clearErr)
	}
	repairQueued = true

	v2.W2PublicationAfterAuthorityBarrier(repoID)
	if err := h.updateLibraryHeadWithStats(orgID, repoID, mergedCommitID, userID, currentHead, true); err != nil {
		if errors.Is(err, errSyncHeadRepairPending) || errors.Is(err, errSyncHeadPostCAS) {
			cleanupStaged = false
			if barrierErr := syncAfterHeadCASBeforeBlockFinalizeFn(c, repoID, mergedCommitID); barrierErr != nil {
				c.Header("Retry-After", "1")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish finalization pending; retry"})
				return true, nil
			}
			if finalizeErr := h.finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, mergedCommitID, delta, canonicalByFile, operation); finalizeErr != nil {
				return false, fmt.Errorf("finalize auto-merged sync commit %s after publish: %w", mergedCommitID, finalizeErr)
			}
			go h.updateFullPaths(repoID, mergedRootFSID)
			c.Header("Retry-After", "1")
			if errors.Is(err, errSyncHeadRepairPending) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish pending storage reconciliation; retry"})
			} else {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish derived state repair pending; retry"})
			}
			return true, nil
		}
		if errors.Is(err, errSyncHeadCASUncertain) {
			cleanupStaged = false
			log.Printf("%s: auto-merge CAS outcome is uncertain for repo %s targeting %s; retaining publication refs for retry: %v", operation, repoID, mergedCommitID, err)
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish outcome uncertain; retry"})
			return true, nil
		}
		return false, err
	}
	cleanupStaged = false
	if barrierErr := syncAfterHeadCASBeforeBlockFinalizeFn(c, repoID, mergedCommitID); barrierErr != nil {
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish finalization pending; retry"})
		return true, nil
	}
	if err := h.finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, mergedCommitID, delta, canonicalByFile, operation); err != nil {
		go h.updateFullPaths(repoID, mergedRootFSID)
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish block-reference reconciliation pending; retry"})
		return true, nil
	}

	go h.updateFullPaths(repoID, mergedRootFSID)
	log.Printf("%s: auto-merged repo %s current=%s target=%s into merged=%s",
		operation, repoID, shortSyncCommitID(currentHead), shortSyncCommitID(targetHead), shortSyncCommitID(mergedCommitID))
	c.Status(http.StatusOK)
	return true, nil
}

func (h *SyncHandler) handleSyncHeadPromotion(c *gin.Context, orgID, userID, repoID, targetHead, operation string) {
	maxAttempts := v2.RetryAttempts()

	commitParent, rootFSID, err := h.readSyncTargetCommit(repoID, targetHead)
	if err != nil {
		log.Printf("%s: commit %s not found for repo %s: %v", operation, targetHead, repoID, err)
		c.JSON(http.StatusNotFound, gin.H{"error": "commit not found"})
		return
	}

	cachedNewSize := int64(-1)
	if traffic.GetChecker() != nil {
		cachedNewSize = h.syncCommitPublishedSize(repoID, rootFSID)
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		currentHead, err := h.readLibraryHead(orgID, repoID)
		if err != nil {
			log.Printf("%s: failed to read current head for repo %s: %v", operation, repoID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read current head"})
			return
		}

		if currentHead == targetHead {
			h.handleSyncHeadIdempotentSuccess(c, orgID, repoID, targetHead, operation)
			return
		}

		if commitParent != currentHead {
			log.Printf("%s: parent mismatch for repo %s on attempt %d/%d - commit %s expects parent %s but current HEAD is %s",
				operation, repoID, attempt+1, maxAttempts, targetHead, commitParent, currentHead)

			canAutoMerge := false
			if commitParent != "" {
				canAutoMerge, err = h.syncCommitHasAncestor(repoID, currentHead, commitParent)
				if err != nil {
					log.Printf("%s: failed to evaluate ancestry for repo %s current=%s parent=%s: %v",
						operation, repoID, currentHead, commitParent, err)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to inspect sync commit ancestry"})
					return
				}
			}

			if canAutoMerge {
				resolved, mergeErr := h.tryAutoMergeSyncHeadPromotion(c, orgID, userID, repoID, currentHead, targetHead, commitParent, operation)
				switch {
				case mergeErr == nil && resolved:
					return
				case errors.Is(mergeErr, ErrHeadConflict):
					log.Printf("%s: auto-merge CAS conflict for repo %s on attempt %d/%d", operation, repoID, attempt+1, maxAttempts)
				case errors.Is(mergeErr, errSyncHeadAutoMergeConflict):
					log.Printf("%s: auto-merge could not safely resolve repo %s on attempt %d/%d; retrying direct promotion fallback",
						operation, repoID, attempt+1, maxAttempts)
				case mergeErr != nil:
					log.Printf("%s: auto-merge failed for repo %s: %v", operation, repoID, mergeErr)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to auto-merge sync head"})
					return
				}
			} else {
				log.Printf("%s: current HEAD %s is not a descendant of target parent %s for repo %s on attempt %d/%d; waiting for direct promotion fallback",
					operation, currentHead, commitParent, repoID, attempt+1, maxAttempts)
			}

			if attempt == maxAttempts-1 {
				log.Printf("%s: parent mismatch retry budget exhausted for repo %s targeting %s after %d attempts; returning 503 so clients preserve local state and retry",
					operation, repoID, targetHead, maxAttempts)
				c.Header("Retry-After", "1")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish conflicted; retry"})
				return
			}
			time.Sleep(v2.RetryBackoff(attempt + 1))
			continue
		}

		log.Printf("%s: updating repo %s head to %s (parent=%s, currentHead=%s, attempt=%d/%d)",
			operation, repoID, targetHead, commitParent, currentHead, attempt+1, maxAttempts)

		if !h.checkSyncCommitStorageQuotaWithNewSize(c, orgID, userID, repoID, currentHead, cachedNewSize) {
			return
		}

		delta, err := h.stageSyncCommitBlockDelta(orgID, repoID, targetHead)
		if err != nil {
			log.Printf("%s: failed to stage block refs for repo %s head %s: %v", operation, repoID, targetHead, err)
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish block references pending; retry"})
			return
		}
		cleanupStaged := true

		cleanupAttempt := func() {
			if !cleanupStaged {
				return
			}
			if cleanupErr := db.RemovePublishAttemptReferences(h.db, orgID, delta.publishAttemptID, delta.resolvedAddedBlockIDs); cleanupErr != nil {
				log.Printf("%s: failed to cleanup staged refs for repo %s head %s: %v", operation, repoID, targetHead, cleanupErr)
			}
		}

		canonicalByFile := delta.canonicalAddedBlockIDsByFile

		placements, readinessErr := h.prepareSyncCommitBlockPublicationReadiness(orgID, repoID, canonicalByFile)
		if err := readinessErr; err != nil {
			cleanupAttempt()
			log.Printf("%s: publication readiness check failed for repo %s head %s: %v", operation, repoID, targetHead, err)
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish blocked by storage reconciliation; retry"})
			return
		}

		// Direct-HEAD repair rows are shared across all writers. Queue the durable
		// row only after readiness has renewed own liveness and passed exact-P;
		// from here through HEAD, ambiguous-CAS and divergent-CAS outcomes owned by
		// one request retain it, and only successful settlement may clear it. A
		// same-target success may belong to another writer, while auto-merge
		// cleanup is safe because its commit ID is structurally unique.
		v2.W2PublicationBeforeRepairBarrier(repoID)
		if err := queueSyncCommitBlockReferenceRepairsFn(h.db, orgID, repoID, targetHead, canonicalByFile); err != nil {
			cleanupAttempt()
			log.Printf("%s: failed to queue durable publish repair for repo %s head %s: %v", operation, repoID, targetHead, err)
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish repair intent pending; retry"})
			return
		}

		// Repair is the non-expiring GC gate. Validate every captured placement
		// after acquiring it, including blocks without PutBlock provenance.
		if err := h.validateSyncCommitBlockPublicationFences(orgID, placements); err != nil {
			cleanupAttempt()
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish authority changed after repair acquisition; retry"})
			return
		}

		v2.W2PublicationAfterAuthorityBarrier(repoID)
		if err := h.updateLibraryHeadWithStats(orgID, repoID, targetHead, userID, currentHead, false); err != nil {
			if !errors.Is(err, ErrHeadConflict) {
				if errors.Is(err, errSyncHeadRepairPending) || errors.Is(err, errSyncHeadPostCAS) {
					cleanupStaged = false
					if barrierErr := syncAfterHeadCASBeforeBlockFinalizeFn(c, repoID, targetHead); barrierErr != nil {
						c.Header("Retry-After", "1")
						c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish finalization pending; retry"})
						return
					}
					if finalizeErr := h.finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, targetHead, delta, canonicalByFile, operation); finalizeErr != nil {
						log.Printf("%s: published repo %s head to %s but block-reference reconciliation failed: %v", operation, repoID, targetHead, finalizeErr)
						if rootFSID != "" {
							go h.updateFullPaths(repoID, rootFSID)
						}
						c.Header("Retry-After", "1")
						c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish block-reference reconciliation pending; retry"})
						return
					}
					if errors.Is(err, errSyncHeadRepairPending) {
						log.Printf("%s: published repo %s head to %s but aggregate storage reconciliation is still pending: %v", operation, repoID, targetHead, err)
					} else {
						log.Printf("%s: published repo %s head to %s but derived-state reconciliation is still pending: %v", operation, repoID, targetHead, err)
					}
					if rootFSID != "" {
						go h.updateFullPaths(repoID, rootFSID)
					}
					c.Header("Retry-After", "1")
					if errors.Is(err, errSyncHeadRepairPending) {
						c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish pending storage reconciliation; retry"})
					} else {
						c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish derived state repair pending; retry"})
					}
					return
				}
				if errors.Is(err, errSyncHeadCASUncertain) {
					cleanupStaged = false
					log.Printf("%s: CAS outcome is uncertain for repo %s targeting %s; retaining publication refs for retry: %v", operation, repoID, targetHead, err)
					c.Header("Retry-After", "1")
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish outcome uncertain; retry"})
					return
				}
				// This is an unrecognized/unclassified failure from the CAS call
				// itself (not a known ambiguous-outcome sentinel), which by
				// construction means the mutation was never attempted — safe to
				// release this request's attempt-local pub references. The shared
				// durable repair row remains retained conservatively.
				cleanupAttempt()
				log.Printf("%s: failed to update head for repo %s: %v", operation, repoID, err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update head"})
				return
			}

			var conflictErr *syncHeadConflictError
			if errors.As(err, &conflictErr) && conflictErr.currentHead == targetHead {
				// This request lost to another publisher of the same target. Its
				// publication attempt ID is unique, so cleanup cannot touch the
				// winner. The repair row is shared by commit_id, and targetHead
				// DID become HEAD (just via the other writer) — must not clear it,
				// the winner's own crash recovery may still depend on it.
				cleanupAttempt()
				h.handleSyncHeadIdempotentSuccess(c, orgID, repoID, targetHead, operation)
				return
			}
			// currentHead now diverged to neither targetHead nor (by construction
			// of reaching this branch) commitParent, so this exact (targetHead,
			// commitParent) proposal can never become reachable via direct CAS
			// again - a request-local divergent loss only releases its staged pub references; the shared repair row remains durable.
			cleanupAttempt()
			log.Printf("%s: CAS conflict for repo %s on attempt %d/%d", operation, repoID, attempt+1, maxAttempts)
			if attempt == maxAttempts-1 {
				log.Printf("%s: CAS conflict budget exhausted for repo %s targeting %s after %d attempts; returning 503 so clients preserve local state and retry",
					operation, repoID, targetHead, maxAttempts)
				c.Header("Retry-After", "1")
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish conflicted; retry"})
				return
			}
			time.Sleep(v2.RetryBackoff(attempt + 1))
			continue
		}
		cleanupStaged = false
		if barrierErr := syncAfterHeadCASBeforeBlockFinalizeFn(c, repoID, targetHead); barrierErr != nil {
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish finalization pending; retry"})
			return
		}
		if err := h.finalizeSyncCommitBlockDeltaAndSettleRepairIntent(orgID, repoID, targetHead, delta, canonicalByFile, operation); err != nil {
			log.Printf("%s: published repo %s head to %s but block-reference reconciliation failed: %v", operation, repoID, targetHead, err)
			if rootFSID != "" {
				go h.updateFullPaths(repoID, rootFSID)
			}
			c.Header("Retry-After", "1")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish block-reference reconciliation pending; retry"})
			return
		}

		if rootFSID != "" {
			go h.updateFullPaths(repoID, rootFSID)
		}
		c.Status(http.StatusOK)
		return
	}
}

func (h *SyncHandler) syncCommitPublishedSize(repoID, rootFSID string) int64 {
	if rootFSID == "" || rootFSID == strings.Repeat("0", 40) {
		return 0
	}
	newSize, _ := h.calculateDirStats(repoID, rootFSID)
	return newSize
}

func (h *SyncHandler) checkSyncCommitStorageQuotaWithNewSize(c *gin.Context, orgID, userID, repoID, currentHead string, newSize int64) bool {
	checker := traffic.GetChecker()
	if checker == nil {
		return true
	}

	currentSize, _ := h.commitTreeStats(repoID, currentHead)

	additionalBytes := newSize - currentSize
	if additionalBytes <= 0 {
		return true
	}

	st, _ := checker.CheckStorageQuota(orgID, userID, additionalBytes)
	if !st.Allowed {
		c.JSON(http.StatusForbidden, gin.H{"error": "storage quota exceeded"})
		return false
	}
	return true
}

func (h *SyncHandler) commitTreeStats(repoID, commitID string) (int64, int64) {
	if commitID == "" {
		return 0, 0
	}

	var rootFSID string
	err := h.db.Session().Query(`
		SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?
	`, repoID, commitID).Scan(&rootFSID)
	if err != nil || rootFSID == "" || rootFSID == strings.Repeat("0", 40) {
		return 0, 0
	}
	return h.calculateDirStats(repoID, rootFSID)
}

func (h *SyncHandler) commitTreeStatsStrict(repoID, commitID string) (int64, int64, error) {
	rootFSID, err := h.readCommitRootFSID(repoID, commitID)
	if err != nil {
		return 0, 0, fmt.Errorf("get root_fs_id for %s: %w", repoID, err)
	}
	if rootFSID == "" || rootFSID == strings.Repeat("0", 40) {
		return 0, 0, nil
	}
	totalSize, fileCount := h.calculateDirStats(repoID, rootFSID)
	return totalSize, fileCount, nil
}

type syncLibraryDerivedState struct {
	HeadCommitID  string
	ProjectionRow db.AdminLibraryProjectionRow
}

type syncAdminProjectionCanary struct {
	Present   bool
	OwnerID   string
	UpdatedAt time.Time
	SizeBytes int64
	FileCount int64
}

func (c syncAdminProjectionCanary) matches(ownerID string, updatedAt time.Time, sizeBytes, fileCount int64) bool {
	if !c.Present {
		return false
	}
	return c.OwnerID == ownerID &&
		c.UpdatedAt.Equal(updatedAt) &&
		c.SizeBytes == sizeBytes &&
		c.FileCount == fileCount
}

type syncDerivedStateCanary struct {
	Canonical        syncLibraryDerivedState
	LookupHead       string
	OrgProjection    syncAdminProjectionCanary
	OwnerProjection  syncAdminProjectionCanary
	GlobalProjection syncAdminProjectionCanary
}

func (c syncDerivedStateCanary) alignedWith(targetHead string) bool {
	row := c.Canonical.ProjectionRow
	return c.Canonical.HeadCommitID == targetHead &&
		c.LookupHead == targetHead &&
		c.OrgProjection.matches(row.OwnerID, row.UpdatedAt, row.SizeBytes, row.FileCount) &&
		c.OwnerProjection.matches(row.OwnerID, row.UpdatedAt, row.SizeBytes, row.FileCount) &&
		c.GlobalProjection.matches(row.OwnerID, row.UpdatedAt, row.SizeBytes, row.FileCount)
}

func retrySyncDerivedStateCanaryRead(targetHead string, readCanary func() (syncDerivedStateCanary, error), sleep func(time.Duration)) (syncDerivedStateCanary, error) {
	var lastErr error
	for attempt := 1; attempt <= libraryStatsProjectionRetryAttempts; attempt++ {
		canary, err := readCanary()
		if err != nil {
			lastErr = err
		} else if canary.Canonical.HeadCommitID != targetHead {
			lastErr = fmt.Errorf("stale canonical sync state: head_commit_id=%s want=%s", canary.Canonical.HeadCommitID, targetHead)
		} else {
			return canary, nil
		}
		if attempt < libraryStatsProjectionRetryAttempts && sleep != nil {
			sleep(libraryStatsProjectionRetryDelay)
		}
	}
	return syncDerivedStateCanary{}, lastErr
}

func (h *SyncHandler) fetchSyncLibraryDerivedState(orgID, repoID string) (syncLibraryDerivedState, error) {
	var state syncLibraryDerivedState
	row := db.AdminLibraryProjectionRow{OrgID: orgID, LibraryID: repoID}
	var deletedAt time.Time
	if err := h.db.Session().Query(`
		SELECT head_commit_id, owner_id, name, encrypted, storage_class, size_bytes, file_count, created_at, updated_at, deleted_at
		FROM libraries
		WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(
		&state.HeadCommitID,
		&row.OwnerID,
		&row.Name,
		&row.Encrypted,
		&row.StorageClass,
		&row.SizeBytes,
		&row.FileCount,
		&row.CreatedAt,
		&row.UpdatedAt,
		&deletedAt,
	); err != nil {
		return syncLibraryDerivedState{}, fmt.Errorf("read canonical sync state: %w", err)
	}
	if !deletedAt.IsZero() {
		deletedCopy := deletedAt
		row.DeletedAt = &deletedCopy
	}
	row.OwnerEmail, row.OwnerName = db.ResolveAdminLibraryOwnerFields(h.db.Session(), orgID, row.OwnerID)
	state.ProjectionRow = row
	return state, nil
}

// retrySyncDerivedStateRead invokes fetch up to libraryStatsProjectionRetryAttempts
// times, accepting the first state whose UpdatedAt is not before notBefore. This
// absorbs the stale-read window that can follow a successful LWT commit when the
// subsequent SELECT is served by a replica that has not yet applied the commit.
func retrySyncDerivedStateReadUntil(repoID string, fetch func() (syncLibraryDerivedState, error), validate func(syncLibraryDerivedState) error, sleep func(time.Duration)) (syncLibraryDerivedState, error) {
	var lastErr error
	for attempt := 1; attempt <= libraryStatsProjectionRetryAttempts; attempt++ {
		state, err := fetch()
		switch {
		case err != nil:
			lastErr = err
		case validate != nil:
			lastErr = validate(state)
			if lastErr == nil {
				return state, nil
			}
		default:
			return state, nil
		}
		if attempt < libraryStatsProjectionRetryAttempts && sleep != nil {
			sleep(libraryStatsProjectionRetryDelay)
		}
	}
	return syncLibraryDerivedState{}, lastErr
}

func retrySyncDerivedStateRead(repoID string, notBefore time.Time, fetch func() (syncLibraryDerivedState, error), sleep func(time.Duration)) (syncLibraryDerivedState, error) {
	return retrySyncDerivedStateReadUntil(
		repoID,
		fetch,
		func(state syncLibraryDerivedState) error {
			if state.ProjectionRow.UpdatedAt.Before(notBefore) {
				return fmt.Errorf("stale canonical sync state for %s: updated_at=%s want>=%s",
					repoID,
					state.ProjectionRow.UpdatedAt.Format(time.RFC3339Nano),
					notBefore.Format(time.RFC3339Nano))
			}
			return nil
		},
		sleep,
	)
}

// syncLibraryHeadDerivedState reconciles libraries_by_id and the admin projection
// against the canonical libraries row. The CAS-controlled fields (head_commit_id,
// size_bytes, file_count, updated_at) are taken directly from the values the CAS
// just wrote rather than from the read-back: depending on read-after-write
// convergence is unnecessary when the writer already holds the authoritative
// values. The read+stale-guard is still required to pick up admin-controlled
// fields (owner, name, encrypted, storage_class, deleted_at) at a snapshot that
// is at least as fresh as the CAS commit moment.
func (h *SyncHandler) syncLibraryHeadDerivedState(orgID, repoID, commitID string, notBefore time.Time, totalSize, fileCount int64) error {
	return syncLibraryHeadDerivedStateUsing(
		repoID,
		notBefore,
		func() (syncLibraryDerivedState, error) {
			return h.fetchSyncLibraryDerivedState(orgID, repoID)
		},
		func(repoID string, state syncLibraryDerivedState) error {
			overrideSyncLibraryCASFields(&state, commitID, notBefore, totalSize, fileCount)
			return h.writeSyncLibraryDerivedState(repoID, state)
		},
		time.Sleep,
	)
}

// overrideSyncLibraryCASFields applies the post-CAS authoritative values to a
// state derived from a read of libraries. It is invoked at write time, after
// retrySyncDerivedStateRead has accepted a row whose UpdatedAt is at least as
// fresh as notBefore; the override then ensures the projection write reflects
// exactly what the CAS committed instead of relying on the read carrying it.
func overrideSyncLibraryCASFields(state *syncLibraryDerivedState, commitID string, updatedAt time.Time, sizeBytes, fileCount int64) {
	state.HeadCommitID = commitID
	state.ProjectionRow.SizeBytes = sizeBytes
	state.ProjectionRow.FileCount = fileCount
	state.ProjectionRow.UpdatedAt = updatedAt
}

// syncLibraryHeadDerivedStateUsing wires the read-with-stale-guard and the
// batch-write into a single sequence. It is exported via lowercase package
// linkage so tests can inject deterministic read/write closures and assert
// the read-side stale loop and the write-side error propagation in isolation.
func syncLibraryHeadDerivedStateUsing(
	repoID string,
	notBefore time.Time,
	read func() (syncLibraryDerivedState, error),
	write func(repoID string, state syncLibraryDerivedState) error,
	sleep func(time.Duration),
) error {
	state, err := retrySyncDerivedStateRead(repoID, notBefore, read, sleep)
	if err != nil {
		return fmt.Errorf("failed to read library state after sync update: %w", err)
	}
	if err := write(repoID, state); err != nil {
		return fmt.Errorf("failed to sync head lookup/admin projection: %w", err)
	}
	return nil
}

func repairPublishedSyncHeadAfterCounterFailureUsing(
	repoID string,
	notBefore time.Time,
	read func() (syncLibraryDerivedState, error),
	reconcileLibraryStorage func(syncLibraryDerivedState) error,
	queueAggregateReconciliation func(syncLibraryDerivedState) error,
	write func(syncLibraryDerivedState) error,
	sleep func(time.Duration),
) error {
	state, err := retrySyncDerivedStateRead(repoID, notBefore, read, sleep)
	if err != nil {
		return fmt.Errorf("failed to read canonical library state for sync head repair: %w", err)
	}
	if err := reconcileLibraryStorage(state); err != nil {
		return fmt.Errorf("failed to reconcile sync library storage state: %w", err)
	}
	if err := queueAggregateReconciliation(state); err != nil {
		return fmt.Errorf("failed to queue aggregate storage reconciliation: %w", err)
	}
	if err := write(state); err != nil {
		return fmt.Errorf("failed to sync head lookup/admin projection: %w", err)
	}
	return nil
}

// repairPublishedSyncHeadAfterCounterFailure runs when the post-CAS storage
// counter delta failed. The CAS-controlled fields (commitID, updatedAt,
// totalSize, fileCount) are propagated authoritatively from the publisher's
// scope to (1) seed the lib-scope counter reconciliation with the truth that
// the CAS just committed and (2) keep the projection row consistent with the
// canonical row without relying on read-after-write convergence. The override
// happens at consume-time (not read-time) so the read-side stale-guard still
// rejects pre-CAS replica snapshots for the admin-controlled fields.
func (h *SyncHandler) repairPublishedSyncHeadAfterCounterFailure(orgID, repoID, commitID string, notBefore time.Time, totalSize, fileCount int64) error {
	return repairPublishedSyncHeadAfterCounterFailureUsing(
		repoID,
		notBefore,
		func() (syncLibraryDerivedState, error) {
			return h.fetchSyncLibraryDerivedState(orgID, repoID)
		},
		func(state syncLibraryDerivedState) error {
			overrideSyncLibraryCASFields(&state, commitID, notBefore, totalSize, fileCount)
			return h.reconcilePublishedSyncLibraryStorage(orgID, repoID, state)
		},
		func(state syncLibraryDerivedState) error {
			return h.queueAggregateStorageReconciliation(orgID, state.ProjectionRow.OwnerID)
		},
		func(state syncLibraryDerivedState) error {
			overrideSyncLibraryCASFields(&state, commitID, notBefore, totalSize, fileCount)
			return h.writeSyncLibraryDerivedState(repoID, state)
		},
		time.Sleep,
	)
}

// handleSyncHeadIdempotentSuccess runs the canary-then-repair flow when the
// caller's targetHead already equals canonical libraries.head_commit_id. A
// previous attempt may have failed AFTER the CAS while running post-CAS side
// effects (storage counters, aggregate reconciliation queue, libraries_by_id
// or admin projection writes). If any of those left derived state behind,
// returning 200 here would silently bless that drift and the client would
// never trigger another publish. The canary check uses libraries_by_id plus
// the active admin projection tables: if they all still reflect canonical,
// derived state is in sync and the caller short-circuits with 200; otherwise
// it re-runs the full post-CAS repair flow before reporting success, and
// returns 503 + Retry-After if the repair itself fails so the client retries
// instead of silently moving on. The repair function is dispatched through
// repairSyncHeadDerivedStateIfDriftedFn when set so unit tests can inject a
// failing canary without needing a real DB session.
func (h *SyncHandler) handleSyncHeadIdempotentSuccess(c *gin.Context, orgID, repoID, targetHead, operation string) {
	if err := h.repairPublishedSyncCommitBlockDelta(orgID, repoID, targetHead); err != nil {
		log.Printf("%s: idempotent path detected block-reference drift for repo %s but repair failed: %v", operation, repoID, err)
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish block-reference reconciliation pending; retry"})
		return
	}
	repair := h.repairSyncHeadDerivedStateIfDriftedFn
	if repair == nil {
		repair = h.repairSyncHeadDerivedStateIfDrifted
	}
	if err := repair(orgID, repoID, targetHead); err != nil {
		log.Printf("%s: idempotent path detected derived-state drift for repo %s but repair failed: %v", operation, repoID, err)
		c.Header("Retry-After", "1")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "sync head publish derived state repair pending; retry"})
		return
	}
	log.Printf("%s: repo %s head already at %s; treating as idempotent success", operation, repoID, targetHead)
	c.Status(http.StatusOK)
}

// repairSyncHeadDerivedStateIfDrifted is invoked from the idempotent fast-path
// in handleSyncHeadPromotion. It uses an O(1) canary over libraries_by_id plus
// the active admin projection tables against the canonical libraries row. When
// they all still reflect the published head/stats, derived state is consistent
// and the caller can short-circuit. When any surface drifted, a prior publish
// attempt left derived state behind (counter delta failure with failed repair,
// aggregate-reconcile queue insert failure, or a partial lookup/admin
// projection write). In that case it re-runs the full post-CAS repair flow
// against the canonical row, guaranteeing that an otherwise-200-returning
// idempotent retry actually converges derived state.
func (h *SyncHandler) repairSyncHeadDerivedStateIfDrifted(orgID, repoID, targetHead string) error {
	return repairSyncHeadDerivedStateIfDriftedUsing(
		targetHead,
		func() (syncDerivedStateCanary, error) { return h.readSyncDerivedStateCanary(orgID, repoID) },
		func(updatedAt time.Time, totalSize, fileCount int64) error {
			return h.repairPublishedSyncHeadAfterCounterFailure(orgID, repoID, targetHead, updatedAt, totalSize, fileCount)
		},
		time.Sleep,
	)
}

// repairSyncHeadDerivedStateIfDriftedUsing is the testable seam: it composes
// the canary read and the repair invocation so unit tests can drive each
// branch with deterministic closures.
func repairSyncHeadDerivedStateIfDriftedUsing(
	targetHead string,
	readCanary func() (syncDerivedStateCanary, error),
	repair func(updatedAt time.Time, totalSize, fileCount int64) error,
	sleep func(time.Duration),
) error {
	canary, err := retrySyncDerivedStateCanaryRead(targetHead, readCanary, sleep)
	if err != nil {
		return fmt.Errorf("read sync derived-state canary: %w", err)
	}
	if canary.alignedWith(targetHead) {
		return nil
	}
	if err := repair(
		canary.Canonical.ProjectionRow.UpdatedAt,
		canary.Canonical.ProjectionRow.SizeBytes,
		canary.Canonical.ProjectionRow.FileCount,
	); err != nil {
		return fmt.Errorf("repair drifted sync derived state: %w", err)
	}
	return nil
}

func (h *SyncHandler) readSyncDerivedStateCanary(orgID, repoID string) (syncDerivedStateCanary, error) {
	state, err := h.fetchSyncLibraryDerivedState(orgID, repoID)
	if err != nil {
		return syncDerivedStateCanary{}, err
	}
	lookupHead, err := h.readLookupHead(repoID)
	if err != nil {
		return syncDerivedStateCanary{}, err
	}
	orgProjection, err := h.readOrgProjectionCanary(orgID, repoID)
	if err != nil {
		return syncDerivedStateCanary{}, err
	}
	ownerProjection, err := h.readOwnerProjectionCanary(orgID, state.ProjectionRow.OwnerID, repoID)
	if err != nil {
		return syncDerivedStateCanary{}, err
	}
	globalProjection, err := h.readGlobalProjectionCanary(db.AdminLibraryBucketDay(state.ProjectionRow.CreatedAt), orgID, repoID)
	if err != nil {
		return syncDerivedStateCanary{}, err
	}
	return syncDerivedStateCanary{
		Canonical:        state,
		LookupHead:       lookupHead,
		OrgProjection:    orgProjection,
		OwnerProjection:  ownerProjection,
		GlobalProjection: globalProjection,
	}, nil
}

func (h *SyncHandler) readLookupHead(repoID string) (string, error) {
	var lookupHead string
	if err := h.db.Session().Query(`
		SELECT head_commit_id FROM libraries_by_id WHERE library_id = ?
	`, repoID).Scan(&lookupHead); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("read libraries_by_id head: %w", err)
	}
	return lookupHead, nil
}

func (h *SyncHandler) readOrgProjectionCanary(orgID, repoID string) (syncAdminProjectionCanary, error) {
	var canary syncAdminProjectionCanary
	if err := h.db.Session().Query(`
		SELECT owner_id, updated_at, size_bytes, file_count FROM libraries_by_org_updated WHERE org_id = ? AND library_id = ?
	`, orgID, repoID).Scan(&canary.OwnerID, &canary.UpdatedAt, &canary.SizeBytes, &canary.FileCount); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return syncAdminProjectionCanary{}, nil
		}
		return syncAdminProjectionCanary{}, fmt.Errorf("read org admin projection canary: %w", err)
	}
	canary.Present = true
	return canary, nil
}

func (h *SyncHandler) readOwnerProjectionCanary(orgID, ownerID, repoID string) (syncAdminProjectionCanary, error) {
	var canary syncAdminProjectionCanary
	if err := h.db.Session().Query(`
		SELECT updated_at, size_bytes, file_count FROM libraries_by_owner WHERE org_id = ? AND owner_id = ? AND library_id = ?
	`, orgID, ownerID, repoID).Scan(&canary.UpdatedAt, &canary.SizeBytes, &canary.FileCount); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return syncAdminProjectionCanary{}, nil
		}
		return syncAdminProjectionCanary{}, fmt.Errorf("read owner admin projection canary: %w", err)
	}
	canary.Present = true
	canary.OwnerID = ownerID
	return canary, nil
}

func (h *SyncHandler) readGlobalProjectionCanary(bucketDay, orgID, repoID string) (syncAdminProjectionCanary, error) {
	var canary syncAdminProjectionCanary
	if err := h.db.Session().Query(`
		SELECT owner_id, updated_at, size_bytes, file_count FROM libraries_admin_global_by_updated WHERE bucket_day = ? AND org_id = ? AND library_id = ?
	`, bucketDay, orgID, repoID).Scan(&canary.OwnerID, &canary.UpdatedAt, &canary.SizeBytes, &canary.FileCount); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return syncAdminProjectionCanary{}, nil
		}
		return syncAdminProjectionCanary{}, fmt.Errorf("read global admin projection canary: %w", err)
	}
	canary.Present = true
	return canary, nil
}

func (h *SyncHandler) reconcilePublishedSyncLibraryStorage(orgID, repoID string, state syncLibraryDerivedState) error {
	if err := traffic.ReconcileStorageScope(h.db, traffic.LibraryStorageScope(orgID, repoID), traffic.StorageSnapshot{
		BytesUsed: state.ProjectionRow.SizeBytes,
		FileCount: state.ProjectionRow.FileCount,
	}); err != nil {
		return fmt.Errorf("reconcile library scope: %w", err)
	}
	return nil
}

func (h *SyncHandler) queueAggregateStorageReconciliation(orgID, ownerID string) error {
	batch := h.db.Session().Batch(gocql.LoggedBatch)
	traffic.AddAggregateStorageReconciliationQueries(batch, orgID, ownerID, time.Now().UTC())
	if err := batch.Exec(); err != nil {
		return fmt.Errorf("queue aggregate storage reconciliation: %w", err)
	}
	return nil
}

func (h *SyncHandler) writeSyncLibraryDerivedState(repoID string, state syncLibraryDerivedState) error {
	batch := h.db.Session().Batch(gocql.LoggedBatch)
	batch.Query(`
		UPDATE libraries_by_id SET head_commit_id = ?
		WHERE library_id = ?
	`, state.HeadCommitID, repoID)
	db.AddUpsertAdminLibraryReadModelQuery(batch, state.ProjectionRow)
	return batch.Exec()
}

const (
	libraryStatsProjectionRetryAttempts = 3
	libraryStatsProjectionRetryDelay    = 50 * time.Millisecond
)

func retryLibraryStatsProjectionSync(sync func() error, sleep func(time.Duration)) error {
	var lastErr error
	for attempt := 1; attempt <= libraryStatsProjectionRetryAttempts; attempt++ {
		if err := sync(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if attempt < libraryStatsProjectionRetryAttempts && sleep != nil {
			sleep(libraryStatsProjectionRetryDelay)
		}
	}
	return lastErr
}

// calculateDirStats recursively calculates total size and file count for a directory.
func (h *SyncHandler) calculateDirStats(repoID, dirFSID string) (totalSize int64, fileCount int64) {
	var dirEntriesJSON string
	err := h.db.Session().Query(`
		SELECT dir_entries FROM fs_objects WHERE library_id = ? AND fs_id = ?
	`, repoID, dirFSID).Scan(&dirEntriesJSON)
	if err != nil || dirEntriesJSON == "" || dirEntriesJSON == "[]" {
		return 0, 0
	}

	var entries []map[string]interface{}
	if err := json.Unmarshal([]byte(dirEntriesJSON), &entries); err != nil {
		return 0, 0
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
			childSize, childCount := h.calculateDirStats(repoID, childID)
			totalSize += childSize
			fileCount += childCount
		} else if mode == 33188 { // Regular file
			if size, ok := entry["size"].(float64); ok {
				totalSize += int64(size)
			} else if sizeInt, ok := entry["size"].(int64); ok {
				totalSize += sizeInt
			}
			fileCount++
		}
	}

	return totalSize, fileCount
}
