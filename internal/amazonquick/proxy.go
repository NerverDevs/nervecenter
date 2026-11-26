package amazonquick

import (
	"context"
	"net/http"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	"golang.org/x/net/proxy"
)

func proxyFor(ctx context.Context, cfg *config.Config, a *coreauth.Auth) string {
	if override := clipexec.RequestProxyURL(ctx); override != "" {
		return override
	}
	if v := firstNonEmpty(a.ProxyURL, metaString(a.Metadata, "proxy_url", "proxyUrl")); v != "" {
		return v
	}
	if cfg != nil {
		return cfg.ProxyURL
	}
	return ""
}

func applyWebsocketProxy(dialer *websocket.Dialer, raw string) error {
	d, mode, err := proxyutil.BuildDialer(raw)
	if err != nil {
		return coreauth.NewRequestScopedError("Amazon Quick: invalid proxy configuration", http.StatusBadRequest)
	}
	if mode != proxyutil.ModeInherit {
		contextDialer, ok := d.(proxy.ContextDialer)
		if !ok {
			return coreauth.NewRequestScopedError("Amazon Quick: proxy does not support cancellation", http.StatusBadRequest)
		}
		dialer.Proxy = nil
		dialer.NetDialContext = contextDialer.DialContext
	}
	return nil
}
