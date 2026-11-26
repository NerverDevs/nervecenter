package management

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAmazonQuickProxyCheckPreservesConcurrentImportsAndCancels(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: filepath.Join(t.TempDir(), "auths")}, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	h.quickProxyPool.probe = func(ctx context.Context, _ string) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r := gin.New()
	r.POST("/import", h.ImportAmazonQuickProxies)
	r.POST("/test", h.TestAmazonQuickProxies)
	r.GET("/", h.GetAmazonQuickProxyPool)
	call := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body)).WithContext(ctx)
		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, req)
		return resp
	}
	ctx := t.Context()
	if res := call(ctx, http.MethodPost, "/import", `{"text":"first.example.test:80"}`); res.Code != http.StatusOK {
		t.Fatalf("initial import failed: %s", res.Body)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call(ctx, http.MethodPost, "/test", "") }()
	select {
	case <-entered:
	case res := <-done:
		t.Fatalf("check failed to start: %s", res.Body)
	}
	duplicate := call(ctx, http.MethodPost, "/test", "")
	imported := call(ctx, http.MethodPost, "/import", `{"text":"second.example.test:80"}`)
	close(release)
	result := <-done
	if duplicate.Code != http.StatusConflict || imported.Code != http.StatusOK || result.Code != http.StatusOK ||
		ojson.GetBytes(result.Body.Bytes(), "total").Int() != 2 || ojson.GetBytes(result.Body.Bytes(), "ready").Int() != 1 {
		t.Fatal("a proxy check blocked import or replaced concurrent pool changes")
	}
	before := call(ctx, http.MethodGet, "/", "").Body.Bytes()
	cancelEntered := make(chan struct{}, 2)
	h.quickProxyPool.probe = func(ctx context.Context, _ string) error {
		cancelEntered <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { done <- call(requestCtx, http.MethodPost, "/test", "") }()
	select {
	case <-cancelEntered:
	case res := <-done:
		t.Fatalf("cancel test failed to start: %s", res.Body)
	}
	cancel()
	result = <-done
	after := call(ctx, http.MethodGet, "/", "").Body.Bytes()
	if result.Code != http.StatusRequestTimeout || !bytes.Equal(before, after) {
		t.Fatal("a cancelled proxy check changed the saved pool")
	}
}
