package cliproxy

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAmazonQuickCredentialLifecycle(t *testing.T) {
	ctx := t.Context()
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	dir := t.TempDir()
	auths, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{Config: svc.cfg, AuthDir: dir, Now: time.Now(), StrictFileParsing: true}, filepath.Join(dir, "quick-lifecycle-test.json"), []byte(`{"type":"amazonquick","id_token":"example","ws_host":"quick.example.invalid"}`))
	if err != nil || len(auths) != 1 {
		t.Fatalf("could not load the legacy credential: %v", err)
	}
	a := auths[0]
	registry := GlobalModelRegistry()
	t.Cleanup(func() { registry.UnregisterClient(a.ID) })
	svc.handleAuthUpdate(ctx, watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, Auth: a})
	exec, _ := svc.coreManager.Executor(amazonquick.ProviderKey)
	if _, ok := exec.(*amazonquick.Executor); !ok {
		t.Fatalf("expected native Amazon Quick executor, got %T", exec)
	}
	models := registry.GetModelsForClient(a.ID)
	if len(models) != 4 {
		t.Fatalf("registered %d models, want 4", len(models))
	}
	foundAuto := false
	for _, model := range models {
		if model.ID == "auto" {
			t.Fatal("Quick must not claim the global auto identifier")
		}
		foundAuto = foundAuto || model.ID == "amazonquick-auto"
	}
	if !foundAuto {
		t.Fatal("Quick did not publish its own automatic mode")
	}
	svc.handleAuthUpdate(ctx, watcher.AuthUpdate{Action: watcher.AuthUpdateActionDelete, ID: a.ID})
	if len(registry.GetModelsForClient(a.ID)) != 0 {
		t.Fatal("deleted Amazon Quick credential still publishes models")
	}
}
