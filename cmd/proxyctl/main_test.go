package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestProxyctlAutoUsesAuthenticatedV8Pipeline(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer management-fixture" {
			t.Error("proxyctl request did not use v8 management authentication")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		steps = append(steps, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case poolPath + "/import":
			if ojson.GetBytes(body, "text").String() != "p.example:80:user:secret\n" {
				t.Error("proxy file was not sent to the import endpoint")
			}
		case poolPath + "/test":
			if len(body) != 0 {
				t.Error("proxy check was not a fixed-target request")
			}
		case poolPath + "/apply":
			if !ojson.GetBytes(body, "all").Bool() || !ojson.GetBytes(body, "replace").Bool() {
				t.Error("proxyctl did not pass explicit assignment and replacement options")
			}
		default:
			t.Error("unexpected route")
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CPA_MANAGEMENT_KEY", "management-fixture")
	path := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(path, []byte("p.example:80:user:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"auto", "--url", srv.URL, "--replace", path}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := poolPath + "/import," + poolPath + "/test," + poolPath + "/apply"; strings.Join(steps, ",") != want || strings.Contains(out.String(), "secret") {
		t.Fatal("proxyctl did not run the import/check/apply sequence, or printed a secret")
	}
}

func TestProxyctlExportNeverOverwritesOrPrintsProxySecrets(t *testing.T) {
	const payload = "http://user:export-secret@proxy.example.test:8080\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != poolPath+"/export" {
			t.Error("unexpected export route")
		}
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CPA_MANAGEMENT_URL", srv.URL)
	t.Setenv("CPA_MANAGEMENT_KEY", "management-fixture")
	path := filepath.Join(t.TempDir(), "export.txt")
	var out bytes.Buffer
	export := func() error { return run(t.Context(), []string{"export", "--out", path}, &out, io.Discard) }
	if err := export(); err != nil {
		t.Fatal(err)
	}
	if err := export(); err == nil {
		t.Fatal("existing export destination was overwritten")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != payload || out.Len() != 0 {
		t.Fatal("export did not write exclusively to the requested file")
	}
	if info, errStat := os.Stat(path); errStat != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal("proxy export is not a private file")
	}
}

func TestProxyctlRejectsRemotePlaintextAndRedirects(t *testing.T) {
	if _, err := newManagementClient("http://remote.example.test", "secret-fixture"); err == nil || strings.Contains(err.Error(), "secret-fixture") {
		t.Fatal("remote HTTP management was accepted or its key leaked")
	}
	var calls atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(dest.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	client, err := newManagementClient(redirect.URL, "secret-fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer client.http.CloseIdleConnections()
	if _, status, err := client.request(t.Context(), http.MethodGet, "", nil); err == nil || status != http.StatusTemporaryRedirect || calls.Load() != 0 {
		t.Fatal("proxyctl followed a redirect from a credentialed management request")
	}
}
