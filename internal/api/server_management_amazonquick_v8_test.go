package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"golang.org/x/crypto/bcrypt"
)

const (
	quickAuthURL   = "/v8/management/oauth/auth-url?provider=amazonquick"
	quickDiscovery = "/v8/management/oauth/amazonquick/discovery"
	quickComplete  = "/v8/management/oauth/amazonquick/complete"
	quickImport    = "/v8/management/oauth/import?provider=amazonquick"
	quickLoopback  = "http://127.0.0.1:18080"
	quickTenant    = "https://test.prod.plato.ai.aws.dev"
	quickIssuer    = "https://identitycenter.amazonaws.com/ssoins-test"
)

func quickTestServer(t *testing.T) (*Server, *coreauth.Manager, string) {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &config.Config{AuthDir: t.TempDir()}
	hash, err := bcrypt.GenerateFromPassword([]byte("management-fixture"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RemoteManagement.SecretKey = string(hash)
	previous := sdkauth.GetTokenStore()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	sdkauth.RegisterTokenStore(store)
	t.Cleanup(func() { sdkauth.RegisterTokenStore(previous) })
	manager := coreauth.NewManager(store, nil, nil)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: management.NewHandlerWithoutConfigFilePath(cfg, manager)}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	return s, manager, cfg.AuthDir
}

func quickManagementRequest(s *Server, method, path string, body []byte, authorized bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	if authorized {
		req.Header.Set("Authorization", "Bearer management-fixture")
	}
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

func quickRequest(t *testing.T, s *Server, method, path string, body []byte, status int) []byte {
	t.Helper()
	rec := quickManagementRequest(s, method, path, body, true)
	if rec.Code != status {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, status, rec.Body)
	}
	return rec.Body.Bytes()
}

func quickJSON(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func quickAuthRedirect(t *testing.T, state, field, callback string) []byte {
	t.Helper()
	return quickJSON(t, map[string]string{"state": state, field: callback})
}

func quickFixtureResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func quickMockUpstream(t *testing.T, fn quotaRoundTripper) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = fn
	t.Cleanup(func() { http.DefaultTransport = original })
}

func TestManagementV8AmazonQuickDiscoveryAndAuthorization(t *testing.T) {
	s, manager, dir := quickTestServer(t)
	assigned := seedVerifiedQuickProxy(t, dir)
	quickRequest(t, s, http.MethodPatch, quickPoolPath+"/settings", []byte(`{"auto_assign":true}`), http.StatusOK)
	if rec := quickManagementRequest(s, http.MethodPost, quickDiscovery, []byte(`{}`), false); rec.Code != http.StatusUnauthorized {
		t.Fatal("discovery route is not protected by management authentication")
	}
	quickRequest(t, s, http.MethodPost, "/v0/management/oauth/amazonquick/discovery", []byte(`{}`), http.StatusNotFound)
	var challenge string
	var calls []string
	quickMockUpstream(t, func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		calls = append(calls, r.URL.String())
		if r.Method != http.MethodPost {
			t.Error("unexpected upstream method")
		}
		switch r.URL.String() {
		case "https://oidc.us-west-2.amazonaws.com/client/register":
			if ojson.GetBytes(body, "issuerUrl").String() != quickIssuer || ojson.GetBytes(body, "redirectUris.0").String() != quickLoopback {
				t.Error("registration did not use the discovered issuer and fixed callback")
			}
			return quickFixtureResponse(`{"clientId":"fixture-client","clientSecret":"fixture-client-secret"}`), nil
		case "https://oidc.us-west-2.amazonaws.com/token":
			sum := sha256.Sum256([]byte(ojson.GetBytes(body, "codeVerifier").String()))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || ojson.GetBytes(body, "code").String() != "fixture-code" ||
				ojson.GetBytes(body, "grantType").String() != "authorization_code" || ojson.GetBytes(body, "clientSecret").String() != "fixture-client-secret" {
				t.Error("token exchange did not preserve PKCE or authorization code")
			}
			return quickFixtureResponse(`{"accessToken":"fixture-access-secret","refreshToken":"fixture-refresh-secret","expiresIn":3600}`), nil
		case quickTenant + "/integration/quick-work/user-info":
			if r.Header.Get("Authorization") != "Bearer fixture-access-secret" {
				t.Error("user-info did not use the new access token")
			}
			return quickFixtureResponse(`{"userInfo":{"email":"login@example.test","userArn":"arn:aws:quicksight:us-west-2:123456789012:user/test"}}`), nil
		default:
			t.Errorf("unexpected upstream target: %s", r.URL)
			return quickFixtureResponse(`{}`), nil
		}
	})
	start := quickRequest(t, s, http.MethodGet, quickAuthURL, nil, http.StatusOK)
	state := ojson.GetBytes(start, "state").String()
	discoveryURL, err := url.Parse(ojson.GetBytes(start, "url").String())
	if err != nil || discoveryURL.Host != "quick.aws.com" || state == "" || ojson.GetBytes(start, "stage").String() != "discovery" {
		t.Fatal("expected AWS discovery URL and nonempty session state")
	}
	nonce := strings.Split(discoveryURL.Query().Get("qwSurface"), ":")[1]
	q := url.Values{"tenantUrl": {quickTenant}, "issuerUrl": {quickIssuer}, "idcRegion": {"us-west-2"}}
	redirect := quickLoopback + "?" + url.Values{"state": {state}, "code": {"fixture-code"}}.Encode()
	quickRequest(t, s, http.MethodPost, quickComplete, quickAuthRedirect(t, state, "redirect_url", redirect), http.StatusBadRequest)
	quickRequest(t, s, http.MethodPost, quickDiscovery, quickAuthRedirect(t, state, "callback_url", quickLoopback+"/cb?"+q.Encode()), http.StatusBadRequest)
	q.Set("nonce", nonce)
	quickRequest(t, s, http.MethodPost, quickDiscovery, quickAuthRedirect(t, state, "callback_url", "http://wrong.example.test:18080/cb?"+q.Encode()), http.StatusBadRequest)
	if len(calls) != 0 || len(manager.List()) != 0 {
		t.Fatal("invalid callbacks made upstream requests or changed auth state")
	}
	body := quickRequest(t, s, http.MethodPost, quickDiscovery, quickAuthRedirect(t, state, "callback_url", quickLoopback+"/cb?"+q.Encode()), http.StatusOK)
	authorize, err := url.Parse(ojson.GetBytes(body, "url").String())
	if err != nil || authorize.Host != "oidc.us-west-2.amazonaws.com" || authorize.Query().Get("state") != state ||
		authorize.Query().Get("code_challenge_method") != "S256" || strings.Contains(string(body), "fixture-client-secret") {
		t.Fatal("invalid authorization URL or credential leaked in response")
	}
	challenge = authorize.Query().Get("code_challenge")
	quickRequest(t, s, http.MethodPost, quickComplete, quickAuthRedirect(t, state, "redirect_url", quickLoopback+"?code=fixture-code"), http.StatusBadRequest)
	quickRequest(t, s, http.MethodPost, "/v8/management/oauth/callback", quickAuthRedirect(t, state, "redirect_url", redirect), http.StatusConflict)
	finished := quickRequest(t, s, http.MethodPost, quickComplete, quickAuthRedirect(t, state, "redirect_url", redirect), http.StatusOK)
	id := ojson.GetBytes(finished, "auth_id").String()
	if id == "" || !ojson.GetBytes(finished, "saved").Bool() || !ojson.GetBytes(finished, "adopted").Bool() || strings.Contains(string(finished), "-secret") {
		t.Fatalf("unexpected completion status: %s", finished)
	}
	stored, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || ojson.GetBytes(stored, "type").String() != "amazonquick" || ojson.GetBytes(stored, "refresh_token").String() != "fixture-refresh-secret" ||
		ojson.GetBytes(stored, "proxy_url").String() != assigned {
		t.Fatal("provider credential and selected proxy were not persisted")
	}
	quickRequest(t, s, http.MethodPost, quickComplete, quickAuthRedirect(t, state, "redirect_url", redirect), http.StatusConflict)
	if status := quickRequest(t, s, http.MethodGet, "/v8/management/oauth/status?state="+state, nil, http.StatusOK); !bytes.Equal(status, finished) {
		t.Fatal("OAuth status did not confirm the completed login")
	}
	if len(calls) != 3 || len(manager.List()) != 1 {
		t.Fatal("expected one registration, token exchange, profile query and saved credential")
	}
}

func TestManagementV8AmazonQuickTargetedLoginAndCancellation(t *testing.T) {
	s, manager, dir := quickTestServer(t)
	const id = "amazonquick-legacy.json"
	legacy, err := manager.Register(context.Background(), &coreauth.Auth{
		ID: id, FileName: id, Provider: "amazonquick", Metadata: map[string]any{
			"type": "amazonquick", "email": "old@example.test", "account_id": "imported-stable-id",
			"tenant_url": quickTenant, "issuer_url": quickIssuer, "access_token": "old-access", "prefix": "legacy",
			"idToken": "stale-id", "device_id": "existing-device",
			"wsHost": "chat.quick.aws.com", "ws_path": "/custom-chat",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	user := "other@example.test"
	entered := make(chan struct{})
	release := make(chan struct{})
	block := false
	quickMockUpstream(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/client/register":
			return quickFixtureResponse(`{"clientId":"fixture-client"}`), nil
		case "/token":
			if block {
				close(entered)
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			return quickFixtureResponse(`{"accessToken":"new-access","refreshToken":"new-refresh","expiresIn":3600}`), nil
		case "/integration/quick-work/user-info":
			return quickFixtureResponse(`{"email":"` + user + `"}`), nil
		default:
			t.Error("unexpected upstream target")
			return quickFixtureResponse(`{}`), nil
		}
	})
	start := func() (string, []byte) {
		t.Helper()
		b := quickRequest(t, s, http.MethodGet, quickAuthURL+"&auth_index="+legacy.EnsureIndex(), nil, http.StatusOK)
		state := ojson.GetBytes(b, "state").String()
		if ojson.GetBytes(b, "stage").String() != "authorize" || ojson.GetBytes(b, "target_auth_id").String() != id || state == "" {
			t.Fatal("existing tenant did not use the direct authorization path")
		}
		return state, quickAuthRedirect(t, state, "redirect_url", quickLoopback+"?code=fixture-code&state="+state)
	}
	_, callback := start()
	quickRequest(t, s, http.MethodPost, quickComplete, callback, http.StatusConflict)
	stored, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || ojson.GetBytes(stored, "access_token").String() != "old-access" || len(manager.List()) != 1 {
		t.Fatal("mismatched authorization changed the target or created a credential")
	}

	block = true
	user = "old@example.test"
	state, callback := start()
	result := make(chan int, 1)
	go func() { result <- quickManagementRequest(s, http.MethodPost, quickComplete, callback, true).Code }()
	select {
	case <-entered:
	case status := <-result:
		t.Fatalf("login did not reach the token exchange, status %d", status)
	}
	cancelled := quickRequest(t, s, http.MethodDelete, "/v8/management/oauth/session?state="+state, nil, http.StatusOK)
	close(release)
	if status := <-result; status != http.StatusConflict || !ojson.GetBytes(cancelled, "cancelled").Bool() {
		t.Fatal("cancellation did not prevent credential commit")
	}
	after, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || !bytes.Equal(after, stored) {
		t.Fatal("cancelled authorization changed the target credential")
	}

	block = false
	_, callback = start()
	b := quickRequest(t, s, http.MethodPost, quickComplete, callback, http.StatusOK)
	updated, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || ojson.GetBytes(b, "auth_id").String() != id || !ojson.GetBytes(b, "adopted").Bool() || len(manager.List()) != 1 ||
		ojson.GetBytes(updated, "access_token").String() != "new-access" || ojson.GetBytes(updated, "prefix").String() != "legacy" ||
		ojson.GetBytes(updated, "account_id").String() != "imported-stable-id" ||
		ojson.GetBytes(updated, "ws_host").String() != "chat.quick.aws.com" || ojson.GetBytes(updated, "ws_path").String() != "/custom-chat" ||
		ojson.GetBytes(updated, "idToken").String() == "stale-id" || ojson.GetBytes(updated, "device_id").String() != "existing-device" {
		t.Fatal("matching relogin did not update only the existing credential and retain routing settings")
	}
}

func TestManagementV8AmazonQuickBatchImport(t *testing.T) {
	s, manager, dir := quickTestServer(t)
	quickMockUpstream(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("import unexpectedly reached an upstream: %s", r.URL.Host)
		return quickFixtureResponse(`{}`), nil
	})
	const account = `{"email":"import@example.test","tenantUrl":"` + quickTenant + `","accessToken":"import-access-secret","refreshToken":"import-refresh-secret","clientSecret":"import-client-secret"}`
	if rec := quickManagementRequest(s, http.MethodPost, quickImport, []byte(account), false); rec.Code != http.StatusUnauthorized {
		t.Fatal("unauthenticated import was accepted")
	}
	quickRequest(t, s, http.MethodPost, quickImport, []byte(`{"accounts":[`+account+`,{"email":"missing@example.test"}]}`), http.StatusBadRequest)
	quickRequest(t, s, http.MethodPost, quickImport, bytes.Repeat([]byte{' '}, (4<<20)+1), http.StatusRequestEntityTooLarge)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || len(manager.List()) != 0 {
		t.Fatal("invalid batch produced on-disk or runtime credentials")
	}
	legacy, err := manager.Register(context.Background(), &coreauth.Auth{
		ID: "amazonquick-existing.json", FileName: "amazonquick-existing.json", Provider: "amazonquick",
		Metadata: map[string]any{"type": "amazonquick", "account_id": "existing@example.test", "tenant_url": quickTenant, "access_token": "keep-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(dir, legacy.ID)
	before, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	overlap := strings.Replace(account, "import@example.test", "existing@example.test", 1)
	payload := quickJSON(t, map[string]string{
		"text": `{"accounts":[` + overlap + `,` + account + `]}`, "proxy_mode": "manual", "proxy_url": "http://user:proxy-secret@example.test:4321",
	})
	body := quickRequest(t, s, http.MethodPost, quickImport, payload, http.StatusMultiStatus)
	id := ojson.GetBytes(body, "files.0").String()
	if ojson.GetBytes(body, "imported").Int() != 1 || ojson.GetBytes(body, "failed.0.account").Int() != 1 || id == "" || strings.Contains(string(body), "-secret") {
		t.Fatalf("unexpected batch result: %s", body)
	}
	stored, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || ojson.GetBytes(stored, "access_token").String() != "import-access-secret" ||
		ojson.GetBytes(stored, "proxy_url").String() != "http://user:proxy-secret@example.test:4321" || len(manager.List()) != 2 {
		t.Fatal("new account was not stored and registered with normalized metadata")
	}
	after, err := os.ReadFile(legacyPath)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatal("import overwrote an existing account")
	}
}
