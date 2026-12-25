//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/google/uuid"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
)

func groupMemberRole(t *testing.T, groupID, email string) string {
	t.Helper()
	userID, found := lookupUserIDByEmail(t, email)
	if !found {
		t.Fatalf("user %s not found", email)
	}
	var role string
	err := shareProjectionDBForTest(t).Session().Query(
		`SELECT role FROM group_members WHERE group_id = ? AND user_id = ?`, groupID, userID,
	).Scan(&role)
	if err != nil && err != gocql.ErrNotFound {
		t.Fatalf("read role of %s in group %s: %v", email, groupID, err)
	}
	return role
}

// Group membership decides library access, so changing it is a write.
func TestGroupMutationsRequireReadWriteScope(t *testing.T) {
	stamp := time.Now().UnixNano()
	name := fmt.Sprintf("inttest-group-scope-%d", stamp)
	tenant := provisionIsolatedTenant(t, "group-scope")
	// The default plan has no groups.
	updateAdminOrganization(t, tenant.orgID, map[string]interface{}{"plan": "pro", "quota_policy": "soft"})
	memberEmail := createScopeMember(t, tenant.orgID, fmt.Sprintf("group-scope-%d", stamp))
	readKey, rawKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("group-read-%d", stamp), apikeys.ScopeRead)
	groupID := createGroupForRegressionTest(t, tenant.client, name)
	group := "/api/v2.1/groups/" + groupID + "/"
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-group-scope-%d", stamp))

	member := group + "members/" + url.PathEscape(memberEmail) + "/"
	const scopeReason = "insufficient api key scope"
	for _, cred := range []struct {
		name   string
		client *testClient
		reason string
	}{
		{"read key", readKey, scopeReason},
		{"derived session", derivedClientFor(t, tenant.email, rawKey), scopeReason},
		{"repo token", createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("group-%d", stamp)), "repo API tokens cannot access this endpoint"},
	} {
		// The deletion runs last so that every other attempt has a group to act on.
		for _, attempt := range []struct {
			name string
			run  func() *http.Response
		}{
			{"create", func() *http.Response {
				return cred.client.PostJSON(t, "/api/v2.1/groups/", map[string]string{"name": name + "-denied"})
			}},
			{"create without slash", func() *http.Response {
				return cred.client.PostJSON(t, "/api/v2.1/groups", map[string]string{"name": name + "-denied"})
			}},
			{"rename", func() *http.Response {
				return cred.client.PutJSON(t, group, map[string]string{"name": name + "-denied"})
			}},
			{"add member", func() *http.Response {
				return cred.client.PostJSON(t, group+"members/", map[string]string{"email": memberEmail})
			}},
			{"bulk add", func() *http.Response {
				return cred.client.PostJSON(t, group+"members/bulk/", map[string][]string{"emails": {memberEmail}})
			}},
			{"import", func() *http.Response { return cred.client.PostJSON(t, group+"members/import/", nil) }},
			{"set admin", func() *http.Response { return cred.client.PutJSON(t, member, map[string]bool{"is_admin": true}) }},
			{"remove member", func() *http.Response { return cred.client.Delete(t, member) }},
			{"transfer", func() *http.Response { return cred.client.PutJSON(t, group, map[string]string{"owner": memberEmail}) }},
			{"delete", func() *http.Response { return cred.client.Delete(t, group) }},
		} {
			assertForbiddenBecause(t, cred.name+" "+attempt.name, attempt.run(), cred.reason)
		}
	}
	resp := tenant.client.Get(t, group)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("group after refused changes: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	if got := responseJSON(t, resp)["name"]; got != name {
		t.Errorf("group name = %v after refused changes, want %q", got, name)
	}
	if role := groupMemberRole(t, groupID, memberEmail); role != "" {
		t.Errorf("refused changes left %s in the group as %q", memberEmail, role)
	}

	assertStatus(t, "read key list groups", readKey.Get(t, "/api/v2.1/groups/"), http.StatusOK)
	assertStatus(t, "read key list members", readKey.Get(t, group+"members/"), http.StatusOK)
	assertStatus(t, "read-write key rename", tenant.client.PutJSON(t, group, map[string]string{"name": name + "-renamed"}), http.StatusOK)
	assertStatus(t, "read-write key add member", tenant.client.PostJSON(t, group+"members/", map[string]string{"email": memberEmail}), http.StatusOK)
	assertStatus(t, "read-write key set admin", tenant.client.PutJSON(t, member, map[string]bool{"is_admin": true}), http.StatusOK)
	assertStatus(t, "read-write key remove member", tenant.client.Delete(t, member), http.StatusOK)
	// The fixture cleanup deletes the group with the same read-write key.
}

// Anyone can create a group and administer it, and write access to a library is
// not ownership, so neither lets a user trash someone else's library.
func TestGroupLibraryDeleteRequiresLibraryOwner(t *testing.T) {
	stamp := time.Now().UnixNano()
	groupID := createGroupForRegressionTest(t, userClient, fmt.Sprintf("inttest-group-delete-%d", stamp))
	repoID := createTestLibrary(t, adminClient, fmt.Sprintf("inttest-group-delete-%d", stamp))
	groupLibraries := "/api/v2.1/groups/" + groupID + "/group-owned-libraries/"
	sharedItems := "/api2/repos/" + repoID + "/dir/shared_items/?p=/"
	refused := func(label string) {
		t.Helper()
		assertStatus(t, label, userClient.Delete(t, groupLibraries+repoID+"/"), http.StatusForbidden)
		assertStatus(t, label+": library survives", adminClient.Get(t, "/api2/repos/"+repoID+"/"), http.StatusOK)
	}

	refused("unrelated library")
	assertStatus(t, "share read-write with the user", adminClient.PutJSON(t, sharedItems, map[string]interface{}{
		"share_type": "user", "username": []string{defaultUserEmail}, "permission": "rw",
	}), http.StatusOK)
	refused("library shared read-write with the group admin")
	assertStatus(t, "share read-write with the group", adminClient.PutJSON(t, sharedItems, map[string]interface{}{
		"share_type": "group", "group_id": []string{groupID}, "permission": "rw",
	}), http.StatusOK)
	refused("library shared read-write with the group")

	created := userClient.PostJSON(t, groupLibraries, map[string]string{"name": fmt.Sprintf("inttest-group-own-%d", stamp)})
	if created.StatusCode != http.StatusOK {
		t.Fatalf("create group library: status=%d body=%s", created.StatusCode, responseBody(t, created))
	}
	ownID, _ := responseJSON(t, created)["repo_id"].(string)
	assertStatus(t, "owner deletes", userClient.Delete(t, groupLibraries+ownID+"/"), http.StatusOK)
	assertStatus(t, "library is in the trash", userClient.Get(t, "/api2/repos/"+ownID+"/"), http.StatusNotFound)
}

func TestDeletedLibraryOfAnotherUserRequiresAdminScope(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "trash-scope")
	stamp := time.Now().UnixNano()
	_, member := createMemberKeyClient(t, tenant, fmt.Sprintf("trash-scope-%d", stamp))
	repoID := createTestLibrary(t, member, fmt.Sprintf("inttest-trash-scope-%d", stamp))
	library, trashed := "/api2/repos/"+repoID+"/", "/repos/deleted/"+repoID+"/"
	_, rawWriteKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("trash-scope-%d", stamp), apikeys.ScopeReadWrite)
	assertStatus(t, "member trashes own library", member.Delete(t, library), http.StatusOK)

	for _, cred := range []scopeTestCredential{
		{"admin's read-write key", tenant.client},
		{"admin's derived session", derivedClientFor(t, tenant.email, rawWriteKey)},
	} {
		for _, prefix := range []string{"/api/v2.1", "/api2"} {
			assertStatus(t, cred.name+" restore "+prefix, cred.client.PutJSON(t, prefix+trashed, nil), http.StatusForbidden)
			assertStatus(t, cred.name+" purge "+prefix, cred.client.Delete(t, prefix+trashed), http.StatusForbidden)
		}
	}
	assertStatus(t, "still in the trash", member.Get(t, library), http.StatusNotFound)

	assertStatus(t, "admin key restores", tenant.adminClient.PutJSON(t, "/api/v2.1"+trashed, nil), http.StatusOK)
	assertStatus(t, "restored", member.Get(t, library), http.StatusOK)
	assertStatus(t, "member trashes it again", member.Delete(t, library), http.StatusOK)
	assertStatus(t, "owner's read-write key restores", member.PutJSON(t, "/api/v2.1"+trashed, nil), http.StatusOK)
}

func restoreJobCount(t *testing.T, orgID, repoID string) int {
	t.Helper()
	var count int
	if err := shareProjectionDBForTest(t).Session().Query(
		`SELECT COUNT(*) FROM restore_jobs WHERE org_id = ? AND library_id = ?`, orgID, repoID,
	).Scan(&count); err != nil {
		t.Fatalf("count restore jobs of %s: %v", repoID, err)
	}
	return count
}

func TestRestoreJobRoutesRequireLibraryAccess(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "restore-jobs")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-restore-%d", stamp))
	otherID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-restore-other-%d", stamp))
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("restore-%d", stamp))
	readKey, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("restore-read-%d", stamp), apikeys.ScopeRead)
	readToken := createRepoTokenWithPermission(t, tenant.adminClient, repoID, fmt.Sprintf("restore-r-%d", stamp), "r")
	otherToken := createRepoTokenWithPermission(t, tenant.adminClient, otherID, fmt.Sprintf("restore-other-%d", stamp), "rw")

	base := "/api/v2/repos/" + repoID
	request := func(c *testClient) *http.Response {
		return c.PostJSON(t, base+"/file/restore", map[string]string{"path": "/keep.txt"})
	}
	resp := request(tenant.client)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("owner request: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	jobID, _ := responseJSON(t, resp)["job_id"].(string)
	expectReads := func(label string, c *testClient, want, listed int) {
		t.Helper()
		assertStatus(t, label+" status", c.Get(t, base+"/file/restore-status?p=/keep.txt"), want)
		assertStatus(t, label+" job", c.Get(t, base+"/restore-jobs/"+jobID), want)
		resp := c.Get(t, "/api/v2/restore-jobs")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s list: status=%d body=%s", label, resp.StatusCode, responseBody(t, resp))
		}
		var jobs []map[string]interface{}
		decodeJSON(t, resp, &jobs)
		if len(jobs) != listed {
			t.Errorf("%s lists %d restore jobs, want %d", label, len(jobs), listed)
		}
	}

	expectReads("member without access", member, http.StatusForbidden, 0)
	expectReads("repo token for another library", otherToken, http.StatusForbidden, 0)
	assertStatus(t, "member without access request", request(member), http.StatusForbidden)
	assertStatus(t, "repo token for another library request", request(otherToken), http.StatusForbidden)
	assertStatus(t, "another organization request", request(userClient), http.StatusForbidden)
	assertStatus(t, "unknown library request", tenant.client.PostJSON(t, "/api/v2/repos/"+uuid.NewString()+"/file/restore",
		map[string]string{"path": "/keep.txt"}), http.StatusForbidden)

	if status, body := createFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library read-only: status=%d body=%s", status, body)
	}
	for _, reader := range []scopeTestCredential{
		{"read-only member", member},
		{"owner's read key", readKey},
		{"read-only repo token", readToken},
	} {
		expectReads(reader.name, reader.client, http.StatusOK, 1)
		assertStatus(t, reader.name+" request", request(reader.client), http.StatusForbidden)
	}
	if got := restoreJobCount(t, tenant.orgID, repoID); got != 1 {
		t.Errorf("library has %d restore jobs after refused requests, want 1", got)
	}
	// Jobs are always stored under the caller's organization.
	if got := restoreJobCount(t, defaultOrgID, repoID); got != 0 {
		t.Errorf("another organization stored %d restore jobs for this library", got)
	}
}
