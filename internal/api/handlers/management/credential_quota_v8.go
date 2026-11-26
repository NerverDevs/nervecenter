package management

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
)

// GetCredentialQuotaV8 reads native provider quota without changing credential state.
func (h *Handler) GetCredentialQuotaV8(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	index := strings.TrimSpace(c.Query("auth_index"))
	if index == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index is required"})
		return
	}
	auth := h.authByIndex(index)
	if auth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
		return
	}
	quota, errFetch := amazonquick.FetchQuota(c.Request.Context(), h.configSnapshot(), auth)
	if errFetch != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errFetch, http.StatusBadGateway), gin.H{"error": errFetch.Error()})
		return
	}
	c.JSON(http.StatusOK, quota)
}
