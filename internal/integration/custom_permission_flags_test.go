//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// A custom permission with upload and download used to grant every other flag too.
func TestCustomSharePermissionGrantsOnlyItsFlags(t *testing.T) {
	tenant := provisionIsolatedTenant(t, "custom-flags")
	stamp := time.Now().UnixNano()
	repoID := createTestLibrary(t, tenant.client, fmt.Sprintf("inttest-custom-flags-%d", stamp))
	assertStatus(t, "fixture mkdir", tenant.client.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder", nil), http.StatusCreated)
	uploadTestFile(t, tenant.client, repoID, "/", "keep.txt", "custom flags")

	mgr := apikeys.NewManager(shareProjectionDBForTest(t))
	t.Cleanup(mgr.Stop)
	member := func(label, permission string) *testClient {
		t.Helper()
		email := createScopeMember(t, tenant.orgID, label)
		rawID, found := lookupUserIDByEmail(t, email)
		if !found {
			t.Fatalf("user_id not found for %s", email)
		}
		orgID, err := gocql.ParseUUID(tenant.orgID)
		if err != nil {
			t.Fatal(err)
		}
		userID, err := gocql.ParseUUID(rawID)
		if err != nil {
			t.Fatal(err)
		}
		if permission != "rw" {
			status, permID, body := createCustomSharePermissionViaAPI(t, tenant.adminClient, repoID, label, permission)
			if status != http.StatusOK {
				t.Fatalf("create custom permission: status=%d body=%s", status, body)
			}
			permission = permID
		}
		if status, body := createFileShareWithPermissionViaAPI(t, tenant.adminClient, repoID, email, permission); status != http.StatusOK {
			t.Fatalf("share library: status=%d body=%s", status, body)
		}
		client, _ := mintScopedKeyClient(t, mgr, orgID, userID, label, apikeys.ScopeReadWrite)
		return client
	}

	limited := member("custom-updown", `{"upload":true,"download":true}`)
	assertStatus(t, "download link", limited.Get(t, "/api2/repos/"+repoID+"/file/?p=/keep.txt"), http.StatusOK)
	uploadTestFile(t, limited, repoID, "/", "uploaded.txt", "allowed by the upload flag")
	for name, run := range map[string]func() *http.Response{
		"create": func() *http.Response { return limited.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/denied", nil) },
		"modify": func() *http.Response {
			return limited.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/folder&operation=rename", map[string]string{"newname": "denied"})
		},
		"copy": func() *http.Response {
			return limited.PostForm(t, "/api2/repos/"+repoID+"/file/copy/?p=/keep.txt", url.Values{"dst_dir": {"/folder"}, "dst_repo": {repoID}})
		},
		"delete": func() *http.Response { return limited.Delete(t, "/api2/repos/"+repoID+"/dir/?p=/folder") },
		"external link": func() *http.Response {
			return limited.PostJSON(t, "/api/v2.1/share-links/", map[string]interface{}{"repo_id": repoID, "path": "/keep.txt", "permissions": "preview_download"})
		},
	} {
		assertStatus(t, "without the flag: "+name, run(), http.StatusForbidden)
	}

	for label, permission := range map[string]string{
		"custom-all":  `{"upload":true,"download":true,"create":true,"modify":true,"copy":true,"delete":true,"preview":true,"download_external_link":true}`,
		"standard-rw": "rw",
	} {
		full := member(label, permission)
		assertStatus(t, label+" create", full.PostJSON(t, "/api2/repos/"+repoID+"/dir/?p=/"+label, nil), http.StatusCreated)
		assertStatus(t, label+" delete", full.Delete(t, "/api2/repos/"+repoID+"/dir/?p=/"+label), http.StatusOK)
	}
}
