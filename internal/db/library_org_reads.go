package db

import (
	"sort"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// libraries has one partition per library, so nothing can read "the libraries
// of an organization" from it by key. The reads here are the replacements:
// by id when the caller knows the libraries, through an organization read model
// when it does not, and a full scan when a decision needs every canonical row.

// libraryIDChunkSize bounds the partitions one IN query asks its coordinator for.
const libraryIDChunkSize = 50

// LibraryIDChunks sorts and deduplicates ids and splits them for
// `WHERE org_id = ? AND library_id IN ?` on libraries.
func LibraryIDChunks(ids []string) [][]string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	unique := sorted[:0]
	for i, id := range sorted {
		if i == 0 || id != sorted[i-1] {
			unique = append(unique, id)
		}
	}
	var chunks [][]string
	for len(unique) > libraryIDChunkSize {
		chunks = append(chunks, unique[:libraryIDChunkSize:libraryIDChunkSize])
		unique = unique[libraryIDChunkSize:]
	}
	if len(unique) > 0 {
		chunks = append(chunks, unique)
	}
	return chunks
}

// TrashedLibrary is the canonical state of a soft-deleted library.
type TrashedLibrary struct {
	LibraryID    string
	OwnerID      string
	Name         string
	StorageClass string
	SizeBytes    int64
	DeletedAt    time.Time
}

// ListTrashedLibraries returns the soft-deleted libraries of an organization.
// The read models only name the candidates: whether a library is deleted, when,
// and who owns it come from its canonical row. Both are read because
// ReconcileDeletedAdminLibraryRowsByOrg deletes a libraries_deleted_by_org row
// for good when its region has not received the canonical deletion yet. The
// deleted_at of libraries_by_org_updated is not a filter either: a refresh that
// read the library before its deletion can clear it. So this reads the
// canonical row of every library of the organization.
func ListTrashedLibraries(session *gocql.Session, orgID string) ([]TrashedLibrary, error) {
	var ids []string
	collect := func(iter *gocql.Iter) error {
		var id string
		for iter.Scan(&id) {
			ids = append(ids, id)
		}
		return iter.Close()
	}
	if err := collect(session.Query(`
		SELECT library_id FROM libraries_deleted_by_org WHERE org_id = ?
	`, orgID).Iter()); err != nil {
		return nil, err
	}
	if err := collect(session.Query(`
		SELECT library_id FROM libraries_by_org_updated WHERE org_id = ?
	`, orgID).Iter()); err != nil {
		return nil, err
	}

	var trashed []TrashedLibrary
	for _, chunk := range LibraryIDChunks(ids) {
		iter := session.Query(`
			SELECT library_id, owner_id, name, storage_class, size_bytes, deleted_at
			FROM libraries WHERE org_id = ? AND library_id IN ?
		`, orgID, chunk).Iter()
		var lib TrashedLibrary
		for iter.Scan(&lib.LibraryID, &lib.OwnerID, &lib.Name, &lib.StorageClass, &lib.SizeBytes, &lib.DeletedAt) {
			if !lib.DeletedAt.IsZero() {
				trashed = append(trashed, lib)
			}
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	sort.Slice(trashed, func(i, j int) bool { return trashed[i].LibraryID < trashed[j].LibraryID })
	return trashed, nil
}

// CountOrgLibraries counts the libraries of an organization, soft-deleted ones
// included, as the administrator lists and the library limit see them. A library
// whose creation was rolled back counts until its read models are cleaned. After
// an error the count covers only the rows read before it.
func CountOrgLibraries(session *gocql.Session, orgID string) (int, error) {
	iter := session.Query(`
		SELECT library_id FROM libraries_by_org_updated WHERE org_id = ?
	`, orgID).Iter()
	count := 0
	var id string
	for iter.Scan(&id) {
		count++
	}
	return count, iter.Close()
}

// OrgLibraryRow is one canonical libraries row as ScanOrgLibraries reports it.
type OrgLibraryRow struct {
	LibraryID    string
	OwnerID      string
	StorageClass string
	DeletedAt    time.Time
}

// ScanOrgLibraries calls visit for every canonical libraries row of an
// organization until visit returns false. It reads the whole table: the cost
// grows with the platform, not with the organization, so it is for rare
// background work whose decision must not depend on a read model. A row a late
// update left without owner is reported too.
//
// A nil error without a stop means the scan reached the end of the table. On
// any error the organization must not be treated as empty.
func ScanOrgLibraries(session *gocql.Session, orgID string, visit func(OrgLibraryRow) bool) error {
	iter := session.Query(`
		SELECT org_id, library_id, owner_id, storage_class, deleted_at FROM libraries
	`).Iter()
	var rowOrgID string
	var row OrgLibraryRow
	for iter.Scan(&rowOrgID, &row.LibraryID, &row.OwnerID, &row.StorageClass, &row.DeletedAt) {
		if rowOrgID == orgID && !visit(row) {
			break
		}
	}
	return iter.Close()
}
