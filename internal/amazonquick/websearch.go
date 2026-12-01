package amazonquick

import (
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
)

// webSearchDefault is the fallback for web_search_enabled when a request does not
// set it. Most clients (Claude Code, Codex, new-api, plain OpenAI clients) never
// send the field, so without a default the model keeps replying that web search
// is disabled. Defaulting it on lets the model search when it needs to; operators
// can turn it off from the management panel.
var webSearchDefault atomic.Bool

func init() { webSearchDefault.Store(true) }

// SetWebSearchDefault sets whether web search is enabled for requests that do not
// specify web_search_enabled.
func SetWebSearchDefault(on bool) { webSearchDefault.Store(on) }

// WebSearchDefaultOn reports the configured web-search default.
func WebSearchDefaultOn() bool { return webSearchDefault.Load() }

// loadWebSearchDefault restores the persisted web-search default from the proxy
// settings file beside authDir so the configured value survives a restart.
func loadWebSearchDefault(authDir string) {
	_, settingsPath, err := proxypool.Paths(authDir)
	if err != nil {
		return
	}
	if settings, errLoad := proxypool.LoadSettings(settingsPath); errLoad == nil && settings.WebSearch != nil {
		SetWebSearchDefault(*settings.WebSearch)
	}
}
