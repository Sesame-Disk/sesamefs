package v2

import (
	"net/http"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	"github.com/gin-gonic/gin"
)

const (
	errInsufficientAPIKeyScope = "insufficient api key scope"
	errRepoAPITokenShareDenied = "repo API tokens cannot manage links or shares"
	errRepoAPITokenReadOnly    = "insufficient permissions: write operations require 'rw' token permission"
	errRepoAPITokenOtherRepo   = "API token does not have access to this library"
)

// requireLinkShareMutationCredential enforces the credential ceiling for
// public-link and file-share mutations.
//
// Repo API tokens are library-scoped content credentials (at most rw), not
// credentials for creating public links or administering shares. API key scope
// is an additional ceiling on top of the user's library authority; an ordinary
// session (no api_key_scope in context) is unchanged.
func requireLinkShareMutationCredential(c *gin.Context, requiredScope string) bool {
	if isRepoToken, _ := c.Get("repo_api_token"); isRepoToken == true {
		c.JSON(http.StatusForbidden, gin.H{"error": errRepoAPITokenShareDenied})
		return false
	}
	if apiKeyScopeAllows(c, requiredScope) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": errInsufficientAPIKeyScope})
	return false
}

// contentWriteDenial returns why the current credential may not change content in
// repoID, or "" when it may. It answers for the credential only: the user's own
// library permission is a separate check that callers still make.
//
// RequirePermFlag and the organization role describe the user, not the
// credential, so a write handler that relies on them alone lets a read-scoped
// API key, or a repo API token issued for another library, write as that user.
func contentWriteDenial(c *gin.Context, repoID string) string {
	if isRepoToken, _ := c.Get("repo_api_token"); isRepoToken == true {
		if c.GetString("repo_api_token_permission") != "rw" {
			return errRepoAPITokenReadOnly
		}
		if repoID == "" || c.GetString("repo_api_token_repo_id") != repoID {
			return errRepoAPITokenOtherRepo
		}
		return ""
	}
	if !apiKeyScopeAllows(c, apikeys.ScopeReadWrite) {
		return errInsufficientAPIKeyScope
	}
	return ""
}

func requireContentWriteCredential(c *gin.Context, repoID string) bool {
	if denial := contentWriteDenial(c, repoID); denial != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": denial})
		return false
	}
	return true
}

// SyncTokenScope returns the scope that a repository sync token minted for this
// request must keep. ok is false when the credential may not open the library.
// Without it the token would carry the user's authority instead of the credential's.
func SyncTokenScope(c *gin.Context, repoID string) (scope string, ok bool) {
	if isRepoToken, _ := c.Get("repo_api_token"); isRepoToken == true && c.GetString("repo_api_token_repo_id") != repoID {
		return "", false
	}
	if contentWriteDenial(c, repoID) != "" {
		return apikeys.ScopeRead, true
	}
	return "", true
}

// hidesShareLink reports whether a listing must omit a share link, because its
// token would give a limited credential more than it may do itself: open another
// library, or write to repoID through a link that accepts uploads.
func hidesShareLink(c *gin.Context, repoID, permission string) bool {
	if isRepoToken, _ := c.Get("repo_api_token"); isRepoToken == true && c.GetString("repo_api_token_repo_id") != repoID {
		return true
	}
	_, _, canUpload := parseShareLinkPermission(permission)
	return canUpload && contentWriteDenial(c, repoID) != ""
}

func requireShareLinkMutationCredential(c *gin.Context) bool {
	return requireLinkShareMutationCredential(c, apikeys.ScopeReadWrite)
}

func requireUploadLinkMutationCredential(c *gin.Context) bool {
	return requireLinkShareMutationCredential(c, apikeys.ScopeReadWrite)
}

func requireFileShareMutationCredential(c *gin.Context) bool {
	return requireLinkShareMutationCredential(c, apikeys.ScopeAdmin)
}
