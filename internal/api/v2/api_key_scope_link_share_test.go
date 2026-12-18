package v2

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dbpkg "github.com/Sesame-Disk/sesamefs/internal/db"
	"github.com/gin-gonic/gin"
)

const (
	scopeTestOrgID  = "00000000-0000-0000-0000-000000000001"
	scopeTestUserID = "00000000-0000-0000-0000-000000000002"
	scopeTestRepoID = "11111111-1111-1111-1111-111111111111"
)

type linkShareMutationCase struct {
	name    string
	method  string
	route   string
	target  string
	body    string
	handler func() gin.HandlerFunc
}

func linkShareMutationCases() []linkShareMutationCase {
	newUploadLinkHandler := func() *UploadLinkHandler {
		return NewUploadLinkHandler(&dbpkg.DB{}, "http://test.example.com", nil, nil)
	}
	newFileShareHandler := func() *FileShareHandler {
		return NewFileShareHandler(&dbpkg.DB{})
	}

	return []linkShareMutationCase{
		{
			name:   "CreateUploadLink",
			method: http.MethodPost,
			route:  "/upload-links",
			target: "/upload-links",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newUploadLinkHandler()
				return h.CreateUploadLink
			},
		},
		{
			name:   "UpdateUploadLink",
			method: http.MethodPut,
			route:  "/upload-links/:token",
			target: "/upload-links/token-1",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newUploadLinkHandler()
				return h.UpdateUploadLink
			},
		},
		{
			name:   "DeleteUploadLink",
			method: http.MethodDelete,
			route:  "/upload-links/:token",
			target: "/upload-links/token-1",
			handler: func() gin.HandlerFunc {
				h := newUploadLinkHandler()
				return h.DeleteUploadLink
			},
		},
		{
			name:   "CreateShare",
			method: http.MethodPut,
			route:  "/repos/:repo_id/dir/shared_items",
			target: "/repos/" + scopeTestRepoID + "/dir/shared_items?p=/",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newFileShareHandler()
				return h.CreateShare
			},
		},
		{
			name:   "UpdateSharePermission",
			method: http.MethodPost,
			route:  "/repos/:repo_id/dir/shared_items",
			target: "/repos/" + scopeTestRepoID + "/dir/shared_items?p=/",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newFileShareHandler()
				return h.UpdateSharePermission
			},
		},
		{
			name:   "DeleteShare",
			method: http.MethodDelete,
			route:  "/repos/:repo_id/dir/shared_items",
			target: "/repos/" + scopeTestRepoID + "/dir/shared_items?p=/",
			handler: func() gin.HandlerFunc {
				h := newFileShareHandler()
				return h.DeleteShare
			},
		},
	}
}

func serveLinkShareMutation(t *testing.T, tc linkShareMutationCase, setup func(*gin.Context)) (w *httptest.ResponseRecorder, panicked any) {
	t.Helper()

	r := gin.New()
	r.Handle(tc.method, tc.route, func(c *gin.Context) {
		c.Set("org_id", scopeTestOrgID)
		c.Set("user_id", scopeTestUserID)
		if setup != nil {
			setup(c)
		}
		tc.handler()(c)
	})

	var body *strings.Reader
	if tc.body != "" {
		body = strings.NewReader(tc.body)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(tc.method, tc.target, body)
	if tc.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w = httptest.NewRecorder()

	defer func() {
		if recovered := recover(); recovered != nil {
			panicked = recovered
		}
	}()
	r.ServeHTTP(w, req)
	return w, panicked
}

func TestLinkShareMutations_DenyInsufficientAPIKeyScope(t *testing.T) {
	for _, tc := range linkShareMutationCases() {
		for _, scope := range []string{"read", "", "bogus"} {
			t.Run(tc.name+"/scope="+scope, func(t *testing.T) {
				w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
					c.Set("api_key_scope", scope)
				})
				if panicked != nil {
					t.Fatalf("handler panicked instead of rejecting insufficient API key scope: %v", panicked)
				}
				assertStatusError(t, w, http.StatusForbidden, "insufficient api key scope")
			})
		}
	}
}

func TestLinkShareMutations_DenyRepoAPITokens(t *testing.T) {
	for _, tc := range linkShareMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
				c.Set("repo_api_token", true)
				c.Set("repo_api_token_repo_id", scopeTestRepoID)
				c.Set("repo_api_token_permission", "rw")
			})
			if panicked != nil {
				t.Fatalf("handler panicked instead of rejecting repo API token: %v", panicked)
			}
			assertStatusError(t, w, http.StatusForbidden, "repo API tokens cannot manage links or shares")
		})
	}
}

func TestFileShareMutations_RequireAdminScope(t *testing.T) {
	cases := linkShareMutationCases()
	for _, tc := range cases[3:] {
		t.Run(tc.name, func(t *testing.T) {
			for _, scope := range []string{"read", "read-write"} {
				w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
					c.Set("api_key_scope", scope)
				})
				if panicked != nil {
					t.Fatalf("handler panicked for scope %q: %v", scope, panicked)
				}
				assertStatusError(t, w, http.StatusForbidden, "insufficient api key scope")
			}
			for _, setup := range []func(*gin.Context){
				func(c *gin.Context) {},
				func(c *gin.Context) { c.Set("api_key_scope", "admin") },
			} {
				w, panicked := serveLinkShareMutation(t, tc, setup)
				if panicked != nil {
					t.Fatalf("handler panicked for admin/ordinary session: %v", panicked)
				}
				if w.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusBadRequest, w.Body.String())
				}
			}
		})
	}
}

func customSharePermissionMutationCases() []linkShareMutationCase {
	newHandler := func() *FileShareHandler { return NewFileShareHandler(&dbpkg.DB{}) }
	return []linkShareMutationCase{
		{
			name:   "CreateCustomSharePermission",
			method: http.MethodPost,
			route:  "/repos/:repo_id/custom-share-permissions",
			target: "/repos/" + scopeTestRepoID + "/custom-share-permissions",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newHandler()
				return h.CreateCustomSharePermission
			},
		},
		{
			name:   "UpdateCustomSharePermission",
			method: http.MethodPut,
			route:  "/repos/:repo_id/custom-share-permissions",
			target: "/repos/" + scopeTestRepoID + "/custom-share-permissions",
			body:   `{}`,
			handler: func() gin.HandlerFunc {
				h := newHandler()
				return h.UpdateCustomSharePermission
			},
		},
		{
			name:   "DeleteCustomSharePermission",
			method: http.MethodDelete,
			route:  "/repos/:repo_id/custom-share-permissions",
			target: "/repos/" + scopeTestRepoID + "/custom-share-permissions",
			handler: func() gin.HandlerFunc {
				h := newHandler()
				return h.DeleteCustomSharePermission
			},
		},
	}
}

func TestCustomSharePermissionMutations_RequireAdminScope(t *testing.T) {
	for _, tc := range customSharePermissionMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, scope := range []string{"read", "read-write", "", "bogus"} {
				w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
					c.Set("api_key_scope", scope)
				})
				if panicked != nil {
					t.Fatalf("handler panicked for scope %q instead of rejecting: %v", scope, panicked)
				}
				assertStatusError(t, w, http.StatusForbidden, "insufficient api key scope")
			}
			for _, setup := range []func(*gin.Context){
				func(c *gin.Context) {},
				func(c *gin.Context) { c.Set("api_key_scope", "admin") },
			} {
				w, panicked := serveLinkShareMutation(t, tc, setup)
				if panicked != nil {
					t.Fatalf("handler panicked for admin/ordinary session: %v", panicked)
				}
				if w.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusBadRequest, w.Body.String())
				}
			}
		})
	}
}

func TestCustomSharePermissionMutations_DenyRepoAPITokens(t *testing.T) {
	for _, tc := range customSharePermissionMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
				c.Set("repo_api_token", true)
				c.Set("repo_api_token_repo_id", scopeTestRepoID)
				c.Set("repo_api_token_permission", "rw")
			})
			if panicked != nil {
				t.Fatalf("handler panicked instead of rejecting repo API token: %v", panicked)
			}
			assertStatusError(t, w, http.StatusForbidden, "repo API tokens cannot manage links or shares")
		})
	}
}

func TestUploadLinkCreate_RequiresReadWriteScope(t *testing.T) {
	tc := linkShareMutationCases()[0]

	w, panicked := serveLinkShareMutation(t, tc, func(c *gin.Context) {
		c.Set("api_key_scope", "read")
	})
	if panicked != nil {
		t.Fatalf("handler panicked for read scope: %v", panicked)
	}
	assertStatusError(t, w, http.StatusForbidden, "insufficient api key scope")

	for _, setup := range []func(*gin.Context){
		func(c *gin.Context) {},
		func(c *gin.Context) { c.Set("api_key_scope", "read-write") },
		func(c *gin.Context) { c.Set("api_key_scope", "admin") },
	} {
		w, panicked := serveLinkShareMutation(t, tc, setup)
		if panicked != nil {
			t.Fatalf("handler panicked for allowed scope/session: %v", panicked)
		}
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusBadRequest, w.Body.String())
		}
	}
}
