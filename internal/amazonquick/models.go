package amazonquick

import "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"

const autoModelID = "amazonquick-auto"

// quickContextLength is the advertised context window for every Amazon Quick
// mode. The per-message wire frame stays near 64 KB, but Amazon Quick keeps
// each thread's history server-side, so thread reuse lets the conversation grow
// to this size — matching the Node reference (plugin/settings.mjs: 1,000,000).
const quickContextLength = 1000000

// Models returns the Amazon Quick agent modes, not the backing models selected by Quick.
func Models() []*registry.ModelInfo {
	mk := func(id, name string, output int) *registry.ModelInfo {
		return &registry.ModelInfo{
			ID:               id,
			Object:           "model",
			Type:             ProviderKey,
			OwnedBy:          ProviderKey,
			DisplayName:      name,
			ContextLength:    quickContextLength,
			InputTokenLimit:  quickContextLength,
			OutputTokenLimit: output,
		}
	}
	return []*registry.ModelInfo{
		mk("smart", "Amazon Quick Smart", 64000),
		mk("fast", "Amazon Quick Fast", 32000),
		mk("balanced", "Amazon Quick Balanced", 64000),
		mk(autoModelID, "Amazon Quick Auto", 64000),
	}
}
