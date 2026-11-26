package amazonquick

import (
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/regexp"
)

// Defaults ported from the Node bridge (plugin/settings.mjs). Amazon Quick
// identifies the desktop client by these values.
const (
	defaultAppVersion   = "1.2.4757"
	defaultSurface      = "QUICK_WORK_DESKTOP_WINDOWS"
	defaultTimezone     = "UTC"
	defaultLocale       = "en-US"
	defaultWSPath       = "/streaming/quickwork-chat-bidirectional-stream"
	defaultAgentService = "UNIFIED_QUICK"
	keepaliveInterval   = 25 // seconds
)

// quickConfig holds the client-identity settings a turn needs.
type quickConfig struct {
	appVersion       string
	surface          string
	timezone         string
	locale           string
	outpostID        string
	workingSessionID string
	stableDeviceID   bool
	maxFrameBytes    int
	attachments      bool
}

func defaultConfig() quickConfig {
	return quickConfig{
		appVersion:     defaultAppVersion,
		surface:        defaultSurface,
		timezone:       defaultTimezone,
		locale:         defaultLocale,
		stableDeviceID: true,
		maxFrameBytes:  envFrameBytes(63000),
		attachments:    os.Getenv("AMAZONQUICK_ATTACHMENTS") != "false",
	}
}

// envFrameBytes reads AMAZONQUICK_MAX_FRAME_BYTES to override the per-message
// frame limit at runtime (0 disables the limit). Falls back to def.
func envFrameBytes(def int) int {
	if v := strings.TrimSpace(os.Getenv("AMAZONQUICK_MAX_FRAME_BYTES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// session carries the account fields the transport needs for one turn.
type session struct {
	jwt              string
	wsHost           string
	wsPath           string
	provider         string
	actorArn         string
	surface          string
	outpostID        string
	workingSessionID string
	proxyURL         string
}

var deviceIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isDeviceID(v string) bool { return deviceIDRe.MatchString(v) }

func isGatewayProvider(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	return p == "gateway" || p == "social_gateway"
}

// sessionFromAuth builds the transport session from an auth file's metadata.
func sessionFromAuth(meta map[string]any, cfg quickConfig) session {
	jwt := websocketToken(meta, time.Now())
	provider := strings.ToLower(firstNonEmpty(metaString(meta, "quick_provider", "quickProvider"), "social"))
	device := ""
	if cfg.stableDeviceID && !isGatewayProvider(provider) {
		if d := metaString(meta, "device_id", "deviceId"); isDeviceID(d) {
			device = d
		}
	}
	outpost := cfg.outpostID
	if outpost == "" {
		outpost = device
	}
	return session{
		jwt:              jwt,
		wsHost:           metaString(meta, "ws_host", "wsHost"),
		wsPath:           metaString(meta, "ws_path", "wsPath"),
		provider:         provider,
		actorArn:         metaString(meta, "actor_arn", "actorArn"),
		surface:          cfg.surface,
		outpostID:        outpost,
		workingSessionID: cfg.workingSessionID,
	}
}

func websocketToken(meta map[string]any, now time.Time) string {
	if id := metaString(meta, "id_token", "idToken"); id != "" && !idTokenExpired(id, now) {
		return id
	}
	return metaString(meta, "access_token", "accessToken", "access")
}

type dialResult struct {
	url     string
	headers http.Header
}

// dialInfo builds the WebSocket URL and headers for a session.
func dialInfo(sess session) (dialResult, error) {
	if sess.jwt == "" {
		return dialResult{}, &upstreamError{kind: "handshake", status: 401, msg: "the account has no id_token/access_token; sign in again"}
	}
	if strings.TrimSpace(sess.wsHost) == "" {
		return dialResult{}, &upstreamError{kind: "handshake", status: 401, msg: "the account has no ws_host; sign in again"}
	}
	gateway := isGatewayProvider(sess.provider)

	host := strings.TrimRight(strings.TrimSpace(sess.wsHost), "/")
	u, err := parseWebSocketURL(host)
	if err != nil {
		return dialResult{}, err
	}
	path := strings.TrimSpace(sess.wsPath)
	if path == "" {
		path = defaultWSPath
	}
	if strings.Contains(path, "://") {
		target, errTarget := parseWebSocketURL(path)
		if errTarget != nil || !strings.EqualFold(target.Host, u.Host) {
			return dialResult{}, invalidWebSocketEndpoint()
		}
		u = target
	} else {
		rel, errRel := url.Parse(path)
		if errRel != nil || rel.Host != "" || rel.IsAbs() || rel.Fragment != "" {
			return dialResult{}, invalidWebSocketEndpoint()
		}
		u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimLeft(rel.Path, "/")
		u.RawPath = ""
		if rel.RawQuery != "" {
			u.RawQuery = rel.RawQuery
		}
	}
	if !gateway {
		q := u.Query()
		if sess.surface != "" {
			q.Set("surfaceType", sess.surface)
		}
		if sess.outpostID != "" {
			q.Set("outpostId", sess.outpostID)
		}
		if sess.workingSessionID != "" {
			q.Set("workingSessionId", sess.workingSessionID)
		}
		if strings.EqualFold(sess.provider, "social") {
			q.Set("token", sess.jwt)
		}
		u.RawQuery = q.Encode()
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+sess.jwt)
	headers.Set("Origin", "file://")
	headers.Set("X-Surface-Type", sess.surface)
	headers.Set("X-Outpost-Id", sess.outpostID)
	headers.Set("X-Agent-Service-Type", defaultAgentService)
	if sess.workingSessionID != "" {
		headers.Set("X-Working-Session-Id", sess.workingSessionID)
	}
	return dialResult{url: u.String(), headers: headers}, nil
}

func parseWebSocketURL(raw string) (*url.URL, error) {
	switch {
	case strings.HasPrefix(raw, "https://"):
		raw = "wss://" + strings.TrimPrefix(raw, "https://")
	case !strings.Contains(raw, "://"):
		raw = "wss://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, invalidWebSocketEndpoint()
	}
	return u, nil
}

func invalidWebSocketEndpoint() error {
	return &upstreamError{kind: "credential", status: http.StatusUnauthorized, msg: "Amazon Quick: invalid secure WebSocket endpoint"}
}
