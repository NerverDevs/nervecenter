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
	models := []*registry.ModelInfo{
		mk("smart", "Amazon Quick Smart", 64000),
		mk("fast", "Amazon Quick Fast", 32000),
		mk("balanced", "Amazon Quick Balanced", 64000),
		mk(autoModelID, "Amazon Quick Auto", 64000),
	}
	// Also accept the backing Claude model names so relays that pass the model
	// through unchanged (e.g. new-api with anthropic_passthrough forwarding
	// claude-opus-5-5) route to this provider instead of failing with
	// "unknown provider". quickMode maps opus/sonnet to the smart mode and haiku
	// to the fast mode, so the right agent mode is still selected.
	for _, id := range []string{
		"claude-opus-5-5", "claude-opus-5",
		"claude-sonnet-5-5", "claude-sonnet-5",
	} {
		models = append(models, mk(id, "Amazon Quick ("+id+")", 64000))
	}
	for _, id := range []string{"claude-haiku-5-5", "claude-haiku-5"} {
		models = append(models, mk(id, "Amazon Quick ("+id+")", 32000))
	}
	return models
}
