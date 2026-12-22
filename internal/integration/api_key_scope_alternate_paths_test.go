//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func shareLinkType(t *testing.T, token string) (string, bool) {
	t.Helper()
	var linkType string
	err := shareProjectionDBForTest(t).Session().Query(
		`SELECT link_type FROM share_links WHERE link_token = ?`, token,
	).Scan(&linkType)
	if errors.Is(err, gocql.ErrNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read share_links link_type for %s: %v", token, err)
	}
	return linkType, true
}

func createShareLinkViaAPI(t *testing.T, client *testClient, repoID string) (int, string, string) {
	t.Helper()
	expiry := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	resp := client.PostJSON(t, "/api/v2.1/share-links/", map[string]interface{}{
		"repo_id":         repoID,
		"path":            "/",
		"permissions":     "preview_download",
		"expiration_time": expiry.Format(time.RFC3339),
	})
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "", responseBody(t, resp)
	}
	payload := responseJSON(t, resp)
	token, _ := payload["token"].(string)
	return resp.StatusCode, token, ""
}

func TestAPIKeyScopeUploadLinkAlternatePathsCannotMutate(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-alt-upload")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-alt-upload-%d", stamp))

	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	orgUUID, err := gocql.ParseUUID(tenant.orgID)
	if err != nil {
		t.Fatalf("parse org uuid: %v", err)
	}
	userUUID, err := gocql.ParseUUID(tenant.userID)
	if err != nil {
		t.Fatalf("parse user uuid: %v", err)
	}
	readClient, _ := mintScopedKeyClient(t, mgr, orgUUID, userUUID, fmt.Sprintf("api-scope-alt-read-%d", stamp), apikeys.ScopeRead)

	status, uploadToken, body := createUploadLinkViaAPI(t, tenant.adminClient, repoID)
	if status != http.StatusOK || uploadToken == "" {
		t.Fatalf("create fixture upload link: status=%d body=%s", status, body)
	}
	t.Cleanup(func() {
		if uploadToken != "" {
			status, body := deleteUploadLinkViaAPI(t, tenant.adminClient, uploadToken)
			if status != http.StatusOK && status != http.StatusNotFound {
				t.Errorf("cleanup fixture upload link: status=%d body=%s", status, body)
			}
		}
	})

	expiry := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	credentialClients := []scopeTestCredential{
		{name: "read api key", client: readClient},
		{name: "read-write api key", client: tenant.client},
		{name: "admin api key", client: tenant.adminClient},
	}
	for _, tc := range credentialClients {
		t.Run("alternate-routes/"+tc.name, func(t *testing.T) {
			if tc.client == readClient {
				// Refused by scope, before the link type is looked at.
				assertStatus(t, "read key update", tc.client.PutJSON(t, "/api/v2.1/share-links/"+uploadToken+"/", map[string]string{"permissions": "preview_download"}), http.StatusForbidden)
				assertStatus(t, "read key delete", tc.client.Delete(t, "/api/v2.1/share-links/"+uploadToken+"/"), http.StatusForbidden)
				assertStatus(t, "read key batch delete", tc.client.DeleteJSON(t, "/api/v2.1/share-links/", map[string][]string{"tokens": {uploadToken}}), http.StatusForbidden)
				assertStatus(t, "read key legacy delete", tc.client.Delete(t, "/api/v2/share-links/"+uploadToken), http.StatusForbidden)
				assertUploadLinkSurvives(t, "read key alternate routes", uploadToken)
				return
			}
			resp := tc.client.PutJSON(t, "/api/v2.1/share-links/"+uploadToken+"/", map[string]interface{}{
				"permissions":     "preview_download",
				"expiration_time": expiry,
			})
			if resp.StatusCode != http.StatusNotFound {
				body := responseBody(t, resp)
				t.Errorf("update share-link route on upload token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusNotFound, body)
			} else {
				resp.Body.Close()
			}
			if linkType, ok := shareLinkType(t, uploadToken); !ok || linkType != "upload" {
				t.Errorf("after update share-link route: link_type=%q found=%v, want upload", linkType, ok)
			}

			resp = tc.client.Delete(t, "/api/v2.1/share-links/"+uploadToken+"/")
			if resp.StatusCode != http.StatusNotFound {
				body := responseBody(t, resp)
				t.Errorf("delete share-link route on upload token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusNotFound, body)
			} else {
				resp.Body.Close()
			}
			if linkType, ok := shareLinkType(t, uploadToken); !ok || linkType != "upload" {
				t.Errorf("after delete share-link route: link_type=%q found=%v, want upload", linkType, ok)
			}

			resp = tc.client.DeleteJSON(t, "/api/v2.1/share-links/", map[string]interface{}{
				"tokens": []string{uploadToken},
			})
			if resp.StatusCode != http.StatusOK {
				body := responseBody(t, resp)
				t.Errorf("batch delete share-links on upload token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusOK, body)
			} else {
				var payload map[string]interface{}
				decodeJSON(t, resp, &payload)
				if success, _ := payload["success"].([]interface{}); len(success) != 0 {
					t.Errorf("batch delete share-links reported success for upload token: %v", payload)
				}
				failed, _ := payload["failed"].([]interface{})
				if len(failed) != 1 {
					t.Errorf("batch delete share-links failed entries = %v, want one rejection for upload token", payload)
				}
			}
			if linkType, ok := shareLinkType(t, uploadToken); !ok || linkType != "upload" {
				t.Errorf("after batch delete share-links: link_type=%q found=%v, want upload", linkType, ok)
			}

			resp = tc.client.Delete(t, "/api/v2/share-links/"+uploadToken)
			if resp.StatusCode != http.StatusNotFound {
				body := responseBody(t, resp)
				t.Errorf("legacy share-link delete on upload token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusNotFound, body)
			} else {
				resp.Body.Close()
			}
			if linkType, ok := shareLinkType(t, uploadToken); !ok || linkType != "upload" {
				t.Errorf("after legacy share-link delete: link_type=%q found=%v, want upload", linkType, ok)
			}
		})
	}

	// The upload-link route must also reject a real share-link token.
	shareStatus, shareToken, shareBody := createShareLinkViaAPI(t, tenant.adminClient, repoID)
	if shareStatus != http.StatusOK || shareToken == "" {
		t.Fatalf("create fixture share link: status=%d body=%s", shareStatus, shareBody)
	}
	t.Cleanup(func() {
		if shareToken != "" {
			resp := tenant.adminClient.Delete(t, "/api/v2.1/share-links/"+shareToken+"/")
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
				body := responseBody(t, resp)
				t.Errorf("cleanup fixture share link: status=%d body=%s", resp.StatusCode, body)
			} else {
				resp.Body.Close()
			}
		}
	})

	resp := tenant.adminClient.PutJSON(t, "/api/v2.1/upload-links/"+shareToken+"/", map[string]string{"password": "cross-type"})
	if resp.StatusCode != http.StatusNotFound {
		body := responseBody(t, resp)
		t.Errorf("update upload-link route on share token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusNotFound, body)
	} else {
		resp.Body.Close()
	}
	resp = tenant.adminClient.Delete(t, "/api/v2.1/upload-links/"+shareToken+"/")
	if resp.StatusCode != http.StatusNotFound {
		body := responseBody(t, resp)
		t.Errorf("delete upload-link route on share token: status=%d, want %d (body: %s)", resp.StatusCode, http.StatusNotFound, body)
	} else {
		resp.Body.Close()
	}
	if linkType, ok := shareLinkType(t, shareToken); !ok || linkType != "share" {
		t.Errorf("after upload-link route attempts on share token: link_type=%q found=%v, want share", linkType, ok)
	}

	// The admin credential can still perform the intended upload-link update/delete.
	status, updateBody := updateUploadLinkViaAPI(t, tenant.adminClient, uploadToken)
	if status != http.StatusOK {
		t.Fatalf("admin update fixture upload link: status=%d body=%s", status, updateBody)
	}
	status, deleteBody := deleteUploadLinkViaAPI(t, tenant.adminClient, uploadToken)
	if status != http.StatusOK {
		t.Fatalf("admin delete fixture upload link: status=%d body=%s", status, deleteBody)
	}
	uploadToken = ""
}

func createCustomSharePermissionViaAPI(t *testing.T, client *testClient, repoID, name, permissionJSON string) (int, string, string) {
	t.Helper()
	resp := client.PostJSON(t, "/api/v2.1/repos/"+repoID+"/custom-share-permissions/", map[string]interface{}{
		"permission_name": name,
		"description":     "api-scope-test",
		"permission":      permissionJSON,
	})
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "", responseBody(t, resp)
	}
	payload := responseJSON(t, resp)
	permission, _ := payload["permission"].(map[string]interface{})
	id, _ := permission["id"].(string)
	return resp.StatusCode, id, ""
}

func updateCustomSharePermissionViaAPI(t *testing.T, client *testClient, repoID, permID, name, permissionJSON string) (int, string) {
	t.Helper()
	resp := client.PutJSON(t, "/api/v2.1/repos/"+repoID+"/custom-share-permissions/"+permID+"/", map[string]interface{}{
		"permission_name": name,
		"description":     "api-scope-test-updated",
		"permission":      permissionJSON,
	})
	return resp.StatusCode, responseBody(t, resp)
}

func deleteCustomSharePermissionViaAPI(t *testing.T, client *testClient, repoID, permID string) (int, string) {
	t.Helper()
	resp := client.Delete(t, "/api/v2.1/repos/"+repoID+"/custom-share-permissions/"+permID+"/")
	return resp.StatusCode, responseBody(t, resp)
}

func TestAPIKeyScopeCustomSharePermissionMutations(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-custom-perm")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-custom-perm-%d", stamp))
	memberEmail := createScopeMember(t, tenant.orgID, fmt.Sprintf("perm-%d", stamp))

	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	orgUUID, err := gocql.ParseUUID(tenant.orgID)
	if err != nil {
		t.Fatalf("parse org uuid: %v", err)
	}
	userUUID, err := gocql.ParseUUID(tenant.userID)
	if err != nil {
		t.Fatalf("parse user uuid: %v", err)
	}
	readClient, _ := mintScopedKeyClient(t, mgr, orgUUID, userUUID, fmt.Sprintf("api-scope-custom-read-%d", stamp), apikeys.ScopeRead)
	repoTokenClient := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("scope-custom-%d", stamp))

	originalPermJSON := `{"preview":true,"download":true}`
	status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, "scope-custom", originalPermJSON)
	if status != http.StatusOK || permID == "" {
		t.Fatalf("create fixture custom permission: status=%d body=%s", status, body)
	}
	t.Cleanup(func() {
		if permID != "" {
			status, body := deleteCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, permID)
			if status != http.StatusOK && status != http.StatusNotFound {
				t.Logf("cleanup custom permission: status=%d body=%s", status, body)
			}
		}
	})

	shareStatus, shareBody := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, memberEmail, permID)
	if shareStatus != http.StatusOK {
		t.Fatalf("create fixture share with custom permission: status=%d body=%s", shareStatus, shareBody)
	}
	t.Cleanup(func() {
		status, body := deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberEmail)
		if status != http.StatusOK && status != http.StatusNotFound {
			t.Logf("cleanup fixture custom-permission share: status=%d body=%s", status, body)
		}
	})

	denied := []scopeTestCredential{
		{name: "read api key", client: readClient},
		{name: "read-write api key", client: tenant.client},
		{name: "repo api token", client: repoTokenClient},
	}
	for _, tc := range denied {
		t.Run("denied/"+tc.name, func(t *testing.T) {
			status, _, body := createCustomSharePermissionViaAPI(t, tc.client, repoID, "denied-create", `{"preview":true}`)
			if status != http.StatusForbidden {
				t.Errorf("create custom permission status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = updateCustomSharePermissionViaAPI(t, tc.client, repoID, permID, "denied-update", `{"preview":true}`)
			if status != http.StatusForbidden {
				t.Errorf("update custom permission status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = deleteCustomSharePermissionViaAPI(t, tc.client, repoID, permID)
			if status != http.StatusForbidden {
				t.Errorf("delete custom permission status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
		})
	}

	// Existing permission JSON and the share referencing it must survive all denied attempts.
	var storedPermJSON string
	if err := shareProjectionDBForTest(t).Session().Query(
		`SELECT permission_json FROM custom_share_permissions WHERE permission_id = ?`, permID,
	).Scan(&storedPermJSON); err != nil {
		t.Fatalf("read custom permission after denials: %v", err)
	}
	if storedPermJSON != originalPermJSON {
		t.Fatalf("custom permission changed after denied attempts: got %q, want %q", storedPermJSON, originalPermJSON)
	}
	shareListResp := tenant.adminClient.Get(t, fmt.Sprintf("/api2/repos/%s/dir/shared_items/?p=/&share_type=user", repoID))
	if shareListResp.StatusCode != http.StatusOK {
		t.Fatalf("list fixture shares after denials: status=%d body=%s", shareListResp.StatusCode, responseBody(t, shareListResp))
	}
	shareListBody := responseBody(t, shareListResp)
	if !strings.Contains(shareListBody, permID) {
		t.Fatalf("fixture share no longer references custom permission %s: %s", permID, shareListBody)
	}

	// Admin scope still manages custom permissions (create covered by the fixture).
	updatedPermJSON := `{"preview":true}`
	status, body = updateCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, permID, "scope-custom-updated", updatedPermJSON)
	if status != http.StatusOK {
		t.Fatalf("admin update custom permission: status=%d body=%s", status, body)
	}
	if status, body = deleteCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, permID); status != http.StatusOK {
		t.Fatalf("admin delete fixture custom permission: status=%d body=%s", status, body)
	}
	permID = ""
}

func createFileShareWithPermissionViaAPI(t *testing.T, client *testClient, repoID, email, permission string) (int, string) {
	t.Helper()
	resp := client.PutJSON(t, fmt.Sprintf("/api2/repos/%s/dir/shared_items/?p=/", repoID), map[string]interface{}{
		"share_type": "user",
		"username":   []string{email},
		"permission": permission,
	})
	return resp.StatusCode, responseBody(t, resp)
}
