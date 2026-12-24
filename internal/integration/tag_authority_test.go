//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"net/url"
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
func (fx tagFixture) expectWritesRefused(t *testing.T, label string, client *testClient, want int) {
	t.Helper()
	tag := fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID)
	assertStatus(t, label+" create tag", client.PostJSON(t, fx.repoTags, map[string]string{"name": "denied"}), want)
	assertStatus(t, label+" update tag", client.PutJSON(t, tag, map[string]string{"name": "denied", "color": "#000000"}), want)
	assertStatus(t, label+" tag file", client.PostJSON(t, fx.fileTags, map[string]interface{}{"file_path": "/folder", "repo_tag_id": fx.tagID}), want)
	assertStatus(t, label+" untag file", client.Delete(t, fmt.Sprintf("%s%d/", fx.fileTags, fx.fileTagID)), want)
	assertStatus(t, label+" delete tag", client.Delete(t, tag), want)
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

// expectCanModifyTags checks the flag that the web UI uses to offer tag changes.
func (fx tagFixture) expectCanModifyTags(t *testing.T, label string, client *testClient, want bool) {
	t.Helper()
	for _, path := range []string{"/api/v2.1/repos/" + fx.repoID + "/dir/?p=/", "/api2/repos/" + fx.repoID + "/file/detail/?p=/keep.txt"} {
		resp := client.Get(t, path)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s GET %s: status=%d body=%s", label, path, resp.StatusCode, responseBody(t, resp))
			continue
		}
		if got := responseJSON(t, resp)["can_modify_tags"]; got != want {
			t.Errorf("%s GET %s: can_modify_tags=%v, want %t", label, path, got, want)
		}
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
		{"member without access", member},
		{"repo token for another library", otherToken},
	} {
		fx.expectReads(t, outsider.name, outsider.client, http.StatusForbidden)
		fx.expectWritesRefused(t, outsider.name, outsider.client, http.StatusForbidden)
	}
	// Another organization's library must look like one that does not exist.
	missing := fx
	missing.repoID = "00000000-0000-4000-8000-000000000346"
	missing.repoTags = "/api/v2.1/repos/" + missing.repoID + "/repo-tags/"
	missing.fileTags = "/api/v2.1/repos/" + missing.repoID + "/file-tags/"
	for _, target := range []tagFixture{fx, missing} {
		label := "another organization " + target.repoID
		target.expectReads(t, label, userClient, http.StatusNotFound)
		target.expectWritesRefused(t, label, userClient, http.StatusNotFound)
	}

	// Upload and download without "modify" can see tags, not change them.
	customEmail, customMember := createMemberKeyClient(t, tenant, fmt.Sprintf("tags-custom-%d", stamp))
	status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, fx.repoID, "tags-updown", `{"upload":true,"download":true}`)
	if status != http.StatusOK {
		t.Fatalf("create custom permission: status=%d body=%s", status, body)
	}
	if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, fx.repoID, customEmail, permID); status != http.StatusOK {
		t.Fatalf("share with custom permission: status=%d body=%s", status, body)
	}
	fx.expectReads(t, "custom permission", customMember, http.StatusOK)
	fx.expectWritesRefused(t, "custom permission", customMember, http.StatusForbidden)
	fx.expectCanModifyTags(t, "custom permission", customMember, false)

	if status, body := createFileShareViaAPI(t, tenant.adminClient, fx.repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library read-only: status=%d body=%s", status, body)
	}
	for _, reader := range []scopeTestCredential{
		{"read-only member", member},
		{"owner's read key", readKey},
		{"read-only repo token", readToken},
	} {
		fx.expectReads(t, reader.name, reader.client, http.StatusOK)
		fx.expectWritesRefused(t, reader.name, reader.client, http.StatusForbidden)
		fx.expectCanModifyTags(t, reader.name, reader.client, false)
	}
	fx.assertIntact(t, tenant.client)

	// A group share adds "modify" to the member's own custom permission.
	updateAdminOrganization(t, tenant.orgID, map[string]interface{}{"plan": "pro", "quota_policy": "soft"})
	groupID := createGroupForRegressionTest(t, tenant.adminClient, fmt.Sprintf("tags-group-%d", stamp))
	assertStatus(t, "add group member", tenant.adminClient.PostForm(t, "/api/v2.1/groups/"+groupID+"/members/", url.Values{"email": {customEmail}}), http.StatusOK)
	assertStatus(t, "share with group", tenant.adminClient.PutJSON(t, "/api2/repos/"+fx.repoID+"/dir/shared_items/?p=/", map[string]interface{}{
		"share_type": "group", "group_id": []string{groupID}, "permission": "cloud-edit",
	}), http.StatusOK)
	fx.expectCanModifyTags(t, "custom permission plus group", customMember, true)
	assertStatus(t, "custom permission plus group update", customMember.PutJSON(t, fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID), map[string]string{"name": "grouped", "color": "#112233"}), http.StatusOK)

	if status, body := updateFileShareViaAPI(t, tenant.adminClient, fx.repoID, memberEmail); status != http.StatusOK {
		t.Fatalf("share library read-write: status=%d body=%s", status, body)
	}
	fx.expectCanModifyTags(t, "write member", member, true)
	fx.expectCanModifyTags(t, "owner", tenant.client, true)
	assertStatus(t, "write member update", member.PutJSON(t, fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID), map[string]string{"name": "renamed", "color": "#445566"}), http.StatusOK)
	assertStatus(t, "write member untag", member.Delete(t, fmt.Sprintf("%s%d/", fx.fileTags, fx.fileTagID)), http.StatusOK)
	assertStatus(t, "owner delete tag", tenant.client.Delete(t, fmt.Sprintf("%s%d/", fx.repoTags, fx.tagID)), http.StatusOK)
}
