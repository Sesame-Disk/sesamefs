//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
)

type tagFixture struct {
	repoID, repoTags, fileTags string
	tagID, fileTagID           int
}

func createTagFixture(t *testing.T, client *testClient, repoID string) tagFixture {
	t.Helper()
	fx := tagFixture{
		repoID:   repoID,
		repoTags: "/api/v2.1/repos/" + repoID + "/repo-tags/",
		fileTags: "/api/v2.1/repos/" + repoID + "/file-tags/",
	}
	post := func(path, object, id string, body map[string]interface{}) int {
		resp := client.PostJSON(t, path, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: status=%d body=%s", object, resp.StatusCode, responseBody(t, resp))
		}
		created, _ := responseJSON(t, resp)[object].(map[string]interface{})
		value, _ := created[id].(float64)
		if value == 0 {
			t.Fatalf("create %s: response has no %s: %v", object, id, created)
		}
		return int(value)
	}
	fx.tagID = post(fx.repoTags, "repo_tag", "repo_tag_id", map[string]interface{}{"name": "original", "color": "#112233"})
	fx.fileTagID = post(fx.fileTags, "file_tag", "file_tag_id", map[string]interface{}{"file_path": "/keep.txt", "repo_tag_id": fx.tagID})
	return fx
}

func (fx tagFixture) expectReads(t *testing.T, label string, client *testClient, want int) {
	t.Helper()
	for _, path := range []string{fx.repoTags, fx.fileTags + "?file_path=/keep.txt", fmt.Sprintf("/api/v2.1/repos/%s/tagged-files/%d/", fx.repoID, fx.tagID)} {
		// Both slash variants are registered separately.
		assertStatus(t, label+" GET "+path, client.Get(t, path), want)
	}
	assertStatus(t, label+" GET without slash", client.Get(t, strings.TrimSuffix(fx.repoTags, "/")), want)
}

// expectWritesRefused leaves the fixture intact when the server refuses; the
// removals run last so that every other attempt has something to act on.
func (fx tagFixture) expectWritesRefused(t *testing.T, label string, client *testClient) {
	t.Helper()
	tag := fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID)
	assertStatus(t, label+" create tag", client.PostJSON(t, fx.repoTags, map[string]string{"name": "denied"}), http.StatusForbidden)
	assertStatus(t, label+" update tag", client.PutJSON(t, tag, map[string]string{"name": "denied", "color": "#000000"}), http.StatusForbidden)
	assertStatus(t, label+" tag file", client.PostJSON(t, fx.fileTags, map[string]interface{}{"file_path": "/folder", "repo_tag_id": fx.tagID}), http.StatusForbidden)
	assertStatus(t, label+" untag file", client.Delete(t, fmt.Sprintf("%s%d/", fx.fileTags, fx.fileTagID)), http.StatusForbidden)
	assertStatus(t, label+" delete tag", client.Delete(t, tag), http.StatusForbidden)
}

func (fx tagFixture) assertIntact(t *testing.T, owner *testClient) {
	t.Helper()
	tags, _ := responseJSON(t, owner.Get(t, fx.repoTags))["repo_tags"].([]interface{})
	if len(tags) != 1 || tags[0].(map[string]interface{})["tag_name"] != "original" {
		t.Errorf("library tags changed: %v", tags)
	}
	files, _ := responseJSON(t, owner.Get(t, fmt.Sprintf("/api/v2.1/repos/%s/tagged-files/%d/", fx.repoID, fx.tagID)))["tagged_files"].([]interface{})
	if len(files) != 1 || files[0].(map[string]interface{})["filename"] != "keep.txt" {
		t.Errorf("tagged files changed: %v", files)
	}
}

func TestTagRoutesRequireLibraryAccess(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "tag-authority")
	stamp := time.Now().UnixNano()
	fx := createTagFixture(t, tenant.client, createContentFixture(t, tenant.client, fmt.Sprintf("inttest-tags-%d", stamp)))
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("tags-%d", stamp))
	readKey, _ := mintScopedKeyClient(t, newScopeKeyManager(t), mustUUID(t, tenant.orgID), mustUUID(t, tenant.userID),
		fmt.Sprintf("tags-read-%d", stamp), apikeys.ScopeRead)
	readToken := createRepoTokenWithPermission(t, tenant.adminClient, fx.repoID, fmt.Sprintf("tags-r-%d", stamp), "r")
	otherRepoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-tags-other-%d", stamp))
	otherToken := createRepoTokenWithPermission(t, tenant.adminClient, otherRepoID, fmt.Sprintf("tags-other-%d", stamp), "rw")

	for _, outsider := range []scopeTestCredential{
		{"another organization", userClient},
		{"member without access", member},
		{"repo token for another library", otherToken},
	} {
		fx.expectReads(t, outsider.name, outsider.client, http.StatusForbidden)
		fx.expectWritesRefused(t, outsider.name, outsider.client)
	}

	if status, body := createFileShareViaAPI(t, tenant.adminClient, fx.repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library read-only: status=%d body=%s", status, body)
	}
	for _, reader := range []scopeTestCredential{
		{"read-only member", member},
		{"owner's read key", readKey},
		{"read-only repo token", readToken},
	} {
		fx.expectReads(t, reader.name, reader.client, http.StatusOK)
		fx.expectWritesRefused(t, reader.name, reader.client)
	}
	fx.assertIntact(t, tenant.client)

	if status, body := updateFileShareViaAPI(t, tenant.adminClient, fx.repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library read-write: status=%d body=%s", status, body)
	}
	assertStatus(t, "write member update", member.PutJSON(t, fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID), map[string]string{"name": "renamed", "color": "#445566"}), http.StatusOK)
	assertStatus(t, "write member untag", member.Delete(t, fmt.Sprintf("%s%d/", fx.fileTags, fx.fileTagID)), http.StatusOK)
	assertStatus(t, "owner delete tag", tenant.client.Delete(t, fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID)), http.StatusOK)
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
