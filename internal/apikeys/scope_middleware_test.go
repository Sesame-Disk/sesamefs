package apikeys

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequireScopeCredentialMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)

	scopeCredential := func(scope string) gin.HandlerFunc {
		return func(c *gin.Context) { c.Set("api_key_scope", scope) }
	}
	repoToken := func(c *gin.Context) { c.Set("repo_api_token", true) }
	session := func(*gin.Context) {}

	tests := []struct {
		name       string
		credential gin.HandlerFunc
		required   string
		wantStatus int
	}{
		// A repo API token never carries api_key_scope, so it must not be
		// mistaken for an ordinary session at any required level.
		{"repo token/read", repoToken, ScopeRead, http.StatusForbidden},
		{"repo token/read-write", repoToken, ScopeReadWrite, http.StatusForbidden},
		{"repo token/admin", repoToken, ScopeAdmin, http.StatusForbidden},
		{"session/admin", session, ScopeAdmin, http.StatusNoContent},
		{"admin key/admin", scopeCredential(ScopeAdmin), ScopeAdmin, http.StatusNoContent},
		{"read-write key/read-write", scopeCredential(ScopeReadWrite), ScopeReadWrite, http.StatusNoContent},
		{"read-write key/admin", scopeCredential(ScopeReadWrite), ScopeAdmin, http.StatusForbidden},
		{"empty scope/read", scopeCredential(""), ScopeRead, http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			router := gin.New()
			router.GET("/", tt.credential, RequireScope(tt.required), func(c *gin.Context) {
				reached = true
				c.Status(http.StatusNoContent)
			})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d (body: %s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if wantReached := tt.wantStatus == http.StatusNoContent; reached != wantReached {
				t.Errorf("handler reached = %v, want %v", reached, wantReached)
			}
		})
	}
}
