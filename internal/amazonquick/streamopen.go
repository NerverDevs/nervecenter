package amazonquick

import (
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
)

// streamOpenDelayMs is the configurable delay (in milliseconds) applied before a
// streaming turn emits its opening assistant role delta. 0 keeps the immediate
// open. Operators set it from the management panel (proxy-pool settings) and it
// is persisted in proxy_settings.json so a more natural first-token cadence can
// be dialed in instead of the ~0ms default.
var streamOpenDelayMs atomic.Int64

const maxStreamOpenDelayMs = 60000

// SetStreamOpenDelayMs updates the runtime first-byte delay, clamped to a sane range.
func SetStreamOpenDelayMs(ms int) {
	if ms < 0 {
		ms = 0
	}
	if ms > maxStreamOpenDelayMs {
		ms = maxStreamOpenDelayMs
	}
	streamOpenDelayMs.Store(int64(ms))
}

// StreamOpenDelayMs returns the configured first-byte delay in milliseconds.
func StreamOpenDelayMs() int { return int(streamOpenDelayMs.Load()) }

func streamOpenDelay() time.Duration {
	return time.Duration(streamOpenDelayMs.Load()) * time.Millisecond
}

// loadStreamOpenDelay restores the persisted first-byte delay from the proxy
// settings file beside authDir so the configured value survives a restart.
func loadStreamOpenDelay(authDir string) {
	_, settingsPath, err := proxypool.Paths(authDir)
	if err != nil {
		return
	}
	if settings, errLoad := proxypool.LoadSettings(settingsPath); errLoad == nil {
		SetStreamOpenDelayMs(settings.FirstByteDelayMs)
	}
}
