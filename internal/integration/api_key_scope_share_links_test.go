//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

type scopeTestCredential struct {
	name   string
	client *testClient
}

func mintScopedKeyClient(t *testing.T, mgr *apikeys.Manager, orgID, userID gocql.UUID, label, scope string) (*testClient, string) {
	t.Helper()
	rawToken, key, err := mgr.CreateKey(userID, orgID, label, scope, nil)
	if err != nil {
		t.Fatalf("mint %s API key %q: %v", scope, label, err)
	}
	t.Cleanup(func() {
		if err := mgr.RevokeKey(orgID, userID, key.KeyHash); err != nil && !errors.Is(err, apikeys.ErrKeyNotFound) {
			t.Logf("cleanup: revoke API key %q: %v", label, err)
		}
	})
	return newTestClient(baseURL, rawToken), rawToken
}

func derivedClientFor(t *testing.T, email, rawAPIKey string) *testClient {
	t.Helper()
	return newTestClient(baseURL, exchangeAPIKeyForSyncToken(t, baseURL, email, rawAPIKey))
}

func createScopeMember(t *testing.T, orgID, label string) string {
	t.Helper()
	email := fmt.Sprintf("inttest-api-scope-%s-%d@sesamefs.local", label, time.Now().UnixNano())
	resp := superadminClient.PostJSON(t, "/api/v2.1/admin/organizations/"+orgID+"/users/", map[string]string{
		"email": email,
		"name":  "api-scope-" + label,
	})
	if resp.StatusCode != http.StatusCreated {
		body := responseBody(t, resp)
		t.Fatalf("create tenant member %s: status=%d body=%s", email, resp.StatusCode, body)
	}
	resp.Body.Close()
	t.Cleanup(func() {
		del := superadminClient.Delete(t, "/api/v2.1/admin/organizations/"+orgID+"/users/"+url.PathEscape(email)+"/")
		defer del.Body.Close()
		if del.StatusCode != http.StatusOK && del.StatusCode != http.StatusNotFound {
			t.Logf("cleanup: delete tenant member %s: status=%d", email, del.StatusCode)
		}
	})
	return email
}

func createRepoTokenClient(t *testing.T, owner *testClient, repoID, appName string) *testClient {
	t.Helper()
	resp := owner.PostJSON(t, "/api/v2.1/repos/"+repoID+"/repo-api-tokens/", map[string]string{
		"app_name":   appName,
		"permission": "rw",
	})
	if resp.StatusCode != http.StatusOK {
		body := responseBody(t, resp)
		t.Fatalf("create repo API token %s: status=%d body=%s", appName, resp.StatusCode, body)
	}
	var payload map[string]interface{}
	decodeJSON(t, resp, &payload)
	rawToken, _ := payload["api_token"].(string)
	if rawToken == "" {
		t.Fatalf("repo API token response missing api_token: %v", payload)
	}
	t.Cleanup(func() {
		del := owner.Delete(t, "/api/v2.1/repos/"+repoID+"/repo-api-tokens/"+url.PathEscape(appName)+"/")
		defer del.Body.Close()
		if del.StatusCode != http.StatusOK && del.StatusCode != http.StatusNotFound {
			t.Logf("cleanup: delete repo API token %s: status=%d", appName, del.StatusCode)
		}
	})
	return newTestClient(baseURL, rawToken)
}

func createUploadLinkViaAPI(t *testing.T, client *testClient, repoID string) (int, string, string) {
	t.Helper()
	resp := client.PostJSON(t, "/api/v2.1/upload-links/", map[string]interface{}{
		"repo_id": repoID,
		"path":    "/",
	})
	if resp.StatusCode == http.StatusOK {
		var payload map[string]interface{}
		decodeJSON(t, resp, &payload)
		token, _ := payload["token"].(string)
		return resp.StatusCode, token, ""
	}
	return resp.StatusCode, "", responseBody(t, resp)
}

func updateUploadLinkViaAPI(t *testing.T, client *testClient, token string) (int, string) {
	t.Helper()
	resp := client.PutJSON(t, "/api/v2.1/upload-links/"+token+"/", map[string]string{"password": "api-scope-test"})
	return resp.StatusCode, responseBody(t, resp)
}

func deleteUploadLinkViaAPI(t *testing.T, client *testClient, token string) (int, string) {
	t.Helper()
	resp := client.Delete(t, "/api/v2.1/upload-links/"+token+"/")
	return resp.StatusCode, responseBody(t, resp)
}

func createFileShareViaAPI(t *testing.T, client *testClient, repoID, email string) (int, string) {
	t.Helper()
	resp := client.PutJSON(t, fmt.Sprintf("/api2/repos/%s/dir/shared_items/?p=/", repoID), map[string]interface{}{
		"share_type": "user",
		"username":   []string{email},
		"permission": "r",
	})
	return resp.StatusCode, responseBody(t, resp)
}

func updateFileShareViaAPI(t *testing.T, client *testClient, repoID, email string) (int, string) {
	t.Helper()
	path := fmt.Sprintf("/api2/repos/%s/dir/shared_items/?p=/&share_type=user&username=%s", repoID, url.QueryEscape(email))
	resp := client.PostJSON(t, path, map[string]string{"permission": "rw"})
	return resp.StatusCode, responseBody(t, resp)
}

func deleteFileShareViaAPI(t *testing.T, client *testClient, repoID, email string) (int, string) {
	t.Helper()
	path := fmt.Sprintf("/api2/repos/%s/dir/shared_items/?p=/&share_type=user&username=%s", repoID, url.QueryEscape(email))
	resp := client.Delete(t, path)
	return resp.StatusCode, responseBody(t, resp)
}

func TestAPIKeyScopeUploadLinkMutationMatrix(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-upload")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-upload-%d", stamp))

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

	readClient, readToken := mintScopedKeyClient(t, mgr, orgUUID, userUUID, fmt.Sprintf("api-scope-read-%d", stamp), apikeys.ScopeRead)
	derivedRead := derivedClientFor(t, tenant.email, readToken)
	repoTokenClient := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("scope-upload-%d", stamp))

	fixtureStatus, fixtureToken, fixtureBody := createUploadLinkViaAPI(t, tenant.adminClient, repoID)
	if fixtureStatus != http.StatusOK || fixtureToken == "" {
		t.Fatalf("create fixture upload link: status=%d body=%s", fixtureStatus, fixtureBody)
	}
	t.Cleanup(func() {
		if fixtureToken != "" {
			status, body := deleteUploadLinkViaAPI(t, tenant.adminClient, fixtureToken)
			if status != http.StatusOK && status != http.StatusNotFound {
				t.Errorf("cleanup fixture upload link: status=%d body=%s", status, body)
			}
		}
	})

	denied := []scopeTestCredential{
		{name: "read api key", client: readClient},
		{name: "derived read session", client: derivedRead},
		{name: "repo api token", client: repoTokenClient},
	}
	for _, tc := range denied {
		t.Run("denied/"+tc.name, func(t *testing.T) {
			status, _, body := createUploadLinkViaAPI(t, tc.client, repoID)
			if status != http.StatusForbidden {
				t.Errorf("create upload link status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = updateUploadLinkViaAPI(t, tc.client, fixtureToken)
			if status != http.StatusForbidden {
				t.Errorf("update upload link status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = deleteUploadLinkViaAPI(t, tc.client, fixtureToken)
			if status != http.StatusForbidden {
				t.Errorf("delete upload link status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
		})
	}

	// The fixture must survive the denied update/delete attempts.
	status, body := updateUploadLinkViaAPI(t, tenant.adminClient, fixtureToken)
	if status != http.StatusOK {
		t.Fatalf("admin update fixture upload link after denials: status=%d body=%s", status, body)
	}
	status, body = deleteUploadLinkViaAPI(t, tenant.adminClient, fixtureToken)
	if status != http.StatusOK {
		t.Fatalf("delete fixture upload link: status=%d body=%s", status, body)
	}
	fixtureToken = ""

	// The hard plan allows one upload link per org, so each allowed credential
	// gets its own isolated tenant and exercises create/update/delete only once.
	allowedCreators := []struct {
		name          string
		useAdminToken bool
		derived       bool
	}{
		{name: "read-write api key"},
		{name: "admin api key", useAdminToken: true},
		{name: "derived read-write session", derived: true},
		{name: "derived admin session", useAdminToken: true, derived: true},
	}
	for _, tc := range allowedCreators {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			allowedTenant := provisionIsolatedTenant(t, "api-scope-upload-"+fmt.Sprintf("%d", time.Now().UnixNano()))
			allowedRepoID := createTestLibrary(t, allowedTenant.client, fmt.Sprintf("inttest-api-scope-upload-allowed-%d", time.Now().UnixNano()))
			client := allowedTenant.client
			rawToken := allowedTenant.client.token
			if tc.useAdminToken {
				client = allowedTenant.adminClient
				rawToken = allowedTenant.adminClient.token
			}
			if tc.derived {
				client = derivedClientFor(t, allowedTenant.email, rawToken)
			}
			status, token, body := createUploadLinkViaAPI(t, client, allowedRepoID)
			if status != http.StatusOK || token == "" {
				t.Fatalf("create upload link status = %d, token=%q body=%s", status, token, body)
			}
			status, body = updateUploadLinkViaAPI(t, client, token)
			if status != http.StatusOK {
				t.Fatalf("update upload link status = %d, body=%s", status, body)
			}
			status, body = deleteUploadLinkViaAPI(t, client, token)
			if status != http.StatusOK {
				t.Fatalf("delete upload link status = %d, body=%s", status, body)
			}
		})
	}
}

func TestAPIKeyScopeFileShareMutationMatrix(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-share")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-share-%d", stamp))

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

	readClient, readToken := mintScopedKeyClient(t, mgr, orgUUID, userUUID, fmt.Sprintf("api-scope-share-read-%d", stamp), apikeys.ScopeRead)
	derivedRead := derivedClientFor(t, tenant.email, readToken)
	derivedReadWrite := derivedClientFor(t, tenant.email, tenant.client.token)
	derivedAdmin := derivedClientFor(t, tenant.email, tenant.adminClient.token)
	repoTokenClient := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("scope-share-%d", stamp))

	memberFixture := createScopeMember(t, tenant.orgID, fmt.Sprintf("fixture-%d", stamp))
	memberDerived := createScopeMember(t, tenant.orgID, fmt.Sprintf("derived-%d", stamp))

	fixtureStatus, fixtureBody := createFileShareViaAPI(t, tenant.adminClient, repoID, memberFixture)
	if fixtureStatus != http.StatusOK {
		t.Fatalf("create fixture file share: status=%d body=%s", fixtureStatus, fixtureBody)
	}
	t.Cleanup(func() {
		status, body := deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberFixture)
		if status != http.StatusOK && status != http.StatusNotFound {
			t.Logf("cleanup fixture file share: status=%d body=%s", status, body)
		}
	})

	denied := []scopeTestCredential{
		{name: "read api key", client: readClient},
		{name: "read-write api key", client: tenant.client},
		{name: "derived read session", client: derivedRead},
		{name: "derived read-write session", client: derivedReadWrite},
		{name: "repo api token", client: repoTokenClient},
	}
	for _, tc := range denied {
		t.Run("denied/"+tc.name, func(t *testing.T) {
			status, body := createFileShareViaAPI(t, tc.client, repoID, memberDerived)
			if status != http.StatusForbidden {
				t.Errorf("create file share status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = updateFileShareViaAPI(t, tc.client, repoID, memberFixture)
			if status != http.StatusForbidden {
				t.Errorf("update file share status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
			status, body = deleteFileShareViaAPI(t, tc.client, repoID, memberFixture)
			if status != http.StatusForbidden {
				t.Errorf("delete file share status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
			}
		})
	}

	status, body := updateFileShareViaAPI(t, tenant.adminClient, repoID, memberFixture)
	if status != http.StatusOK {
		t.Fatalf("admin update fixture share: status=%d body=%s", status, body)
	}
	status, body = deleteFileShareViaAPI(t, tenant.adminClient, repoID, memberFixture)
	if status != http.StatusOK {
		t.Fatalf("admin delete fixture share: status=%d body=%s", status, body)
	}

	status, body = createFileShareViaAPI(t, derivedAdmin, repoID, memberDerived)
	if status != http.StatusOK {
		t.Fatalf("derived admin create share: status=%d body=%s", status, body)
	}
	status, body = updateFileShareViaAPI(t, derivedAdmin, repoID, memberDerived)
	if status != http.StatusOK {
		t.Fatalf("derived admin update share: status=%d body=%s", status, body)
	}
	status, body = deleteFileShareViaAPI(t, derivedAdmin, repoID, memberDerived)
	if status != http.StatusOK {
		t.Fatalf("derived admin delete share: status=%d body=%s", status, body)
	}
}

func TestAPIKeyScopeDoesNotGrantLibraryAuthority(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-authority")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-authority-%d", stamp))
	memberEmail := createScopeMember(t, tenant.orgID, fmt.Sprintf("authority-%d", stamp))
	memberID, ok := lookupUserIDByEmail(t, memberEmail)
	if !ok {
		t.Fatalf("member %s not found after creation", memberEmail)
	}
	orgUUID, err := gocql.ParseUUID(tenant.orgID)
	if err != nil {
		t.Fatalf("parse org uuid: %v", err)
	}
	memberUUID, err := gocql.ParseUUID(memberID)
	if err != nil {
		t.Fatalf("parse member uuid: %v", err)
	}
	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	memberAdminClient, _ := mintScopedKeyClient(t, mgr, orgUUID, memberUUID, fmt.Sprintf("api-scope-member-admin-%d", stamp), apikeys.ScopeAdmin)

	status, body := createFileShareViaAPI(t, memberAdminClient, repoID, memberEmail)
	if status != http.StatusForbidden {
		t.Fatalf("admin-scoped member key create share status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
	}
	status, _, body = createUploadLinkViaAPI(t, memberAdminClient, repoID)
	if status != http.StatusForbidden {
		t.Fatalf("admin-scoped member key create upload link status = %d, want %d (body: %s)", status, http.StatusForbidden, body)
	}
}

func TestAPIKeyScopeRevokedDerivedSessionRejected(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "api-scope-revoke")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-api-scope-revoke-%d", stamp))
	orgUUID, err := gocql.ParseUUID(tenant.orgID)
	if err != nil {
		t.Fatalf("parse org uuid: %v", err)
	}
	userUUID, err := gocql.ParseUUID(tenant.userID)
	if err != nil {
		t.Fatalf("parse user uuid: %v", err)
	}
	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	_, rawToken := mintScopedKeyClient(t, mgr, orgUUID, userUUID, fmt.Sprintf("api-scope-revoke-%d", stamp), apikeys.ScopeRead)
	derived := derivedClientFor(t, tenant.email, rawToken)

	keyHash := apikeys.HashToken(rawToken)
	resp := tenant.adminClient.Delete(t, "/api/v2.1/api-keys/"+keyHash+"/")
	if resp.StatusCode != http.StatusOK {
		body := responseBody(t, resp)
		t.Fatalf("revoke API key: status=%d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()

	status, _, body := createUploadLinkViaAPI(t, derived, repoID)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked derived session status = %d, want %d (body: %s)", status, http.StatusUnauthorized, body)
	}
}

func TestUploadLinkMutationsOrdinarySessionStillAllowed(t *testing.T) {
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, adminClient, fmt.Sprintf("inttest-api-scope-ordinary-%d", stamp))

	status, token, body := createUploadLinkViaAPI(t, adminClient, repoID)
	if status != http.StatusOK || token == "" {
		t.Fatalf("ordinary session create upload link: status=%d token=%q body=%s", status, token, body)
	}
	status, body = updateUploadLinkViaAPI(t, adminClient, token)
	if status != http.StatusOK {
		t.Fatalf("ordinary session update upload link: status=%d body=%s", status, body)
	}
	status, body = deleteUploadLinkViaAPI(t, adminClient, token)
	if status != http.StatusOK {
		t.Fatalf("ordinary session delete upload link: status=%d body=%s", status, body)
	}
}
