package v2

import (
	"net/http"

	"github.com/Sesame-Disk/sesamefs/internal/apikeys"
	"github.com/gin-gonic/gin"
)

const (
	errInsufficientAPIKeyScope = "insufficient api key scope"
	errRepoAPITokenShareDenied = "repo API tokens cannot manage links or shares"
)

// requireLinkShareMutationCredential enforces the credential ceiling for
// upload-link and file-share mutations.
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

func requireUploadLinkMutationCredential(c *gin.Context) bool {
	return requireLinkShareMutationCredential(c, apikeys.ScopeReadWrite)
}

func requireFileShareMutationCredential(c *gin.Context) bool {
	return requireLinkShareMutationCredential(c, apikeys.ScopeAdmin)
}
