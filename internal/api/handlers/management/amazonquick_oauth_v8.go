package management

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const quickOAuthTTL = 20 * time.Minute

var errQuickAccountExists = errors.New("Amazon Quick account or credential file already exists")

type quickOAuthState struct {
	mu    sync.Mutex
	owner *Handler
	login *amazonquick.Login
}

func (h *Handler) startAmazonQuickOAuth(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	metadata := oauthSessionExtraMetadataFromContext(c)
	var targetAuth *coreauth.Auth
	target, targeted := oauthSessionTargetFromContext(c)
	if targeted {
		targetAuth, _ = h.authManager.GetByID(target.AuthID)
		if targetAuth == nil || !strings.EqualFold(targetAuth.Provider, amazonquick.ProviderKey) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Amazon Quick target credential not found"})
			return
		}
		provider := firstNonEmpty(metadataStringValue(targetAuth.Metadata, "quick_provider"), metadataStringValue(targetAuth.Metadata, "quickProvider"), "social")
		if !strings.EqualFold(provider, "social") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Amazon Quick browser sign-in supports social accounts; use import for other accounts"})
			return
		}
		if target.VerifyAfterLogin {
			c.JSON(http.StatusBadRequest, gin.H{"error": "use /credentials/verify after Amazon Quick sign-in"})
			return
		}
	}
	option := func(key, alias string) string {
		var stored map[string]any
		if targetAuth != nil {
			stored = targetAuth.Metadata
		}
		return firstNonEmpty(c.Query(key), metadataStringValue(metadata, key),
			metadataStringValue(stored, key), metadataStringValue(stored, alias))
	}
	explicitProxy := oauthSessionProxyURLFromContext(c)
	effectiveProxy := explicitProxy
	if effectiveProxy == "" && targetAuth != nil {
		effectiveProxy = firstNonEmpty(targetAuth.ProxyURL, metadataStringValue(targetAuth.Metadata, "proxy_url"))
	}
	if cfg := h.configSnapshot(); effectiveProxy == "" && cfg != nil {
		effectiveProxy = cfg.ProxyURL
	}
	login, errLogin := amazonquick.NewLogin(option("stage", "stage"), option("region", "region"), effectiveProxy)
	if errLogin != nil {
		writeQuickOAuthError(c, errLogin)
		return
	}
	flow := &quickOAuthState{owner: h, login: login}
	flow.mu.Lock()
	defer flow.mu.Unlock()
	if !registerQuickOAuth(flow, explicitProxy) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many pending Amazon Quick sign-ins"})
		return
	}

	state := login.State()
	if targeted {
		SetOAuthSessionTarget(state, target)
	}
	response := gin.H{"status": "ok", "state": state, "stage": "discovery", "url": login.DiscoveryURL()}
	if targeted {
		response["target_auth_id"] = target.AuthID
	}
	issuer, tenant := option("issuer_url", "issuerUrl"), option("tenant_url", "tenantUrl")
	if issuer != "" || (tenant != "" && !targeted) {
		authorize, errAuthorize := login.Authorize(c.Request.Context(), tenant, issuer, option("idc_region", "idcRegion"))
		if errAuthorize != nil {
			CancelOAuthSession(state)
			writeQuickOAuthError(c, errAuthorize)
			return
		}
		if !IsOAuthSessionPending(state, amazonquick.ProviderKey) {
			c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is no longer pending"})
			return
		}
		response["stage"], response["url"] = "authorize", authorize
	}
	c.JSON(http.StatusOK, response)
}

func registerQuickOAuth(flow *quickOAuthState, proxy string) bool {
	now := time.Now()
	oauthSessions.mu.Lock()
	defer oauthSessions.mu.Unlock()
	oauthSessions.purgeExpiredLocked(now)
	state := flow.login.State()
	if _, exists := oauthSessions.sessions[state]; exists {
		return false
	}
	count := 0
	for _, session := range oauthSessions.sessions {
		if session.Quick != nil && session.Quick.owner == flow.owner {
			count++
		}
	}
	if count >= 64 {
		return false
	}
	oauthSessions.sessions[state] = oauthSession{
		Provider: amazonquick.ProviderKey, Source: oauthSessionSourceBuiltin, ProxyURL: proxy, Quick: flow,
		CreatedAt: now, ExpiresAt: now.Add(quickOAuthTTL),
	}
	return true
}

func writeQuickOAuthError(c *gin.Context, err error) {
	c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway), gin.H{"error": err.Error()})
}

func readQuickBody(c *gin.Context, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	if err == nil {
		return raw, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
	} else {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
	}
	return nil, false
}

// AmazonQuickOAuthDiscovery accepts a browser's loopback discovery URL.
func (h *Handler) AmazonQuickOAuthDiscovery(c *gin.Context) {
	h.amazonQuickOAuthStep(c, true)
}

// AmazonQuickOAuthComplete exchanges a browser's loopback authorization code.
func (h *Handler) AmazonQuickOAuthComplete(c *gin.Context) {
	h.amazonQuickOAuthStep(c, false)
}

func (h *Handler) amazonQuickOAuthStep(c *gin.Context, discover bool) {
	c.Header("Cache-Control", "no-store")
	raw, ok := readQuickBody(c, 32<<10)
	if !ok {
		return
	}
	var input struct {
		State       string `json:"state"`
		CallbackURL string `json:"callback_url"`
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(raw, &input); err != nil || strings.TrimSpace(input.State) == "" || ValidateOAuthState(input.State) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or missing Amazon Quick sign-in state"})
		return
	}
	session, exists := oauthSessions.Get(input.State)
	if !exists || session.Provider != amazonquick.ProviderKey || (session.Quick != nil && session.Quick.owner != h) {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown or expired Amazon Quick sign-in"})
		return
	}
	flow := session.Quick
	if flow == nil || !flow.mu.TryLock() {
		c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is not pending or is already being processed"})
		return
	}
	defer flow.mu.Unlock()
	if !IsOAuthSessionPending(input.State, amazonquick.ProviderKey) {
		c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is no longer pending"})
		return
	}
	ctx := c.Request.Context()
	if discover {
		authorize, errAuthorize := flow.login.Discover(ctx, input.CallbackURL)
		if errAuthorize != nil {
			writeQuickOAuthError(c, errAuthorize)
			return
		}
		if !IsOAuthSessionPending(input.State, amazonquick.ProviderKey) {
			c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is no longer pending"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "state": input.State, "stage": "authorize", "url": authorize})
		return
	}
	account, errAccount := flow.login.Complete(ctx, input.RedirectURL)
	if errAccount != nil {
		if clienterror.HTTPStatusFromErrorOr(errAccount, http.StatusBadGateway) != http.StatusBadRequest {
			SetOAuthSessionError(input.State, errAccount.Error())
		}
		writeQuickOAuthError(c, errAccount)
		return
	}

	h.v8AuthUploadMu.Lock()
	defer h.v8AuthUploadMu.Unlock()
	if ctx.Err() != nil || !IsOAuthSessionPending(input.State, amazonquick.ProviderKey) {
		c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is no longer pending"})
		return
	}
	if target, targeted := GetOAuthSessionTarget(input.State); targeted {
		existing, found := h.authManager.GetByID(target.AuthID)
		if !found || !prepareQuickOAuthRecovery(existing, account) {
			SetOAuthSessionError(input.State, "Authenticated Amazon Quick account does not match target credential")
			c.JSON(http.StatusConflict, gin.H{"error": "Authenticated Amazon Quick account does not match target credential"})
			return
		}
		if errEndpoint := amazonquick.PreserveWebSocketSettings(existing, account); errEndpoint != nil {
			SetOAuthSessionError(input.State, errEndpoint.Error())
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": errEndpoint.Error()})
			return
		}
		// Keep the generic metadata merge from restoring a previous grant under legacy keys.
		for alias, canonical := range map[string]string{
			"accessToken": "access_token", "access": "access_token", "idToken": "id_token",
			"refreshToken": "refresh_token", "refresh": "refresh_token",
			"expires_at": "expires", "expiresAt": "expires",
		} {
			if _, present := existing.Metadata[alias]; present {
				account.Metadata[alias] = account.Metadata[canonical]
			}
		}
	} else {
		if errNew := h.checkNewQuickAccount(account); errNew != nil {
			SetOAuthSessionError(input.State, errNew.Error())
			writeQuickSaveError(c, errNew)
			return
		}
		if session.ProxyURL == "" {
			candidates, _ := h.quickProxyCandidates(false)
			applySessionProxyToAuthRecord(account, h.nextQuickProxy(candidates))
		}
	}
	if _, saved := h.commitAndCompleteBuiltinOAuthSession(ctx, input.State, amazonquick.ProviderKey, session.ProxyURL, account,
		"Failed to save Amazon Quick credential", true); !saved {
		if completed, ok := oauthSessions.Get(input.State); ok && completed.Status != "" {
			c.JSON(http.StatusConflict, gin.H{"error": completed.Status})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "Amazon Quick sign-in is no longer pending"})
		return
	}
	completed, _ := oauthSessions.Get(input.State)
	h.writeCompletedOAuthStatus(c, input.State, completed)
}

// prepareQuickOAuthRecovery preserves the imported account ID once the newly
// authenticated identity is independently matched in the same tenant.
func prepareQuickOAuthRecovery(existing, account *coreauth.Auth) bool {
	if !amazonquick.SameAccount(existing, account) {
		return false
	}
	read := func(a *coreauth.Auth, key, alias string) string {
		return firstNonEmpty(metadataStringValue(a.Metadata, key), metadataStringValue(a.Metadata, alias))
	}
	identityVerified := false
	for _, keys := range [][2]string{{"email", "email"}, {"actor_arn", "actorArn"}} {
		stored, signedIn := read(existing, keys[0], keys[1]), read(account, keys[0], keys[1])
		if stored == "" || signedIn == "" {
			continue
		}
		if !strings.EqualFold(stored, signedIn) {
			return false
		}
		identityVerified = true
	}
	if identityVerified {
		_, storedID := authIdentityEmailAndAccountID(existing)
		if storedID = firstNonEmpty(storedID, metadataStringValue(existing.Metadata, "accountId")); storedID != "" {
			account.Metadata["account_id"] = storedID
		}
	}
	if device := read(existing, "device_id", "deviceId"); device != "" {
		account.Metadata["device_id"] = device
	}
	return true
}

// checkNewQuickAccount runs under v8AuthUploadMu to avoid racing an upload or another import.
func (h *Handler) checkNewQuickAccount(account *coreauth.Auth) error {
	for _, existing := range h.authManager.List() {
		if strings.EqualFold(existing.ID, account.ID) || strings.EqualFold(existing.FileName, account.FileName) || amazonquick.SameAccount(existing, account) {
			return errQuickAccountExists
		}
	}
	dir := h.currentHandlerAuthDir()
	if dir == "" {
		return errors.New("auth-dir is not configured")
	}
	if _, err := os.Lstat(filepath.Join(dir, account.FileName)); err == nil {
		return errQuickAccountExists
	} else if !os.IsNotExist(err) {
		return errors.New("could not check Amazon Quick credential destination")
	}
	return nil
}

func writeQuickSaveError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, errQuickAccountExists) {
		status = http.StatusConflict
	}
	c.JSON(status, gin.H{"error": err.Error()})
}
