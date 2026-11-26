package management

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

func parseQuickImport(raw []byte) ([]*coreauth.Auth, string, error) {
	var legacy struct {
		Text      *string `json:"text"`
		ProxyMode string  `json:"proxy_mode"`
		ProxyURL  string  `json:"proxy_url"`
	}
	mode, proxy := "", ""
	if json.Unmarshal(raw, &legacy) == nil && legacy.Text != nil {
		raw = []byte(*legacy.Text)
		mode = strings.ToLower(strings.TrimSpace(legacy.ProxyMode))
		proxy = strings.TrimSpace(legacy.ProxyURL)
		switch mode {
		case "", "none", "auto":
			if proxy != "" {
				return nil, "", errors.New("proxy_url requires manual proxy mode")
			}
		case "manual":
			if validated, err := validateOAuthSessionProxyURL(proxy); err != nil || validated == "" {
				return nil, "", errors.New("manual proxy mode requires a valid proxy_url")
			}
		default:
			return nil, "", errors.New("proxy_mode must be auto, manual, or none")
		}
	}
	accounts, errParse := amazonquick.ParseAccountImport(raw)
	if errParse != nil {
		return nil, "", errParse
	}
	for i, account := range accounts {
		switch mode {
		case "none", "auto":
			setQuickCredentialProxy(account, "")
		case "manual":
			applySessionProxyToAuthRecord(account, proxy)
		default:
			if account.ProxyURL != "" {
				setting, errProxy := proxyutil.Parse(account.ProxyURL)
				_, errValidate := validateOAuthSessionProxyURL(account.ProxyURL)
				if errProxy != nil || (setting.Mode != proxyutil.ModeDirect && errValidate != nil) {
					return nil, "", fmt.Errorf("account %d: invalid proxy_url", i+1)
				}
			}
		}
		if errWeight := coreauth.ValidateAuthWeight(account); errWeight != nil {
			return nil, "", fmt.Errorf("account %d: invalid credential weight", i+1)
		}
	}
	return accounts, mode, nil
}

func (h *Handler) importAmazonQuickAccounts(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	raw, ok := readQuickBody(c, 4<<20)
	if !ok {
		return
	}
	accounts, mode, errParse := parseQuickImport(raw)
	if errParse != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errParse.Error()})
		return
	}
	ctx := c.Request.Context()
	h.v8AuthUploadMu.Lock()
	defer h.v8AuthUploadMu.Unlock()
	var candidates []string
	if mode == "" || mode == "auto" {
		var errCandidates error
		candidates, errCandidates = h.quickProxyCandidates(mode == "auto")
		if mode == "auto" {
			if errCandidates != nil {
				quickPoolError(c, http.StatusInternalServerError, errCandidates)
				return
			}
			if len(candidates) == 0 {
				c.JSON(http.StatusConflict, gin.H{"error": "no verified proxies; check the pool first"})
				return
			}
		}
	}
	files := make([]string, 0, len(accounts))
	failed := make([]gin.H, 0)
	for i, account := range accounts {
		if ctx.Err() != nil {
			failed = append(failed, gin.H{"account": i + 1, "error": "request cancelled"})
			continue
		}
		if errNew := h.checkNewQuickAccount(account); errNew != nil {
			failed = append(failed, gin.H{"account": i + 1, "error": errNew.Error()})
			continue
		}
		if account.ProxyURL == "" {
			applySessionProxyToAuthRecord(account, h.nextQuickProxy(candidates))
		}
		path, errSave := h.saveTokenRecord(ctx, account)
		if path != "" {
			files = append(files, account.FileName)
		}
		if errSave != nil || path == "" {
			message := "failed to save Amazon Quick credential"
			if path != "" {
				message = "credential saved, but runtime adoption failed"
			}
			failed = append(failed, gin.H{"account": i + 1, "error": message})
		}
	}
	if len(failed) > 0 {
		c.JSON(http.StatusMultiStatus, gin.H{"status": "partial", "imported": len(files), "files": files, "failed": failed})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "imported": len(files), "files": files})
}
