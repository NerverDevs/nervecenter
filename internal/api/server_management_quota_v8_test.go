package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"golang.org/x/crypto/bcrypt"
)

type quotaRoundTripper func(*http.Request) (*http.Response, error)

func (trip quotaRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return trip(r) }

func TestManagementV8AmazonQuickQuotaIsReadOnly(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	cfg := &config.Config{AuthDir: t.TempDir()}
	hash, errHash := bcrypt.GenerateFromPassword([]byte("management-fixture"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatal(errHash)
	}
	cfg.RemoteManagement.SecretKey = string(hash)
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(cfg.AuthDir)
	manager := coreauth.NewManager(store, nil, nil)
	register := func(id, provider string, metadata map[string]any) string {
		t.Helper()
		auth, err := manager.Register(context.Background(), &coreauth.Auth{
			ID: id, FileName: id, Provider: provider, Metadata: metadata,
		})
		if err != nil {
			t.Fatal(err)
		}
		return auth.EnsureIndex()
	}
	index := register("quick.json", "amazonquick", map[string]any{
		"type": "amazonquick", "tenant_url": "https://fixture.quick.aws.com", "access_token": "access-fixture",
		"refresh_token": "refresh-fixture", "expired": "2090-01-01T00:00:00Z",
	})
	other := register("other.json", "gemini", map[string]any{"type": "gemini", "access_token": "other-fixture"})
	authPath := filepath.Join(cfg.AuthDir, "quick.json")
	before, errRead := os.ReadFile(authPath)
	if errRead != nil {
		t.Fatal(errRead)
	}

	var calls atomic.Int32
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	http.DefaultTransport = quotaRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != "https://fixture.quick.aws.com/integration/quick-work/qbs-event" || r.Header.Get("Authorization") != "Bearer access-fixture" {
			t.Error("unexpected upstream credential or request target")
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"subscription":{"subscription_type":"FREE"},"session":{"used":0,"limit":5}}`)),
		}, nil
	})

	h := management.NewHandlerWithoutConfigFilePath(cfg, manager)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	const route = "/v8/management/credentials/quota"
	request := func(method, path string, authorized bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if authorized {
			req.Header.Set("Authorization", "Bearer management-fixture")
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: status=%d, want %d: %s", method, path, rec.Code, status, rec.Body)
		}
		return rec
	}
	request(http.MethodGet, route+"?auth_index="+index, false, http.StatusUnauthorized)
	request(http.MethodGet, route, true, http.StatusBadRequest)
	request(http.MethodGet, route+"?auth_index=missing", true, http.StatusNotFound)
	request(http.MethodGet, route+"?auth_index="+other, true, http.StatusNotImplemented)
	request(http.MethodGet, "/v0/management/credentials/quota?auth_index="+index, true, http.StatusNotFound)
	request(http.MethodDelete, route+"?auth_index="+index, true, http.StatusNotFound)
	rec := request(http.MethodGet, route+"?auth_index="+index, true, http.StatusOK)
	body := rec.Body.Bytes()
	if rec.Header().Get("Cache-Control") != "no-store" || ojson.GetBytes(body, "subscription.plan").String() != "Free" ||
		ojson.GetBytes(body, "groups.0.buckets.0.remainingFraction").Float() != 1 || strings.Contains(string(body), "-fixture") {
		t.Fatal("invalid native quota response")
	}
	after, errAfter := os.ReadFile(authPath)
	if errAfter != nil || !bytes.Equal(before, after) || calls.Load() != 1 {
		t.Fatalf("unexpected credential write or upstream call: err=%v, calls=%d", errAfter, calls.Load())
	}
}
