package management

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

var errQuickProxyUnchanged = errors.New("Amazon Quick proxy remains unchanged")

func quickAssignable(auth *coreauth.Auth) bool {
	return auth != nil && strings.EqualFold(auth.Provider, amazonquick.ProviderKey) &&
		auth.AuthSourceKind() != coreauth.AuthSourceConfig && !coreauth.IsPluginVirtualAuth(auth)
}

func quickCredentialProxy(auth *coreauth.Auth) string {
	return firstNonEmpty(auth.ProxyURL, metadataStringValue(auth.Metadata, "proxy_url"), metadataStringValue(auth.Metadata, "proxyUrl"),
		metadataStringValue(auth.Metadata, "proxy-url"))
}

func (h *Handler) quickProxyAccounts() []*coreauth.Auth {
	var out []*coreauth.Auth
	for _, auth := range h.authManager.List() {
		if quickAssignable(auth) {
			out = append(out, auth)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (h *Handler) ListAmazonQuickProxyAccounts(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	result := make([]gin.H, 0)
	for _, auth := range h.quickProxyAccounts() {
		proxy := quickCredentialProxy(auth)
		if setting, _ := proxyutil.Parse(proxy); setting.Mode == proxyutil.ModeDirect {
			proxy = "direct"
		} else {
			proxy = proxyutil.Redact(proxy)
		}
		result = append(result, gin.H{"auth_index": auth.EnsureIndex(), "file": auth.FileName, "proxy_url": proxy})
	}
	c.JSON(http.StatusOK, gin.H{"accounts": result})
}

func (h *Handler) ApplyAmazonQuickProxies(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	raw, ok := readQuickBody(c, 8192)
	if !ok {
		return
	}
	var input struct {
		All       bool   `json:"all"`
		AuthIndex string `json:"auth_index"`
		Mode      string `json:"mode"`
		ProxyURL  string `json:"proxy_url"`
		ProxyID   string `json:"proxy_id"`
		Replace   bool   `json:"replace"`
	}
	if len(strings.TrimSpace(string(raw))) != 0 && json.Unmarshal(raw, &input) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy assignment body"})
		return
	}
	index := strings.TrimSpace(input.AuthIndex)
	if input.All == (index != "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "select all or a single auth_index"})
		return
	}
	mode := strings.ToLower(firstNonEmpty(input.Mode, "auto"))
	if index == "" && mode != "auto" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "manual and none modes require an auth_index"})
		return
	}
	var single *coreauth.Auth
	if index != "" {
		single = h.authByIndex(index)
		if !quickAssignable(single) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Amazon Quick credential not found"})
			return
		}
	}
	var candidates []string
	manual := ""
	proxyID := strings.TrimSpace(input.ProxyID)
	proxyURL := strings.TrimSpace(input.ProxyURL)
	switch {
	case mode == "manual" && proxyID != "" && proxyURL == "":
		path, _, errPath := proxypool.Paths(h.currentHandlerAuthDir())
		if errPath != nil {
			quickPoolError(c, http.StatusServiceUnavailable, errPath)
			return
		}
		pool, errLoad := proxypool.Load(path)
		if errLoad != nil {
			quickPoolError(c, http.StatusInternalServerError, errLoad)
			return
		}
		manual = pool.ReadyURL(proxyID)
		if manual == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "selected proxy is no longer verified; refresh the pool"})
			return
		}
	case mode == "manual" && proxyID == "":
		var errManual error
		manual, errManual = proxypool.Normalize(proxyURL)
		if errManual != nil {
			quickPoolError(c, http.StatusBadRequest, errManual)
			return
		}
	case mode == "auto" && proxyURL == "" && proxyID == "":
		var errReady error
		candidates, errReady = h.quickProxyCandidates(true)
		if errReady != nil {
			quickPoolError(c, http.StatusInternalServerError, errReady)
			return
		}
		if len(candidates) == 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "no verified proxies; check the pool first"})
			return
		}
	case mode == "none" && proxyURL == "" && proxyID == "":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid proxy assignment mode, proxy_url, or proxy_id"})
		return
	}

	h.v8AuthUploadMu.Lock()
	defer h.v8AuthUploadMu.Unlock()
	accounts := []*coreauth.Auth{single}
	if single == nil {
		accounts = h.quickProxyAccounts()
	}
	ctx := c.Request.Context()
	updated, skipped := 0, 0
	failed := make([]gin.H, 0)
	for _, target := range accounts {
		changed, committed, errModify := h.authManager.Modify(ctx, target.ID, target.RegistrationEpoch, func(current *coreauth.Auth) error {
			if !quickAssignable(current) {
				return errors.New("credential is no longer an Amazon Quick account")
			}
			old := quickCredentialProxy(current)
			if single == nil && !input.Replace && old != "" {
				return errQuickProxyUnchanged
			}
			proxy := manual
			if mode == "auto" {
				proxy = h.nextQuickProxy(candidates)
			}
			if old == proxy {
				return errQuickProxyUnchanged
			}
			setQuickCredentialProxy(current, proxy)
			return nil
		})
		if errors.Is(errModify, errQuickProxyUnchanged) {
			skipped++
			continue
		}
		if errModify != nil || !committed || changed == nil {
			failed = append(failed, gin.H{"auth_index": target.EnsureIndex(), "error": "proxy assignment was not saved"})
			continue
		}
		updated++
		if h.postAuthPersistHook != nil {
			if errHook := h.postAuthPersistHook(ctx, changed); errHook != nil {
				failed = append(failed, gin.H{"auth_index": target.EnsureIndex(), "error": "proxy saved, but runtime adoption failed"})
			}
		}
	}
	status := http.StatusOK
	if len(failed) != 0 {
		status = http.StatusMultiStatus
	}
	c.JSON(status, gin.H{"updated": updated, "skipped": skipped, "failed": failed})
}

func setQuickCredentialProxy(auth *coreauth.Auth, proxy string) {
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	delete(auth.Metadata, "proxyUrl")
	delete(auth.Metadata, "proxy-url")
	if proxy == "" {
		delete(auth.Metadata, "proxy_url")
	} else {
		auth.Metadata["proxy_url"] = proxy
	}
	auth.ProxyURL = proxy
	auth.UpdatedAt = time.Now()
}
