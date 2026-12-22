//go:build integration

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func assertStatus(t *testing.T, label string, resp *http.Response, want int) {
	t.Helper()
	body := responseBody(t, resp)
	if resp.StatusCode != want {
		t.Errorf("%s: status = %d, want %d (body: %s)", label, resp.StatusCode, want, body)
	}
}

func assertUploadLinkSurvives(t *testing.T, label, token string) {
	t.Helper()
	if linkType, ok := shareLinkType(t, token); !ok || linkType != "upload" {
		t.Errorf("after %s: link_type=%q found=%v, want surviving upload link", label, linkType, ok)
	}
}

func createUploadLinkFixture(t *testing.T, owner *testClient, repoID string) string {
	t.Helper()
	status, token, body := createUploadLinkViaAPI(t, owner, repoID)
	if status != http.StatusOK || token == "" {
		t.Fatalf("create fixture upload link: status=%d body=%s", status, body)
	}
	t.Cleanup(func() {
		if status, body := deleteUploadLinkViaAPI(t, owner, token); status != http.StatusOK && status != http.StatusNotFound {
			t.Errorf("cleanup fixture upload link: status=%d body=%s", status, body)
		}
	})
	return token
}

// A repo API token authenticates as the user who generated it. When that user
// administers the organization, the token must still not inherit that authority.
func TestRepoAPITokenCannotUseOrgAdminRoutes(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "repo-token-org-admin")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-repo-token-org-admin-%d", stamp))
	repoToken := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("org-admin-%d", stamp))
	linkToken := createUploadLinkFixture(t, tenant.adminClient, repoID)

	prefixes := []string{"/api/v2.1/org/admin", "/api/v2.1/org/" + tenant.orgID + "/admin"}
	for _, prefix := range prefixes {
		assertStatus(t, "repo token list "+prefix, repoToken.Get(t, prefix+"/upload-links/"), http.StatusForbidden)
		assertStatus(t, "repo token delete "+prefix, repoToken.Delete(t, prefix+"/upload-links/"+linkToken+"/"), http.StatusForbidden)
		assertUploadLinkSurvives(t, "repo token delete via "+prefix, linkToken)
	}

	// The token keeps its own purpose, and the same user's admin key and an
	// ordinary (scope-less) session keep theirs.
	assertStatus(t, "repo token library read", repoToken.Get(t, "/api2/repos/"+repoID+"/dir/?p=/"), http.StatusOK)
	assertStatus(t, "ordinary session list", superadminClient.Get(t, prefixes[1]+"/upload-links/"), http.StatusOK)
	assertStatus(t, "admin key delete", tenant.adminClient.Delete(t, prefixes[0]+"/upload-links/"+linkToken+"/"), http.StatusOK)
	if _, ok := shareLinkType(t, linkToken); ok {
		t.Error("admin key delete reported success but the upload link survives")
	}
}

func TestRepoAPITokenCannotUsePlatformAdminRoutes(t *testing.T) {
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, superadminClient, fmt.Sprintf("inttest-repo-token-platform-%d", stamp))
	repoToken := createRepoTokenClient(t, superadminClient, repoID, fmt.Sprintf("platform-%d", stamp))
	linkToken := createUploadLinkFixture(t, superadminClient, repoID)
	linkPath := "/api/v2.1/admin/upload-links/" + linkToken + "/"

	assertStatus(t, "repo token deactivate", repoToken.PutJSON(t, linkPath+"active/", map[string]bool{"active": false}), http.StatusForbidden)
	assertStatus(t, "repo token delete", repoToken.Delete(t, linkPath), http.StatusForbidden)
	assertUploadLinkSurvives(t, "repo token platform mutations", linkToken)
	// Read-only: never trigger /gc/run from this test.
	assertStatus(t, "repo token gc status", repoToken.Get(t, "/api/v2.1/admin/gc/status/"), http.StatusForbidden)

	assertStatus(t, "ordinary superadmin session delete", superadminClient.Delete(t, linkPath), http.StatusOK)
}

func TestRepoAPITokenCannotManageUserAPIKeys(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "repo-token-api-keys")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-repo-token-api-keys-%d", stamp))
	repoToken := createRepoTokenClient(t, tenant.adminClient, repoID, fmt.Sprintf("api-keys-%d", stamp))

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
	_, victim, err := mgr.CreateKey(userUUID, orgUUID, fmt.Sprintf("repo-token-victim-%d", stamp), apikeys.ScopeRead, nil)
	if err != nil {
		t.Fatalf("mint victim key: %v", err)
	}
	t.Cleanup(func() {
		if err := mgr.RevokeKey(orgUUID, userUUID, victim.KeyHash); err != nil && !errors.Is(err, apikeys.ErrKeyNotFound) {
			t.Logf("cleanup: revoke victim key: %v", err)
		}
	})

	const keysPath = "/api/v2.1/api-keys/"
	assertStatus(t, "repo token create key", repoToken.PostJSON(t, keysPath, map[string]string{
		"label": fmt.Sprintf("repo-token-escalation-%d", stamp), "scope": apikeys.ScopeReadWrite,
	}), http.StatusForbidden)
	assertStatus(t, "repo token list keys", repoToken.Get(t, keysPath), http.StatusForbidden)
	assertStatus(t, "repo token revoke key", repoToken.Delete(t, keysPath+victim.KeyHash+"/"), http.StatusForbidden)

	// 200 here also proves the repo token did not revoke the key above.
	assertStatus(t, "user key list keys", tenant.client.Get(t, keysPath), http.StatusOK)
	assertStatus(t, "user key revoke key", tenant.client.Delete(t, keysPath+victim.KeyHash+"/"), http.StatusOK)
	assertStatus(t, "ordinary session list keys", superadminClient.Get(t, keysPath), http.StatusOK)
}
