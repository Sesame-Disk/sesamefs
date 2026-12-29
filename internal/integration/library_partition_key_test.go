//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	dbpkg "github.com/Sesame-Disk/sesamefs/internal/db"
	gcpkg "github.com/Sesame-Disk/sesamefs/internal/gc"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/google/uuid"
)

// libraries has one partition per library, so "the libraries of an
// organization" comes from read models or from a canonical scan. These tests
// cover what those reads must not lose.

func transferLibraryForTest(t *testing.T, repoID, ownerEmail string) {
	t.Helper()
	resp := superadminClient.PutJSON(t, "/api/v2.1/admin/libraries/"+repoID+"/transfer/", map[string]string{"owner": ownerEmail})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("transfer %s to %s: status=%d body=%s", repoID, ownerEmail, resp.StatusCode, responseBody(t, resp))
	}
	resp.Body.Close()
}

func userTrashContainsForTest(t *testing.T, c *testClient, repoID string) bool {
	t.Helper()
	resp := c.Get(t, "/api/v2.1/deleted-repos/")
	expectStatus(t, resp, http.StatusOK)
	return strings.Contains(responseBody(t, resp), repoID)
}

// A transfer changes the owner's read model key only. Deleting the previous
// rows of the other read models in the same batch removed the library from
// them, because a delete wins over an insert with the same timestamp.
func TestLibraryTransferKeepsOrganizationReadModels(t *testing.T) {
	session := shareProjectionDBForTest(t).Session()
	userID, ok := lookupUserIDByEmail(t, defaultUserEmail)
	if !ok {
		t.Fatalf("no user_id for %s", defaultUserEmail)
	}
	adminID, _ := lookupUserIDByEmail(t, defaultAdminEmail)
	before, err := dbpkg.CountOrgLibraries(session, defaultOrgID)
	if err != nil {
		t.Fatal(err)
	}
	repoID := createTestLibraryWithCleanup(t, adminClient, superadminClient, fmt.Sprintf("inttest-transfer-%d", time.Now().UnixNano()))

	transferLibraryForTest(t, repoID, defaultUserEmail)

	if row, found := adminLibraryProjectionRowForTest(t, session, defaultOrgID, repoID); !found || row.OwnerID != userID {
		t.Errorf("libraries_by_org_updated after transfer: found=%v owner=%q, want owner %s", found, row.OwnerID, userID)
	}
	if row, found := globalAdminLibraryProjectionRowForTest(t, session, defaultOrgID, repoID); !found || row.OwnerID != userID {
		t.Errorf("libraries_admin_global_by_updated after transfer: found=%v owner=%q, want owner %s", found, row.OwnerID, userID)
	}
	if _, found := adminOwnerLibraryProjectionRowForTest(t, session, defaultOrgID, userID, repoID); !found {
		t.Error("the new owner's libraries_by_owner row is missing")
	}
	if _, found := adminOwnerLibraryProjectionRowForTest(t, session, defaultOrgID, adminID, repoID); found {
		t.Error("the previous owner's libraries_by_owner row survived")
	}
	if after, err := dbpkg.CountOrgLibraries(session, defaultOrgID); err != nil || after != before+1 {
		t.Errorf("organization library count = %d (err %v), want %d", after, err, before+1)
	}
}

// The canonical row decides whose trash a library is in, even while the new
// owner's own read model has not caught up.
func TestTrashFollowsTransferredLibrary(t *testing.T) {
	session := shareProjectionDBForTest(t).Session()
	userID, ok := lookupUserIDByEmail(t, defaultUserEmail)
	if !ok {
		t.Fatalf("no user_id for %s", defaultUserEmail)
	}
	repoID := createTestLibraryWithCleanup(t, adminClient, superadminClient, fmt.Sprintf("inttest-trash-transfer-%d", time.Now().UnixNano()))
	resp := adminClient.Delete(t, "/api/v2.1/repos/"+repoID+"/")
	expectStatus(t, resp, http.StatusOK)
	resp.Body.Close()
	if !userTrashContainsForTest(t, adminClient, repoID) {
		t.Fatal("deleted library is not in its owner's trash")
	}

	transferLibraryForTest(t, repoID, defaultUserEmail)
	if err := session.Query(`DELETE FROM libraries_by_owner WHERE org_id = ? AND owner_id = ? AND library_id = ?`, defaultOrgID, userID, repoID).Exec(); err != nil {
		t.Fatal(err)
	}

	if !userTrashContainsForTest(t, userClient, repoID) {
		t.Error("transferred library is missing from the new owner's trash")
	}
	if userTrashContainsForTest(t, adminClient, repoID) {
		t.Error("transferred library is still in the previous owner's trash")
	}
	if !adminTrashContainsRepo(t, superadminClient, repoID, defaultUserEmail) {
		t.Error("transferred library is missing from the admin trash under its new owner")
	}
}

func TestListTrashedLibrariesReadsCanonicalStateAcrossChunks(t *testing.T) {
	session := shareProjectionDBForTest(t).Session()
	orgID, ownerID := uuid.NewString(), uuid.NewString()
	deletedAt := time.Now().UTC().Truncate(time.Millisecond)
	var ids []string
	insert := func(canonicalDeletedAt interface{}, canonical bool) string {
		id := uuid.NewString()
		t.Cleanup(func() {
			_ = session.Query(`DELETE FROM libraries WHERE org_id = ? AND library_id = ?`, orgID, id).Exec()
		})
		if canonical {
			if err := session.Query(`INSERT INTO libraries (org_id, library_id, owner_id, name, storage_class, size_bytes, deleted_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				orgID, id, ownerID, "canonical", "hot", int64(7), canonicalDeletedAt).Exec(); err != nil {
				t.Fatal(err)
			}
		}
		if err := session.Query(`INSERT INTO libraries_deleted_by_org (org_id, deleted_at, library_id, name) VALUES (?, ?, ?, ?)`,
			orgID, deletedAt, id, "stale").Exec(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	t.Cleanup(func() { _ = session.Query(`DELETE FROM libraries_deleted_by_org WHERE org_id = ?`, orgID).Exec() })
	for i := 0; i < 120; i++ {
		ids = append(ids, insert(deletedAt, true))
	}
	insert(nil, true)        // restored: the read model row is stale
	insert(deletedAt, false) // purged: no canonical row
	// A second read model row for one library must not list it twice.
	if err := session.Query(`INSERT INTO libraries_deleted_by_org (org_id, deleted_at, library_id) VALUES (?, ?, ?)`, orgID, deletedAt.Add(-time.Hour), ids[0]).Exec(); err != nil {
		t.Fatal(err)
	}

	trashed, err := dbpkg.ListTrashedLibraries(session, orgID)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	if len(trashed) != len(ids) {
		t.Fatalf("listed %d libraries, want %d", len(trashed), len(ids))
	}
	for i, lib := range trashed {
		if lib.LibraryID != ids[i] || lib.OwnerID != ownerID || lib.Name != "canonical" || lib.StorageClass != "hot" || lib.SizeBytes != 7 || !lib.DeletedAt.Equal(deletedAt) {
			t.Fatalf("row %d = %+v, want library %s with its canonical state", i, lib, ids[i])
		}
	}
}

// An administrator who lists the trash in a region that has the trash row of a
// deletion but not yet its canonical row prunes the trash row for good. The
// library must stay in its owner's trash and within reach of the clean-up.
func TestTrashSurvivesPrunedReadModelRow(t *testing.T) {
	session := shareProjectionDBForTest(t).Session()
	orgID, ownerID, repoID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Millisecond)
	row := dbpkg.AdminLibraryProjectionRow{
		OrgID: orgID, LibraryID: repoID, OwnerID: ownerID, Name: "lagging", StorageClass: "hot",
		SizeBytes: 7, CreatedAt: now, UpdatedAt: now,
	}
	deleted := row
	deleted.DeletedAt = &now
	t.Cleanup(func() {
		batch := session.Batch(gocql.LoggedBatch)
		batch.Query(`DELETE FROM libraries WHERE org_id = ? AND library_id = ?`, orgID, repoID)
		dbpkg.AddDeleteAdminLibraryReadModelQuery(batch, deleted)
		_ = batch.Exec()
	})
	// What the lagging region holds: the canonical row still live, the read
	// models already deleted.
	if err := session.Query(`INSERT INTO libraries (org_id, library_id, owner_id, name, storage_class, size_bytes, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		orgID, repoID, ownerID, row.Name, row.StorageClass, row.SizeBytes, now, now).Exec(); err != nil {
		t.Fatal(err)
	}
	batch := session.Batch(gocql.LoggedBatch)
	dbpkg.AddRefreshAdminLibraryReadModelQueries(batch, deleted, &row)
	if err := batch.Exec(); err != nil {
		t.Fatal(err)
	}
	if _, pruned, err := dbpkg.ReconcileDeletedAdminLibraryRowsByOrg(session, orgID); err != nil || pruned != 1 {
		t.Fatalf("reconcile pruned %d rows (err %v), want the lagging one", pruned, err)
	}
	if trashed, err := dbpkg.ListTrashedLibraries(session, orgID); err != nil || len(trashed) != 0 {
		t.Fatalf("trash while the canonical row is live = %+v, %v; want none", trashed, err)
	}

	// The canonical deletion arrives.
	if err := session.Query(`UPDATE libraries SET deleted_at = ? WHERE org_id = ? AND library_id = ?`, now, orgID, repoID).Exec(); err != nil {
		t.Fatal(err)
	}
	trashed, err := dbpkg.ListTrashedLibraries(session, orgID)
	if err != nil || len(trashed) != 1 || trashed[0].LibraryID != repoID || trashed[0].OwnerID != ownerID {
		t.Fatalf("trash after the canonical deletion arrived = %+v, %v; want library %s", trashed, err, repoID)
	}

	// A rename that read the library before the deletion refreshes the read
	// models last, so the remaining one says the library is live.
	renamed := row
	renamed.Name = "late rename"
	batch = session.Batch(gocql.LoggedBatch)
	dbpkg.AddRefreshAdminLibraryReadModelQueries(batch, renamed, &row)
	if err := batch.Exec(); err != nil {
		t.Fatal(err)
	}
	trashed, err = dbpkg.ListTrashedLibraries(session, orgID)
	if err != nil || len(trashed) != 1 || trashed[0].LibraryID != repoID || !trashed[0].DeletedAt.Equal(now) {
		t.Fatalf("trash after a late refresh = %+v, %v; want library %s", trashed, err, repoID)
	}
}

// The purge guard must see a row that no read model lists: a late update after
// a hard delete recreates a partial libraries row
// (ISSUE-LIBRARY-LATE-UPDATE-PARTIAL-ROW-01).
func TestOrgPurgeGuardSeesPartialLibraryRow(t *testing.T) {
	session := shareProjectionDBForTest(t).Session()
	store := gcpkg.NewCassandraStore(shareProjectionDBForTest(t))
	orgID, ownerID, partialID, ownedID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	deleteRow := func(id uuid.UUID) error {
		return session.Query(`DELETE FROM libraries WHERE org_id = ? AND library_id = ?`, orgID.String(), id.String()).Exec()
	}
	t.Cleanup(func() {
		_ = deleteRow(partialID)
		_ = deleteRow(ownedID)
		_ = session.Query(`DELETE FROM organizations WHERE org_id = ?`, orgID.String()).Exec()
	})
	if err := session.Query(`INSERT INTO organizations (org_id, name, status, deleted_at) VALUES (?, ?, ?, ?)`,
		orgID.String(), "inttest-purge-guard", "deleted", time.Now().UTC().Truncate(time.Millisecond)).Exec(); err != nil {
		t.Fatal(err)
	}
	if err := session.Query(`UPDATE libraries SET name = ? WHERE org_id = ? AND library_id = ?`, "late rename", orgID.String(), partialID.String()).Exec(); err != nil {
		t.Fatal(err)
	}
	if err := session.Query(`INSERT INTO libraries (org_id, library_id, owner_id) VALUES (?, ?, ?)`, orgID.String(), ownedID.String(), ownerID.String()).Exec(); err != nil {
		t.Fatal(err)
	}

	all, err := store.ListLibrariesForOrg(orgID)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListLibrariesForOrg = %+v, %v; want the owned and the partial row only", all, err)
	}
	owned, err := store.ListLibrariesByOwner(orgID, ownerID)
	if err != nil || len(owned) != 1 || owned[0] != ownedID {
		t.Fatalf("ListLibrariesByOwner = %v, %v; want [%s]", owned, err, ownedID)
	}

	if err := deleteRow(ownedID); err != nil {
		t.Fatal(err)
	}
	if err := store.HardDeleteOrg(orgID); err == nil || !strings.Contains(err.Error(), "still has live libraries") {
		t.Fatalf("HardDeleteOrg with a partial library row = %v, want a refusal", err)
	}
	if !canonicalOrganizationExists(t, orgID.String()) {
		t.Fatal("the refused purge deleted the organization")
	}
	if err := deleteRow(partialID); err != nil {
		t.Fatal(err)
	}
	if err := store.HardDeleteOrg(orgID); err != nil {
		t.Fatalf("HardDeleteOrg of an empty organization: %v", err)
	}
}
