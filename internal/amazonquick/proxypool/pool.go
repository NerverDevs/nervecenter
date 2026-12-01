// Package proxypool manages administrator-supplied egress proxies for Amazon Quick.
package proxypool

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const MaxEntries = 256
const maxFileSize = 1 << 20

const CheckHost = "quick.aws.com"

type Entry struct {
	URL        string `json:"url"`
	Alive      bool   `json:"alive"`
	LatencyMS  int64  `json:"latency_ms"`
	LastTested string `json:"last_tested,omitempty"`
	Check      string `json:"check,omitempty"`
}

type Pool struct {
	Proxies []Entry `json:"proxies"`
}

type Settings struct {
	AutoAssign        bool   `json:"auto_assign"`
	FirstByteDelayMs  int    `json:"first_byte_delay_ms"`
	ThinkingEffortCap string `json:"thinking_effort_cap,omitempty"`
	WebSearch         *bool  `json:"web_search,omitempty"`
}

// Normalize accepts a concrete proxy URL or legacy host:port[:user:password] shorthand.
func Normalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	invalid := errors.New("invalid proxy URL")
	if raw == "" || len(raw) > 2048 {
		return "", invalid
	}
	if !strings.Contains(raw, "://") {
		if host, port, err := net.SplitHostPort(raw); err == nil {
			raw = "http://" + net.JoinHostPort(host, port)
		} else {
			parts := strings.SplitN(raw, ":", 4)
			if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
				return "", invalid
			}
			raw = (&url.URL{Scheme: "http", Host: net.JoinHostPort(parts[0], parts[1]), User: url.UserPassword(parts[2], parts[3])}).String()
		}
	}
	s, err := proxyutil.Parse(raw)
	if err != nil || s.Mode != proxyutil.ModeProxy || !proxyutil.ValidRequestProxy(raw) {
		return "", invalid
	}
	u := s.URL
	if u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || strings.HasSuffix(u.Host, ":") || (u.User != nil && u.User.Username() == "") {
		return "", invalid
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return "", invalid
		}
	}
	u.Host, u.Path = net.JoinHostPort(host, port), ""
	if canonical := u.String(); len(canonical) <= 2048 {
		return canonical, nil
	}
	return "", invalid
}

// Add validates the complete list before modifying the pool.
func (p *Pool) Add(text string) (int, error) {
	seen := make(map[string]bool, len(p.Proxies))
	for _, e := range p.Proxies {
		seen[e.URL] = true
	}
	var added []Entry
	found := false
	for i, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		found = true
		proxy, err := Normalize(line)
		if err != nil {
			return 0, fmt.Errorf("invalid proxy on line %d", i+1)
		}
		if seen[proxy] {
			continue
		}
		if len(seen) >= MaxEntries {
			return 0, fmt.Errorf("proxy pool cannot contain more than %d entries", MaxEntries)
		}
		seen[proxy] = true
		added = append(added, Entry{URL: proxy})
	}
	if !found {
		return 0, errors.New("no proxies provided")
	}
	p.Proxies = append(p.Proxies, added...)
	return len(added), nil
}

// Ready returns the last successfully tested proxies, fastest first.
// An old egress-IP check is not proof of connectivity to Quick.
func (p Pool) Ready() []string {
	var entries []Entry
	for _, e := range p.Proxies {
		if e.ready() {
			entries = append(entries, e)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].LatencyMS < entries[j].LatencyMS })
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.URL
	}
	return out
}

func (e Entry) ready() bool { return e.Check == CheckHost && e.Alive }

// Pool IDs are process-scoped and cannot be used to guess proxy credentials offline.
var proxyIDKey = sync.OnceValue(rand.Text)

func (e Entry) id() string {
	mac := hmac.New(sha256.New, []byte(proxyIDKey()))
	_, _ = mac.Write([]byte(e.URL))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// ReadyURL resolves a currently verified proxy without exposing its URL to the caller of the API.
func (p Pool) ReadyURL(id string) string {
	for _, e := range p.Proxies {
		if e.ready() && e.id() == id {
			return e.URL
		}
	}
	return ""
}
