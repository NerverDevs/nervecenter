package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const quickPoolPath = "/v8/management" + management.AmazonQuickProxyPoolRoute

func TestManagementV8AmazonQuickProxyPoolChecksOnlyQuick(t *testing.T) {
	s, _, dir := quickTestServer(t)
	var calls atomic.Int32
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodConnect || r.Host != "quick.aws.com:443" || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") == "" {
			t.Error("proxy check contacted an unintended target, or sent an unexpected credential")
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(listener.Close)
	upstream, err := url.Parse(listener.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream.User = url.UserPassword("fixture-user", "fixture-proxy-secret")
	payload := quickJSON(t, map[string]string{"text": upstream.String()})
	if r := quickManagementRequest(s, http.MethodPost, quickPoolPath+"/import", payload, false); r.Code != http.StatusUnauthorized {
		t.Fatal("proxy import is not authenticated")
	}
	if r := quickManagementRequest(s, http.MethodGet, quickPoolPath+"/export", nil, false); r.Code != http.StatusUnauthorized {
		t.Fatal("proxy export is not authenticated")
	}
	quickRequest(t, s, http.MethodPost, strings.Replace(quickPoolPath, "/v8/", "/v0/", 1)+"/import", payload, http.StatusNotFound)
	invalid := quickJSON(t, map[string]string{"text": upstream.String() + "\nhttp://other.example.test/private"})
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/import", invalid, http.StatusBadRequest)
	path, _, errPath := proxypool.Paths(dir)
	if errPath != nil {
		t.Fatal(errPath)
	}
	if _, errStat := os.Stat(path); !os.IsNotExist(errStat) {
		t.Fatal("invalid import should not write a pool file")
	}
	body := quickRequest(t, s, http.MethodPost, quickPoolPath+"/import", payload, http.StatusOK)
	if ojson.GetBytes(body, "added").Int() != 1 || ojson.GetBytes(body, "ready").Int() != 0 || calls.Load() != 0 {
		t.Fatal("import must store without initiating a check")
	}
	body = quickRequest(t, s, http.MethodPost, quickPoolPath+"/test", nil, http.StatusOK)
	if calls.Load() != 1 || ojson.GetBytes(body, "proxies.0.status").String() != "unreachable" || strings.Contains(string(body), "fixture-") {
		t.Fatal("unreachable proxy returned a false result or exposed credentials")
	}
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", []byte(`{"all":true}`), http.StatusConflict)
	list := quickManagementRequest(s, http.MethodGet, quickPoolPath, nil, true)
	if list.Code != http.StatusOK || list.Header().Get("Cache-Control") != "no-store" || strings.Contains(list.Body.String(), "fixture-") {
		t.Fatal("proxy list must not include credentials or be cacheable")
	}
	export := quickManagementRequest(s, http.MethodGet, quickPoolPath+"/export", nil, true)
	if export.Code != http.StatusOK || export.Header().Get("Cache-Control") != "no-store" || export.Body.String() != upstream.String()+"\n" {
		t.Fatal("authorized explicit export did not return a noncacheable proxy list")
	}
}

func TestManagementV8AmazonQuickProxyAssignmentPreservesCredentials(t *testing.T) {
	s, manager, dir := quickTestServer(t)
	pool := proxypool.Pool{Proxies: []proxypool.Entry{
		{URL: "http://first:fixture-first@p1.example.test:8080", Check: proxypool.CheckHost, Alive: true, LastTested: "2030-01-01T00:00:00Z", LatencyMS: 1},
		{URL: "socks5://second:fixture-second@p2.example.test:1080", Check: proxypool.CheckHost, Alive: true, LastTested: "2030-01-01T00:00:00Z", LatencyMS: 2},
	}}
	poolFile, _, errPath := proxypool.Paths(dir)
	if errPath != nil {
		t.Fatal(errPath)
	}
	if err := pool.Save(poolFile); err != nil {
		t.Fatal(err)
	}
	register := func(id, provider string, extra map[string]any) *coreauth.Auth {
		t.Helper()
		metadata := map[string]any{"type": provider, "access_token": "access-fixture", "refresh_token": "refresh-fixture", "note": "keep note"}
		for k, v := range extra {
			metadata[k] = v
		}
		a, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, FileName: id, Provider: provider, Metadata: metadata})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := register("a.json", "amazonquick", nil)
	b := register("b.json", "amazonquick", nil)
	manual := register("c.json", "amazonquick", map[string]any{"proxyUrl": "socks5://keep:fixture-keep@manual.example.test:1080"})
	other := register("other.json", "gemini", nil)
	read := func(id string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, id))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	manualBefore, otherBefore := read(manual.ID), read(other.ID)
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", []byte(`{}`), http.StatusBadRequest)
	apply := quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", []byte(`{"all":true}`), http.StatusOK)
	if ojson.GetBytes(apply, "updated").Int() != 2 || ojson.GetBytes(apply, "skipped").Int() != 1 || strings.Contains(string(apply), "fixture-") {
		t.Fatalf("unexpected assignment: %s", apply)
	}
	for i, id := range []string{a.ID, b.ID} {
		raw := read(id)
		live, _ := manager.GetByID(id)
		if live == nil || live.ProxyURL != pool.Proxies[i].URL || ojson.GetBytes(raw, "proxy_url").String() != live.ProxyURL ||
			ojson.GetBytes(raw, "access_token").String() != "access-fixture" || ojson.GetBytes(raw, "refresh_token").String() != "refresh-fixture" ||
			ojson.GetBytes(raw, "note").String() != "keep note" {
			t.Fatal("assignment did not preserve tokens and unrelated fields")
		}
	}
	if !bytes.Equal(read(manual.ID), manualBefore) || !bytes.Equal(read(other.ID), otherBefore) {
		t.Fatal("bulk assignment touched an explicitly configured account or another provider")
	}
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, map[string]string{"auth_index": other.EnsureIndex(), "mode": "none"}), http.StatusNotFound)
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, map[string]string{"auth_index": manual.EnsureIndex(), "mode": "none"}), http.StatusOK)
	if raw := read(manual.ID); ojson.GetBytes(raw, "proxy_url").Exists() || ojson.GetBytes(raw, "proxyUrl").Exists() {
		t.Fatal("clearing a legacy proxy did not remove all aliases")
	}
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, map[string]string{
		"auth_index": a.EnsureIndex(), "mode": "manual", "proxy_url": "http://manual:fixture-manual@override.example.test:99",
	}), http.StatusOK)
	list := quickRequest(t, s, http.MethodGet, quickPoolPath+"/accounts", nil, http.StatusOK)
	if !strings.Contains(string(list), "override.example.test:99") || strings.Contains(string(list), "fixture-") || strings.Contains(string(list), "other.json") {
		t.Fatal("account list did not redact proxy authentication or filter by provider")
	}
	poolView := quickRequest(t, s, http.MethodGet, quickPoolPath, nil, http.StatusOK)
	id := ojson.GetBytes(poolView, "proxies.1.id").String()
	if id == "" || id == ojson.GetBytes(poolView, "proxies.0.id").String() || strings.Contains(string(poolView), "fixture-") {
		t.Fatal("verified proxies must have distinct opaque IDs without authentication details")
	}
	pick := map[string]string{"auth_index": a.EnsureIndex(), "mode": "manual", "proxy_id": id, "proxy_url": "http://other.example.test:99"}
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, pick), http.StatusBadRequest)
	delete(pick, "proxy_url")
	pick["mode"] = "auto"
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, pick), http.StatusBadRequest)
	pick["mode"] = "manual"
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, pick), http.StatusOK)
	picked := read(a.ID)
	if ojson.GetBytes(picked, "proxy_url").String() != pool.Proxies[1].URL || ojson.GetBytes(picked, "refresh_token").String() != "refresh-fixture" {
		t.Fatal("assignment by ID saved the wrong proxy or modified the credential")
	}
	pool.Proxies[1].Alive = false
	if err := pool.Save(poolFile); err != nil {
		t.Fatal(err)
	}
	quickRequest(t, s, http.MethodPost, quickPoolPath+"/apply", quickJSON(t, pick), http.StatusConflict)
	if !bytes.Equal(picked, read(a.ID)) {
		t.Fatal("stale pool ID must not change the assignment")
	}
}

func seedVerifiedQuickProxy(t *testing.T, dir string) string {
	t.Helper()
	const ready = "http://pool:fixture-auto@proxy-pool.example.test:8080"
	path, _, errPath := proxypool.Paths(dir)
	if errPath != nil {
		t.Fatal(errPath)
	}
	pool := proxypool.Pool{Proxies: []proxypool.Entry{{URL: ready, Check: proxypool.CheckHost, Alive: true, LastTested: "2030-01-01T00:00:00Z"}}}
	if err := pool.Save(path); err != nil {
		t.Fatal(err)
	}
	return ready
}

func TestManagementV8AmazonQuickProxyOptInForNewImports(t *testing.T) {
	s, manager, dir := quickTestServer(t)
	record := func(label, proxy string) string {
		t.Helper()
		return string(quickJSON(t, map[string]string{
			"email": label + "@example.test", "tenant_url": quickTenant, "access_token": "fixture-access", "proxy_url": proxy,
		}))
	}
	legacy := func(mode, record string) []byte {
		t.Helper()
		return quickJSON(t, map[string]string{"proxy_mode": mode, "text": record})
	}
	quickRequest(t, s, http.MethodPost, quickImport, legacy("auto", record("explicit", "")), http.StatusConflict)
	if len(manager.List()) != 0 {
		t.Fatal("explicit auto without a verified pool should not import anything")
	}
	ready := seedVerifiedQuickProxy(t, dir)
	quickRequest(t, s, http.MethodPost, quickImport, legacy("auto", record("explicit", "")), http.StatusOK)
	quickRequest(t, s, http.MethodPost, quickImport, []byte(record("default", "")), http.StatusOK)
	quickRequest(t, s, http.MethodPatch, quickPoolPath+"/settings", []byte(`{"auto_assign":true}`), http.StatusOK)
	settings := quickRequest(t, s, http.MethodGet, quickPoolPath, nil, http.StatusOK)
	if !ojson.GetBytes(settings, "settings.auto_assign").Bool() || strings.Contains(string(settings), "fixture-auto") {
		t.Fatal("auto assignment setting was not persisted or exposed a secret")
	}
	quickRequest(t, s, http.MethodPost, quickImport, []byte(record("implicit", "")), http.StatusOK)
	const own = "http://by-user.example.test:80"
	quickRequest(t, s, http.MethodPost, quickImport, []byte(record("existing", own)), http.StatusOK)
	quickRequest(t, s, http.MethodPost, quickImport, legacy("none", record("none", own)), http.StatusOK)
	want := map[string]string{"explicit": ready, "default": "", "implicit": ready, "existing": own, "none": ""}
	if len(manager.List()) != len(want) {
		t.Fatal("did not adopt all valid accounts")
	}
	for _, account := range manager.List() {
		label := strings.SplitN(account.Label, "@", 2)[0]
		if want[label] != account.ProxyURL {
			t.Errorf("wrong pool assignment for %s", label)
		}
	}
}
