package v2

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestContentWriteDenial(t *testing.T) {
	const repoID, otherRepoID = "repo-a", "repo-b"
	tests := []struct {
		name string
		keys map[string]any
		repo string
		want string
	}{
		{"ordinary session", nil, repoID, ""},
		{"read key", map[string]any{"api_key_scope": "read"}, repoID, errInsufficientAPIKeyScope},
		{"unknown scope", map[string]any{"api_key_scope": "bogus"}, repoID, errInsufficientAPIKeyScope},
		{"empty scope", map[string]any{"api_key_scope": ""}, repoID, errInsufficientAPIKeyScope},
		{"read-write key", map[string]any{"api_key_scope": "read-write"}, repoID, ""},
		{"admin key", map[string]any{"api_key_scope": "admin"}, repoID, ""},
		{"rw repo token", repoTokenKeys(repoID, "rw"), repoID, ""},
		{"r repo token", repoTokenKeys(repoID, "r"), repoID, errRepoAPITokenReadOnly},
		{"rw repo token, other library", repoTokenKeys(repoID, "rw"), otherRepoID, errRepoAPITokenOtherRepo},
		{"rw repo token, unknown library", repoTokenKeys("", "rw"), "", errRepoAPITokenOtherRepo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			for key, value := range tt.keys {
				c.Set(key, value)
			}
			if got := contentWriteDenial(c, tt.repo); got != tt.want {
				t.Errorf("contentWriteDenial() = %q, want %q", got, tt.want)
			}
		})
	}
}

func repoTokenKeys(repoID, permission string) map[string]any {
	return map[string]any{
		"repo_api_token":            true,
		"repo_api_token_repo_id":    repoID,
		"repo_api_token_permission": permission,
	}
}
