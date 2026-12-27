//go:build integration

package integration

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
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

// visitPublicLink fetches a public link as an anonymous visitor. The whole suite
// shares one per-address rate limit on these routes, so it waits out a 429.
func visitPublicLink(t *testing.T, path string) *http.Response {
	t.Helper()
	return waitForRateLimit(func() *http.Response { return adminClient.DoAnonymous(t, http.MethodGet, path) })
}

// waitForRateLimit repeats a request while the server answers 429. Tests share the limits
// of public links and ZIPs because all of them come from one address.
func waitForRateLimit(request func() *http.Response) *http.Response {
	for attempt := 0; ; attempt++ {
		resp := request()
		if resp.StatusCode != http.StatusTooManyRequests || attempt == 20 {
			return resp
		}
		resp.Body.Close()
		time.Sleep(time.Second)
	}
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
			assertStatus(t, label+": "+name, visitPublicLink(t, path), want)
		}
	}

	expect("while shared", memberLinks, http.StatusOK)
	if status, body := deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("unshare library: status=%d body=%s", status, body)
	}
	expect("after unshare", memberLinks, http.StatusNotFound)
	expect("owner link", ownerLinks, http.StatusOK)

	// A preview-only member may not hand out external links, so links they made
	// with wider access stop serving too.
	status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, "link-preview", `{"preview":true}`)
	if status != http.StatusOK {
		t.Fatalf("create custom permission: status=%d body=%s", status, body)
	}
	if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, memberEmail, permID); status != http.StatusOK {
		t.Fatalf("share with custom permission: status=%d body=%s", status, body)
	}
	expect("preview-only creator", memberLinks, http.StatusNotFound)

	// Losing only the external-link option is enough.
	for name, want := range map[string]int{
		`{"upload":true,"download":true,"download_external_link":true}`:  http.StatusOK,
		`{"upload":true,"download":true,"download_external_link":false}`: http.StatusNotFound,
	} {
		if status, body := deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail); status != http.StatusOK {
			t.Fatalf("unshare library: status=%d body=%s", status, body)
		}
		status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, "link-external", name)
		if status != http.StatusOK {
			t.Fatalf("create custom permission: status=%d body=%s", status, body)
		}
		if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, memberEmail, permID); status != http.StatusOK {
			t.Fatalf("share with custom permission: status=%d body=%s", status, body)
		}
		expect(name, memberLinks, want)
	}
}

func TestUploadLinkTokenDoesNotServeContent(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "upload-link-reads")
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-upload-link-%d", time.Now().UnixNano()))
	resp := tenant.client.PostJSON(t, "/api/v2.1/upload-links/", map[string]interface{}{"repo_id": repoID, "path": "/"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create upload link: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	token, _ := responseJSON(t, resp)["token"].(string)
	for name, path := range map[string]string{
		"raw":            "/d/" + token + "/files/?p=/keep.txt&raw=1",
		"download":       "/d/" + token + "/files/?p=/keep.txt&dl=1",
		"folder preview": "/api/v2.1/share-links/" + token + "/bootstrap/",
		"folder listing": "/api/v2.1/share-links/" + token + "/dirents/",
		"zip":            "/api/v2.1/share-link-zip-task/?share_link_token=" + token,
	} {
		assertStatus(t, name, visitPublicLink(t, path), http.StatusNotFound)
	}
	assertStatus(t, "upload page", visitPublicLink(t, "/api/v2.1/upload-links/"+token+"/bootstrap/"), http.StatusOK)
}

func newPublicLink(t *testing.T, c *testClient, route, repoID string, permissions interface{}) string {
	t.Helper()
	resp := c.PostJSON(t, "/api/v2.1/"+route+"/", map[string]interface{}{"repo_id": repoID, "path": "/", "permissions": permissions})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create %s: status=%d body=%s", route, resp.StatusCode, responseBody(t, resp))
	}
	token, _ := responseJSON(t, resp)["token"].(string)
	if token == "" {
		t.Fatalf("create %s: response has no token", route)
	}
	return token
}

// Share, upload and internal links share one table. Only an upload link may hand
// out an upload URL: the visitor would write as the link's creator.
func TestOnlyUploadLinksAcceptUploads(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "link-uploads")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-link-uploads-%d", stamp))
	readClient, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("link-uploads-%d", stamp), apikeys.ScopeRead)

	smart, _ := responseJSON(t, readClient.Get(t, "/api/v2.1/smart-link/?repo_id="+repoID+"&path=/&is_dir=true"))["smart_link"].(string)
	if smart == "" {
		t.Fatal("no smart link")
	}
	for name, token := range map[string]string{
		"smart link":           smart[strings.LastIndex(smart, "/")+1:],
		"read-only share link": newPublicLink(t, tenant.client, "share-links", repoID, "preview_download"),
	} {
		assertStatus(t, name+" upload URL", visitPublicLink(t, "/api/v2.1/upload-links/"+token+"/upload/"), http.StatusNotFound)
		assertStatus(t, name+" upload page", visitPublicLink(t, "/api/v2.1/upload-links/"+token+"/bootstrap/"), http.StatusNotFound)
	}

	token := newPublicLink(t, tenant.client, "upload-links", repoID, nil)
	resp := visitPublicLink(t, "/api/v2.1/upload-links/"+token+"/upload/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload link: status=%d body=%s", resp.StatusCode, responseBody(t, resp))
	}
	link, _ := responseJSON(t, resp)["upload_link"].(string)
	if !strings.Contains(link, "/seafhttp/upload-api/") {
		t.Errorf("upload link returned %q", link)
	}
}

// A link that accepts uploads is a write credential for whoever holds its token.
func TestLimitedCredentialsCannotListWritableLinks(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "link-listing")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-link-listing-%d", stamp))
	readClient, rawKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("link-listing-%d", stamp), apikeys.ScopeRead)
	limited := map[string]*testClient{
		"read key":     readClient,
		"read session": derivedClientFor(t, tenant.email, rawKey),
		"r repo token": createRepoTokenWithPermission(t, tenant.adminClient, repoID, fmt.Sprintf("link-listing-%d", stamp), "r"),
	}

	uploadToken := newPublicLink(t, tenant.adminClient, "upload-links", repoID, nil)
	readable := newPublicLink(t, tenant.adminClient, "share-links", repoID, "preview_download")
	writable := newPublicLink(t, tenant.adminClient, "share-links", repoID, `{"can_edit":false,"can_download":true,"can_upload":true}`)

	uploadLists := []string{"/api/v2.1/upload-links/", "/api/v2.1/repos/" + repoID + "/upload-links/"}
	shareLists := []string{"/api/v2.1/share-links/", "/api/v2.1/repos/" + repoID + "/share-links/", "/api/v2/share-links"}
	for name, c := range limited {
		for _, path := range uploadLists {
			assertStatus(t, name+" "+path, c.Get(t, path), http.StatusForbidden)
		}
		for _, path := range shareLists {
			body := responseBody(t, c.Get(t, path))
			if strings.Contains(body, writable) {
				t.Errorf("%s: %s returned a link that accepts uploads", name, path)
			}
			if !strings.Contains(body, readable) {
				t.Errorf("%s: %s omitted a read-only link: %s", name, path, body)
			}
		}
	}
	for _, path := range uploadLists {
		if !strings.Contains(responseBody(t, tenant.adminClient.Get(t, path)), uploadToken) {
			t.Errorf("full credential: %s omitted the upload link", path)
		}
	}
	for _, path := range shareLists {
		if !strings.Contains(responseBody(t, tenant.adminClient.Get(t, path)), writable) {
			t.Errorf("full credential: %s omitted the link that accepts uploads", path)
		}
	}
}

// The token runs as the user who generated it, who can read the other library.
func TestRepoAPITokenReadsOnlyItsOwnLibrary(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "repo-token-reads")
	stamp := time.Now().UnixNano()
	ownID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-token-reads-own-%d", stamp))
	otherID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-token-reads-other-%d", stamp))
	for _, repoID := range []string{ownID, otherID} {
		uploadTestFile(t, tenant.client, repoID, "/", "report.docx", "office fixture")
	}
	reads := map[string]func(c *testClient, repoID string) *http.Response{
		"download link": func(c *testClient, repoID string) *http.Response {
			return c.Get(t, "/api2/repos/"+repoID+"/file/download-link?p=/keep.txt")
		},
		"zip": func(c *testClient, repoID string) *http.Response {
			return c.PostForm(t, "/api/v2.1/repos/"+repoID+"/zip-task/", url.Values{})
		},
		"OnlyOffice config": func(c *testClient, repoID string) *http.Response {
			return c.Get(t, "/api/v2.1/repos/"+repoID+"/onlyoffice/?p=/report.docx")
		},
		"list directory": func(c *testClient, repoID string) *http.Response {
			return c.Get(t, "/api2/repos/"+repoID+"/dir/?p=/")
		},
	}
	for _, permission := range []string{"r", "rw"} {
		token := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("reads-%s-%d", permission, stamp), permission)
		for name, read := range reads {
			assertStatus(t, permission+" token, own library: "+name, read(token, ownID), http.StatusOK)
			assertStatus(t, permission+" token, other library: "+name, read(token, otherID), http.StatusForbidden)
		}
	}
}

// Listings are not tied to one library, and a public link opens its library to
// whoever holds the token.
func TestRepoAPITokenListsOnlyItsOwnLinks(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "repo-token-links")
	stamp := time.Now().UnixNano()
	ownID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-token-links-own-%d", stamp))
	otherID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-token-links-other-%d", stamp))
	// A repo token lists the links of the user who generated it.
	own := newPublicLink(t, tenant.adminClient, "share-links", ownID, "preview_download")
	other := newPublicLink(t, tenant.adminClient, "share-links", otherID, "preview_download")
	paths := []string{"/api/v2.1/share-links/", "/api/v2.1/multi-share-links/", "/api/v2/share-links"}

	for _, permission := range []string{"r", "rw"} {
		token := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("links-%s-%d", permission, stamp), permission)
		for _, path := range paths {
			body := responseBody(t, token.Get(t, path))
			if strings.Contains(body, other) {
				t.Errorf("%s token: %s returned another library's link", permission, path)
			}
			if !strings.Contains(body, own) {
				t.Errorf("%s token: %s omitted its own library's link: %s", permission, path, body)
			}
		}
	}
	for _, path := range paths {
		if body := responseBody(t, tenant.adminClient.Get(t, path)); !strings.Contains(body, own) || !strings.Contains(body, other) {
			t.Errorf("API key: %s omitted one of the user's links", path)
		}
	}
}

// A web upload session belongs to the user, so a read key of that user could
// stage blocks in one that a full credential had opened.
func TestReadAPIKeyCannotStageBlocks(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "read-key-blocks")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-read-key-blocks-%d", stamp))
	readClient, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("read-key-blocks-%d", stamp), apikeys.ScopeRead)
	data := []byte(fmt.Sprintf("staged block %d", stamp))
	session := webCreateBlockSession(t, tenant.client, repoID, "/", int64(len(data)))
	assertStatus(t, "full credential", webUploadBlock(t, tenant.client, session, data), http.StatusCreated)
	// The session's permission is now cached; the credential check must not be.
	assertStatus(t, "read key", webUploadBlock(t, readClient, session, data), http.StatusForbidden)
}

func TestReadOnlyMemberCannotCopyWithinLibrary(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "member-copy")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-member-copy-%d", stamp))
	email, member := createMemberKeyClient(t, tenant, fmt.Sprintf("member-copy-%d", stamp))
	ownID := createContentFixture(t, member, fmt.Sprintf("inttest-member-copy-own-%d", stamp))
	if status, body := createFileShareViaAPI(t, tenant.adminClient, repoID, email); status != http.StatusOK {
		t.Fatalf("share library: status=%d body=%s", status, body)
	}
	head := libraryHeadCommit(t, tenant.orgID, repoID)
	copyTo := func(route, dstRepoID, name string) *http.Response {
		return member.PostJSON(t, "/api/v2.1/repos/"+route+"/", map[string]interface{}{
			"src_repo_id": repoID, "src_parent_dir": "/", "src_dirents": []string{name},
			"dst_repo_id": dstRepoID, "dst_parent_dir": "/folder", "conflict_policy": "autorename",
		})
	}
	assertStatus(t, "copy within", copyTo("sync-batch-copy-item", repoID, "keep.txt"), http.StatusForbidden)
	assertStatus(t, "async copy within", copyTo("async-batch-copy-item", repoID, "keep.txt"), http.StatusForbidden)
	if got := libraryHeadCommit(t, tenant.orgID, repoID); got != head {
		t.Errorf("read-only member moved the head from %s to %s", head, got)
	}
	assertStatus(t, "copy to own library", copyTo("sync-batch-copy-item", ownID, "keep.txt"), http.StatusOK)
}

// syncPublishStatus publishes a commit that points at root through the sync
// protocol and returns the status of the step that ended it.
func syncPublishStatus(t *testing.T, c *testClient, repoID, parent, root string) int {
	t.Helper()
	sum := sha1.Sum([]byte(fmt.Sprintf("%s-%d", repoID, time.Now().UnixNano())))
	commitID := hex.EncodeToString(sum[:])
	body, err := json.Marshal(map[string]interface{}{
		"commit_id": commitID, "root_id": root, "parent_id": parent, "repo_id": repoID, "creator_name": "test",
		"creator": strings.Repeat("0", 40), "description": "test", "ctime": time.Now().Unix(), "version": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp := c.Do(t, http.MethodPut, "/seafhttp/repo/"+repoID+"/commit/"+commitID, bytes.NewBuffer(body))
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		resp = c.Do(t, http.MethodPut, "/seafhttp/repo/"+repoID+"/commit/HEAD?head="+commitID, nil)
		resp.Body.Close()
	}
	return resp.StatusCode
}

// The sync protocol writes content too, with a session or with a token that a
// REST route minted earlier. Both must keep the credential's limits.
func TestSyncProtocolKeepsCredentialLimits(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "sync-scope")
	stamp := time.Now().UnixNano()
	ownID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-sync-scope-%d", stamp))
	otherID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-sync-scope-other-%d", stamp))
	var emptyRoot string
	if err := shareProjectionDBForTest(t).Session().Query(`SELECT root_fs_id FROM commits WHERE library_id = ? AND commit_id = ?`,
		ownID, libraryHeadCommit(t, tenant.orgID, ownID)).Scan(&emptyRoot); err != nil {
		t.Fatalf("read root: %v", err)
	}
	uploadTestFile(t, tenant.client, ownID, "/", "keep.txt", "sync scope")
	uploadTestFile(t, tenant.client, ownID, "/", "report.docx", "office fixture")
	head := libraryHeadCommit(t, tenant.orgID, ownID)

	readKey, rawKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID), fmt.Sprintf("sync-scope-%d", stamp), apikeys.ScopeRead)
	derived := derivedClientFor(t, tenant.email, rawKey)
	reader := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("sync-r-%d", stamp), "r")
	writer := createRepoTokenWithPermission(t, tenant.adminClient, ownID, fmt.Sprintf("sync-rw-%d", stamp), "rw")

	// The file viewer authenticates sessions separately and embeds the editor.
	page := responseBody(t, derived.Get(t, "/lib/"+ownID+"/file/report.docx"))
	if match := regexp.MustCompile(`"mode":\s*"([a-z]+)"`).FindStringSubmatch(page); match == nil || match[1] != "view" {
		t.Errorf("viewer editor mode = %v, want view", match)
	}

	fromInfo := func(c *testClient, path, wantPerm string) *testClient {
		t.Helper()
		resp := c.Get(t, path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, resp.StatusCode, responseBody(t, resp))
		}
		info := responseJSON(t, resp)
		if info["permission"] != wantPerm {
			t.Errorf("%s permission = %v, want %s", path, info["permission"], wantPerm)
		}
		token, _ := info["token"].(string)
		return newTestClient(baseURL, token)
	}
	repoTokens := func(c *testClient) map[string]interface{} {
		return responseJSON(t, c.Get(t, "/api2/repo-tokens?repos="+ownID+","+otherID))
	}
	fromTokens := func(c *testClient) *testClient {
		token, _ := repoTokens(c)[ownID].(string)
		return newTestClient(baseURL, token)
	}
	restInfo, syncInfo := "/api2/repos/"+ownID+"/download-info/", "/seafhttp/repo/"+ownID+"/download-info"
	for name, c := range map[string]*testClient{
		"read session":                    derived,
		"token from read key":             fromInfo(readKey, restInfo, "r"),
		"token from read session":         fromInfo(derived, syncInfo, "r"),
		"token renewed from a read token": fromInfo(fromInfo(derived, syncInfo, "r"), syncInfo, "r"),
		"repo-tokens from read key":       fromTokens(readKey),
		"token from r repo token":         fromInfo(reader, restInfo, "r"),
	} {
		if status := syncPublishStatus(t, c, ownID, head, emptyRoot); status != http.StatusForbidden {
			t.Errorf("%s: publish status = %d, want 403", name, status)
		}
		assertStatus(t, name+" reads head", c.Get(t, "/seafhttp/repo/"+ownID+"/commit/HEAD"), http.StatusOK)
	}
	if got := libraryHeadCommit(t, tenant.orgID, ownID); got != head {
		t.Errorf("library head moved from %s to %s by refused syncs", head, got)
	}

	assertStatus(t, "repo token on another library", writer.Get(t, "/api2/repos/"+otherID+"/download-info/"), http.StatusForbidden)
	if tokens := repoTokens(writer); tokens[otherID] != nil || tokens[ownID] == nil {
		t.Errorf("repo-tokens for a repo token covered other=%t own=%t, want only its own library", tokens[otherID] != nil, tokens[ownID] != nil)
	}

	if status := syncPublishStatus(t, fromInfo(writer, restInfo, "rw"), ownID, head, emptyRoot); status != http.StatusOK {
		t.Errorf("rw repo token publish status = %d, want 200", status)
	}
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

// The plan's link limit also answers 403, so the reason has to be checked.
func assertForbiddenBecause(t *testing.T, label string, resp *http.Response, reason string) {
	t.Helper()
	body := responseBody(t, resp)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, reason) {
		t.Errorf("%s: status=%d body=%s, want 403 because %q", label, resp.StatusCode, body, reason)
	}
}

func TestShareLinkMutationsRequireReadWriteScope(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "share-link-scope")
	stamp := time.Now().UnixNano()
	repoID := createContentFixture(t, tenant.client, fmt.Sprintf("inttest-share-scope-%d", stamp))
	readKey, rawKey := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("share-scope-read-%d", stamp), apikeys.ScopeRead)
	repoToken := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("share-scope-%d", stamp))
	_, token, body := createShareLinkViaAPI(t, tenant.client, repoID)
	if token == "" {
		t.Fatalf("read-write key create: %s", body)
	}

	link := map[string]interface{}{"repo_id": repoID, "path": "/keep.txt", "permissions": "preview_download"}
	writable := map[string]interface{}{"repo_id": repoID, "path": "/", "permissions": `{"can_edit":false,"can_download":true,"can_upload":true}`}
	batch := map[string]interface{}{"RepoID": repoID, "Path": "/keep.txt", "Number": 2}
	const scopeReason, tokenReason = "insufficient api key scope", "repo API tokens cannot manage links"
	for _, cred := range []struct {
		name   string
		client *testClient
		reason string
	}{
		{"read key", readKey, scopeReason},
		{"derived session", derivedClientFor(t, tenant.email, rawKey), scopeReason},
		{"repo token", repoToken, tokenReason},
	} {
		for _, prefix := range []string{"/api/v2.1/share-links/", "/api/v2.1/multi-share-links/"} {
			label := cred.name + " " + prefix
			assertForbiddenBecause(t, label+" create", cred.client.PostJSON(t, prefix, link), cred.reason)
			assertForbiddenBecause(t, label+" create accepting uploads", cred.client.PostJSON(t, prefix, writable), cred.reason)
			assertStatus(t, label+" update", cred.client.PutJSON(t, prefix+token+"/", map[string]string{"permissions": "preview_only"}), http.StatusForbidden)
			assertStatus(t, label+" delete", cred.client.Delete(t, prefix+token+"/"), http.StatusForbidden)
		}
		assertForbiddenBecause(t, cred.name+" batch create", cred.client.PostJSON(t, "/api/v2.1/multi-share-links/batch/", batch), cred.reason)
		assertStatus(t, cred.name+" batch delete", cred.client.DeleteJSON(t, "/api/v2.1/share-links/", map[string][]string{"tokens": {token}}), http.StatusForbidden)
		assertStatus(t, cred.name+" legacy delete", cred.client.Delete(t, "/api/v2/share-links/"+token), http.StatusForbidden)
	}
	if got := countLibraryLinks(t, tenant.orgID, repoID); got != 1 {
		t.Errorf("library has %d share links after refused mutations, want 1", got)
	}
	assertStatus(t, "read key list", readKey.Get(t, "/api/v2.1/share-links/?repo_id="+repoID), http.StatusOK)

	// Preview-only access may not hand out external links, in batches either.
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("share-scope-%d", stamp))
	status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, "batch-preview", `{"preview":true}`)
	if status != http.StatusOK {
		t.Fatalf("create custom permission: status=%d body=%s", status, body)
	}
	if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, memberEmail, permID); status != http.StatusOK {
		t.Fatalf("share with custom permission: status=%d body=%s", status, body)
	}
	assertForbiddenBecause(t, "preview-only batch create", member.PostJSON(t, "/api/v2.1/multi-share-links/batch/", batch), "not allowed by your permission")

	assertStatus(t, "read-write key batch create", tenant.client.PostJSON(t, "/api/v2.1/multi-share-links/batch/", batch), http.StatusOK)
	assertStatus(t, "read-write key update", tenant.client.PutJSON(t, "/api/v2.1/share-links/"+token+"/", map[string]string{"permissions": "preview_only"}), http.StatusOK)
	assertStatus(t, "read-write key delete", tenant.client.Delete(t, "/api/v2.1/share-links/"+token+"/"), http.StatusOK)
}
