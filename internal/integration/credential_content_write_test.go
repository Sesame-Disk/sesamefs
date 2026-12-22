//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func mustUUID(t *testing.T, raw string) gocql.UUID {
	t.Helper()
	id, err := gocql.ParseUUID(raw)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", raw, err)
	}
	return id
}

func newScopeKeyManager(t *testing.T) *apikeys.Manager {
	t.Helper()
	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	return mgr
}

func libraryHeadCommit(t *testing.T, orgID, repoID string) string {
	t.Helper()
	var head string
	if err := shareProjectionDBForTest(t).Session().Query(
		`SELECT head_commit_id FROM libraries WHERE org_id = ? AND library_id = ?`, orgID, repoID,
	).Scan(&head); err != nil {
		t.Fatalf("read head of %s: %v", repoID, err)
	}
	return head
}

func ownedLibraryCount(t *testing.T, client *testClient) int {
	t.Helper()
	resp := client.Get(t, "/api/v2.1/repos/?type=mine")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list libraries: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	repos, _ := responseJSON(t, resp)["repos"].([]interface{})
	return len(repos)
}

func createRepoTokenWithPermission(t *testing.T, owner *testClient, repoID, appName, permission string) *testClient {
	t.Helper()
	resp := owner.PostJSON(t, "/api/v2.1/repos/"+repoID+"/repo-api-tokens/", map[string]string{
		"app_name": appName, "permission": permission,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create %s repo token: status=%d body=%s", permission, resp.StatusCode, responseBody(t, resp))
	}
	raw, _ := responseJSON(t, resp)["api_token"].(string)
	if raw == "" {
		t.Fatal("repo token response has no api_token")
	}
	t.Cleanup(func() {
		owner.Delete(t, "/api/v2.1/repos/"+repoID+"/repo-api-tokens/"+url.PathEscape(appName)+"/").Body.Close()
	})
	return newTestClient(baseURL, raw)
}

// contentWrite is one way to change a library's content. Every path has its own
// handler, so each needs its own credential check.
type contentWrite struct {
	name string
	run  func(t *testing.T, c *testClient, repoID string) *http.Response
}

func contentWrites(head string) []contentWrite {
	batch := func(op string) func(*testing.T, *testClient, string) *http.Response {
		return func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PostJSON(t, "/api/v2.1/repos/"+op+"/", map[string]interface{}{
				"src_repo_id": repoID, "src_parent_dir": "/", "src_dirents": []string{"keep.txt"},
				"dst_repo_id": repoID, "dst_parent_dir": "/folder",
			})
		}
	}
	return []contentWrite{
		{"mkdir", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/denied", nil)
		}},
		{"rename directory", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder&operation=rename", map[string]string{"newname": "denied"})
		}},
		{"delete directory", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.Delete(t, "/api2/repos/"+repoID+"/dir/?p=/folder")
		}},
		{"revert directory", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PostForm(t, "/api2/repos/"+repoID+"/dir/?p=/folder&operation=revert", url.Values{"commit_id": {head}})
		}},
		{"batch delete", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.DeleteJSON(t, "/api/v2.1/repos/batch-delete-item/", map[string]interface{}{
				"repo_id": repoID, "parent_dir": "/", "dirents": []string{"keep.txt"},
			})
		}},
		{"batch copy", batch("sync-batch-copy-item")},
		{"batch move", batch("sync-batch-move-item")},
		{"async batch copy", batch("async-batch-copy-item")},
		{"direct upload", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PostForm(t, "/api/v2.1/repos/"+repoID+"/upload/", url.Values{"parent_dir": {"/"}})
		}},
		{"upload link", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.Get(t, "/api2/repos/"+repoID+"/upload-link/?p=/")
		}},
		{"update link", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.Get(t, "/api2/repos/"+repoID+"/update-link/?p=/")
		}},
		{"lock file", func(t *testing.T, c *testClient, repoID string) *http.Response {
			return c.PutForm(t, "/api/v2.1/repos/"+repoID+"/file/?p=/keep.txt", url.Values{"operation": {"lock"}})
		}},
	}
}

func createContentFixture(t *testing.T, client *testClient, name string) string {
	t.Helper()
	repoID := createTestLibrary(t, client, name)
	assertStatus(t, "fixture mkdir", client.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder", nil), http.StatusCreated)
	uploadTestFile(t, client, repoID, "/", "keep.txt", "content for "+name)
	return repoID
}

func officeEditorMode(t *testing.T, client *testClient, repoID, path string) string {
	t.Helper()
	resp := client.Get(t, "/api/v2.1/repos/"+repoID+"/onlyoffice/?p="+url.QueryEscape(path))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OnlyOffice config: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	body := responseBody(t, resp)
	match := regexp.MustCompile(`"mode":"([a-z]+)"`).FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("OnlyOffice config has no mode: %s", body)
	}
	return match[1]
}

func TestReadAPIKeyCannotWriteContent(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "read-key-content")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-read-key-%d", stamp))
	uploadTestFile(t, tenant.client, repoID, "/", "report.docx", "office fixture")
	trashedID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-read-key-trashed-%d", stamp))
	assertStatus(t, "trash fixture library", tenant.client.Delete(t, "/api2/repos/"+trashedID+"/"), http.StatusOK)

	readClient, rawKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("read-key-content-%d", stamp), apikeys.ScopeRead)
	head := libraryHeadCommit(t, tenant.orgID, repoID)
	libraries := ownedLibraryCount(t, tenant.client)

	for _, cred := range []scopeTestCredential{
		{"direct key", readClient},
		{"derived session", derivedClientFor(t, tenant.email, rawKey)},
	} {
		t.Run(cred.name, func(t *testing.T) {
			for _, write := range contentWrites(head) {
				assertStatus(t, write.name, write.run(t, cred.client, repoID), http.StatusForbidden)
			}
			assertStatus(t, "create library", cred.client.PostForm(t, "/api2/repos/", url.Values{"name": {"denied"}}), http.StatusForbidden)
			assertStatus(t, "restore library", cred.client.PutJSON(t, "/api/v2.1/repos/deleted/"+trashedID+"/", nil), http.StatusForbidden)
			assertStatus(t, "purge library", cred.client.Delete(t, "/api/v2.1/repos/deleted/"+trashedID+"/"), http.StatusForbidden)

			// The editor saves through a callback that only knows the user.
			if mode := officeEditorMode(t, cred.client, repoID, "/report.docx"); mode != "view" {
				t.Errorf("OnlyOffice mode = %q, want view", mode)
			}

			assertStatus(t, "list directory", cred.client.Get(t, "/api2/repos/"+repoID+"/dir/?p=/"), http.StatusOK)
			assertStatus(t, "download link", cred.client.Get(t, "/api2/repos/"+repoID+"/file/?p=/keep.txt"), http.StatusOK)
		})
	}
	if got := libraryHeadCommit(t, tenant.orgID, repoID); got != head {
		t.Errorf("library head moved from %s to %s by refused writes", head, got)
	}
	if got := ownedLibraryCount(t, tenant.client); got != libraries {
		t.Errorf("owned libraries = %d after refused writes, want %d", got, libraries)
	}

	// The same user's read-write key keeps its purpose.
	if mode := officeEditorMode(t, tenant.client, repoID, "/report.docx"); mode != "edit" {
		t.Errorf("read-write key OnlyOffice mode = %q, want edit", mode)
	}
	assertStatus(t, "read-write key mkdir", tenant.client.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/allowed", nil), http.StatusCreated)
	assertStatus(t, "read-write key upload link", tenant.client.Get(t, "/api2/repos/"+repoID+"/upload-link/?p=/"), http.StatusOK)
	assertStatus(t, "read-write key restore", tenant.client.PutJSON(t, "/api/v2.1/repos/deleted/"+trashedID+"/", nil), http.StatusOK)
}

// Groups need a plan the isolated tenants do not have, so this uses the
// development organization.
func TestReadAPIKeyCannotCreateOrDeleteGroupLibraries(t *testing.T) {
	stamp := time.Now().UnixNano()
	groupID := createGroupForRegressionTest(t, adminClient, fmt.Sprintf("inttest-read-key-%d", stamp))
	groupLibraries := "/api/v2.1/groups/" + groupID + "/group-owned-libraries/"
	repoID := createTestLibrary(t, adminClient, fmt.Sprintf("inttest-read-key-group-%d", stamp))

	adminID, found := lookupUserIDByEmail(t, "admin@sesamefs.local")
	if !found {
		t.Fatal("development admin user not found")
	}
	readClient, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, defaultOrgID), mustUUID(t, adminID),
		fmt.Sprintf("read-key-group-%d", stamp), apikeys.ScopeRead)
	assertStatus(t, "create group library", readClient.PostForm(t, groupLibraries, url.Values{"name": {fmt.Sprintf("inttest-denied-%d", stamp)}}), http.StatusForbidden)
	assertStatus(t, "delete group library", readClient.Delete(t, groupLibraries+repoID+"/"), http.StatusForbidden)
	assertStatus(t, "library survives", adminClient.Get(t, "/api2/repos/"+repoID+"/"), http.StatusOK)
}

func TestRepoAPITokenWritesOnlyItsOwnLibrary(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "repo-token-content")
	stamp := time.Now().UnixNano()
	ownID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-repo-token-own-%d", stamp))
	otherID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-repo-token-other-%d", stamp))
	writer := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("content-rw-%d", stamp), "rw")
	reader := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("content-r-%d", stamp), "r")
	ownHead := libraryHeadCommit(t, tenant.orgID, ownID)
	otherHead := libraryHeadCommit(t, tenant.orgID, otherID)

	for _, write := range contentWrites(otherHead) {
		assertStatus(t, "rw token on another library: "+write.name, write.run(t, writer, otherID), http.StatusForbidden)
	}
	for _, write := range contentWrites(ownHead) {
		assertStatus(t, "read-only token: "+write.name, write.run(t, reader, ownID), http.StatusForbidden)
	}
	assertStatus(t, "rw token create library", writer.PostForm(t, "/api2/repos/", url.Values{"name": {"denied"}}), http.StatusForbidden)
	if got := libraryHeadCommit(t, tenant.orgID, otherID); got != otherHead {
		t.Errorf("another library's head moved from %s to %s", otherHead, got)
	}
	if got := libraryHeadCommit(t, tenant.orgID, ownID); got != ownHead {
		t.Errorf("read-only token moved its library's head from %s to %s", ownHead, got)
	}

	assertStatus(t, "rw token mkdir", writer.PostJSON(t, "/api2/repos/"+ownID+"/dir/?p=/allowed", nil), http.StatusCreated)
	uploadTestFile(t, writer, ownID, "/", "allowed.txt", "written by the repo token")
	assertStatus(t, "rw token batch delete", writer.DeleteJSON(t, "/api/v2.1/repos/batch-delete-item/", map[string]interface{}{
		"repo_id": ownID, "parent_dir": "/", "dirents": []string{"allowed.txt"},
	}), http.StatusOK)
}

func createMemberKeyClient(t *testing.T, tenant *isolatedTenant, label string) (string, *testClient) {
	t.Helper()
	email := createScopeMember(t, tenant.orgID, label)
	userID, found := lookupUserIDByEmail(t, email)
	if !found {
		t.Fatalf("user_id not found for %s", email)
	}
	client, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, userID), label, apikeys.ScopeReadWrite)
	return email, client
}

func countLibraryLinks(t *testing.T, orgID, repoID string) int {
	t.Helper()
	var count int
	if err := shareProjectionDBForTest(t).Session().Query(
		`SELECT COUNT(*) FROM share_links_by_library WHERE org_id = ? AND library_id = ?`, orgID, repoID,
	).Scan(&count); err != nil {
		t.Fatalf("count share links of %s: %v", repoID, err)
	}
	return count
}

func TestLegacyShareLinkCreationRequiresLibraryAuthority(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "legacy-share-link")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-legacy-link-%d", stamp))
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("legacy-link-%d", stamp))
	readClient, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("legacy-link-read-%d", stamp), apikeys.ScopeRead)
	repoToken := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("legacy-link-%d", stamp))

	create := func(c *testClient) *http.Response {
		return c.PostJSON(t, "/api/v2/share-links", map[string]interface{}{"repo_id": repoID, "path": "/keep.txt", "permission": "download"})
	}
	assertStatus(t, "member without access", create(member), http.StatusForbidden)
	assertStatus(t, "owner's read key", create(readClient), http.StatusForbidden)
	assertStatus(t, "repo API token", create(repoToken), http.StatusForbidden)

	// Preview-only access can read, but may not hand out external links.
	status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, "legacy-preview", `{"preview":true}`)
	if status != http.StatusOK {
		t.Fatalf("create custom permission: status=%d body=%s", status, body)
	}
	if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, memberEmail, permID); status != http.StatusOK {
		t.Fatalf("share with custom permission: status=%d body=%s", status, body)
	}
	assertStatus(t, "preview-only member", create(member), http.StatusForbidden)
	if got := countLibraryLinks(t, tenant.orgID, repoID); got != 0 {
		t.Errorf("refused requests left %d share links", got)
	}

	resp := create(tenant.client)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("owner create: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	token, _ := responseJSON(t, resp)["token"].(string)
	if token == "" {
		t.Fatal("owner create: response has no token")
	}
	assertStatus(t, "owner link raw", tenant.client.DoAnonymous(t, http.MethodGet, "/d/"+token+"?raw=1"), http.StatusOK)
	assertStatus(t, "owner delete", tenant.client.Delete(t, "/api/v2/share-links/"+token), http.StatusOK)
}

// Creating a link needs read access, so serving it has to need it too: otherwise
// a link outlives the access it was created with.
func TestShareLinkStopsServingWhenCreatorLosesAccess(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "share-link-creator")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-link-creator-%d", stamp))
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("link-creator-%d", stamp))
	if status, body := createFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library with member: status=%d body=%s", status, body)
	}

	newLink := func(c *testClient, path string) string {
		resp := c.PostJSON(t, "/api/v2.1/share-links/", map[string]interface{}{"repo_id": repoID, "path": path, "permissions": "preview_download"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create link for %s: status=%d body=%s", path, resp.StatusCode, responseBody(t, resp))
		}
		token, _ := responseJSON(t, resp)["token"].(string)
		return token
	}
	// The default plan allows three links per organization.
	fileToken, dirToken, ownerToken := newLink(member, "/keep.txt"), newLink(member, "/"), newLink(tenant.client, "/keep.txt")
	memberLinks := map[string]string{
		"raw file":       "/d/" + fileToken + "?raw=1",
		"raw in folder":  "/d/" + dirToken + "/files/?p=/keep.txt&raw=1",
		"download":       "/d/" + fileToken + "?dl=1",
		"file preview":   "/api/v2.1/share-links/" + fileToken + "/bootstrap/",
		"folder preview": "/api/v2.1/share-links/" + dirToken + "/files/bootstrap/?p=/keep.txt",
		"folder listing": "/api/v2.1/share-links/" + dirToken + "/dirents/",
	}
	ownerLinks := map[string]string{
		"raw file": "/d/" + ownerToken + "?raw=1",
		"download": "/d/" + ownerToken + "?dl=1",
	}
	expect := func(label string, links map[string]string, want int) {
		for name, path := range links {
			assertStatus(t, label+": "+name, member.DoAnonymous(t, http.MethodGet, path), want)
		}
	}

	expect("while shared", memberLinks, http.StatusOK)
	if status, body := deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("unshare library: status=%d body=%s", status, body)
	}
	expect("after unshare", memberLinks, http.StatusNotFound)
	expect("owner link", ownerLinks, http.StatusOK)
}

// Move and copy take library IDs in the body as well as the URL. Access to the
// URL's library must not authorize an operation on another one.
func TestMoveAndCopyCannotTargetAnotherLibraryThroughTheBody(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "body-repo-id")
	stamp := time.Now().UnixNano()
	victimID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-body-victim-%d", stamp))
	_, member := createMemberKeyClient(t, tenant, fmt.Sprintf("body-repo-%d", stamp))
	memberID := createContentFixture(t, member, fmt.Sprintf("inttest-body-member-%d", stamp))
	tokenRepoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-body-token-%d", stamp))
	repoToken := createRepoTokenClient(t, tenant.adminClient, tokenRepoID, fmt.Sprintf("body-repo-%d", stamp))

	assertStatus(t, "member opens the library", member.Get(t, "/api2/repos/"+victimID+"/dir/?p=/"), http.StatusForbidden)
	victimHead := libraryHeadCommit(t, tenant.orgID, victimID)
	for _, caller := range []struct {
		name   string
		client *testClient
		repoID string
	}{{"member", member, memberID}, {"repo token", repoToken, tokenRepoID}} {
		for _, operation := range []string{"copy", "move"} {
			path := "/api2/repos/" + caller.repoID + "/file/" + operation + "/"
			single := map[string]interface{}{"src_repo_id": victimID, "dst_repo_id": victimID, "src_path": "/keep.txt", "dst_dir": "/folder"}
			batch := map[string]interface{}{"src_repo_id": victimID, "dst_repo_id": victimID, "src_dir": "/", "filename": []string{"keep.txt", "folder"}, "dst_dir": "/folder"}
			assertStatus(t, caller.name+" "+operation, caller.client.PostJSON(t, path, single), http.StatusBadRequest)
			assertStatus(t, caller.name+" batch "+operation, caller.client.PostJSON(t, path, batch), http.StatusBadRequest)
		}
	}
	if got := libraryHeadCommit(t, tenant.orgID, victimID); got != victimHead {
		t.Errorf("another library's head moved from %s to %s", victimHead, got)
	}

	assertStatus(t, "member copy in own library", member.PostJSON(t, "/api2/repos/"+memberID+"/file/copy/", map[string]interface{}{
		"src_repo_id": memberID, "dst_repo_id": memberID, "src_path": "/keep.txt", "dst_dir": "/folder",
	}), http.StatusOK)
}
