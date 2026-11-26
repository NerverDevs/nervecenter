package proxypool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestImportProxyLinesAreNormalizedAndAtomic(t *testing.T) {
	var p Pool
	n, err := p.Add("# known proxies\nproxy.example:80\nhttp://PROXY.example/\nproxy2.example:8080:user:pass@word\nsocks5h://[::1]:1080\n")
	if err != nil || n != 3 || len(p.Proxies) != 3 || p.Proxies[1].URL != "http://user:pass%40word@proxy2.example:8080" {
		t.Fatalf("unexpected import: added=%d err=%v", n, err)
	}
	if n, err = p.Add("another.example:80\nhttp://u:secret@invalid.example/path"); n != 0 || err == nil ||
		len(p.Proxies) != 3 || strings.Contains(err.Error(), "secret") {
		t.Fatal("invalid batch was not rejected atomically and without secrets")
	}
	for _, raw := range []string{"direct", "ftp://example.test:21", "http://x:65536", "http://x:0", "http://x/?key=y", "http://x#", "socks5://x"} {
		if _, err := Normalize(raw); err == nil {
			t.Errorf("accepted invalid proxy %s", raw)
		}
	}
}

func TestProxyStorageMigratesLegacyHealthWithoutLeakingSecrets(t *testing.T) {
	root := t.TempDir()
	path, settingPath, err := Paths(filepath.Join(root, "auths"))
	if err != nil || path != filepath.Join(root, "proxies.json") || settingPath != filepath.Join(root, "proxy_settings.json") {
		t.Fatal("legacy storage paths changed")
	}
	const legacy = `{"proxies":[{"url":"http://old-user:old-secret@proxy.example:8080","alive":true,"ip":"203.0.113.10","error":"old-secret","last_tested":"2030-01-02T00:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := Load(path)
	if err != nil || len(pool.Ready()) != 0 || len(pool.Proxies) != 1 {
		t.Fatal("legacy proxies must remain available but require a Quick connectivity check")
	}
	if view := pool.Views()[0]; view.Status != "untested" || strings.Contains(view.URL, "old-") || view.LastTested != "" {
		t.Fatal("legacy credentials or stale test metadata leaked in status")
	}
	checked, err := pool.Test(t.Context(), func(context.Context, string) error { return nil })
	if err != nil || len(checked.Ready()) != 1 || len(pool.Ready()) != 0 {
		t.Fatal("probe did not produce an independent verified snapshot")
	}
	if _, errAdd := pool.Add("new.example:8080"); errAdd != nil {
		t.Fatal(errAdd)
	}
	pool.MergeResults(checked)
	if errSave := pool.Save(path); errSave != nil {
		t.Fatal(errSave)
	}
	if errSave := (Settings{AutoAssign: true}).Save(settingPath); errSave != nil {
		t.Fatal(errSave)
	}
	settings, errSettings := LoadSettings(settingPath)
	reloaded, errLoad := Load(path)
	if errSettings != nil || errLoad != nil || !settings.AutoAssign || len(reloaded.Ready()) != 1 || len(reloaded.Proxies) != 2 {
		t.Fatal("pool or setting did not survive reload")
	}
	if info, errStat := os.Stat(path); errStat != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal("pool file is not private")
	}
}

func TestProxyCheckCancellationDoesNotPublishPartialResults(t *testing.T) {
	var pool Pool
	if _, err := pool.Add("proxy.example:8080"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := pool.Test(ctx, func(ctx context.Context, _ string) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || pool.Proxies[0].Check != "" {
		t.Fatal("cancelled check changed the input pool")
	}
}
