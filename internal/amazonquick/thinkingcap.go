package amazonquick

import (
	"strings"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
)

// thinkingEffortCap limits the thinking_effort the provider requests upstream.
// Amazon Quick's "high" reasoning adds large latency (often 60s+ before the
// first answer token) for little quality gain on most tasks, so operators can
// cap the effort from the management panel to trade a little depth for much
// lower latency. The stored rank follows off<low<medium<high; effortUncapped
// means no limit, so the per-mode default stands.
var thinkingEffortCap atomic.Int32

const effortUncapped = int32(99)

var effortRank = map[string]int32{"off": 0, "low": 1, "medium": 2, "high": 3}
var effortName = map[int32]string{0: "off", 1: "low", 2: "medium", 3: "high"}

func init() { thinkingEffortCap.Store(effortUncapped) }

// SetThinkingEffortCap sets the maximum thinking effort. "", "high" or an
// unknown value disables the cap; off/low/medium clamp anything higher down.
func SetThinkingEffortCap(v string) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off":
		thinkingEffortCap.Store(0)
	case "low":
		thinkingEffortCap.Store(1)
	case "medium":
		thinkingEffortCap.Store(2)
	default:
		thinkingEffortCap.Store(effortUncapped)
	}
}

// ThinkingEffortCap returns the configured cap as a wire value ("" when uncapped).
func ThinkingEffortCap() string {
	if name, ok := effortName[thinkingEffortCap.Load()]; ok {
		return name
	}
	return ""
}

// capEffort clamps a resolved effort to the configured cap.
func capEffort(effort string) string {
	limit := thinkingEffortCap.Load()
	if limit >= effortUncapped {
		return effort
	}
	rank, ok := effortRank[strings.ToLower(strings.TrimSpace(effort))]
	if !ok || rank <= limit {
		return effort
	}
	return effortName[limit]
}

// loadThinkingEffortCap restores the persisted cap from the proxy settings file
// beside authDir so the configured value survives a restart.
func loadThinkingEffortCap(authDir string) {
	_, settingsPath, err := proxypool.Paths(authDir)
	if err != nil {
		return
	}
	if settings, errLoad := proxypool.LoadSettings(settingsPath); errLoad == nil {
		SetThinkingEffortCap(settings.ThinkingEffortCap)
	}
}
