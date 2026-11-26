package proxypool

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// Paths follows the legacy layout, next to (not inside) the credential directory.
func Paths(authDir string) (string, string, error) {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return "", "", errors.New("auth-dir is not configured")
	}
	abs, err := filepath.Abs(authDir)
	if err != nil {
		return "", "", errors.New("invalid auth-dir")
	}
	parent := filepath.Dir(abs)
	return filepath.Join(parent, "proxies.json"), filepath.Join(parent, "proxy_settings.json"), nil
}

func Load(path string) (Pool, error) {
	var pool Pool
	if err := loadJSON(path, &pool); err != nil {
		return Pool{}, err
	}
	if len(pool.Proxies) > MaxEntries {
		return Pool{}, errors.New("stored proxy pool exceeds the size limit")
	}
	seen := make(map[string]bool, len(pool.Proxies))
	out := make([]Entry, 0, len(pool.Proxies))
	for _, entry := range pool.Proxies {
		normalized, err := Normalize(entry.URL)
		if err != nil {
			return Pool{}, errors.New("stored proxy pool contains an invalid URL")
		}
		if seen[normalized] {
			continue
		}
		seen[normalized] = true
		entry.URL = normalized
		if stamp, errTime := time.Parse(time.RFC3339, entry.LastTested); errTime == nil && entry.Check == CheckHost && entry.LatencyMS >= 0 {
			entry.LastTested = stamp.UTC().Format(time.RFC3339)
		} else {
			entry = Entry{URL: normalized}
		}
		out = append(out, entry)
	}
	return Pool{Proxies: out}, nil
}

func LoadSettings(path string) (Settings, error) {
	var settings Settings
	err := loadJSON(path, &settings)
	return settings, err
}

func (p Pool) Save(path string) error     { return saveJSON(path, p) }
func (s Settings) Save(path string) error { return saveJSON(path, s) }

func loadJSON(path string, out any) error {
	info, errInfo := os.Lstat(path)
	if errors.Is(errInfo, os.ErrNotExist) {
		return nil
	}
	failure := errors.New("cannot read Amazon Quick proxy storage")
	if errInfo != nil || !info.Mode().IsRegular() || info.Size() > maxFileSize {
		return failure
	}
	f, errOpen := os.Open(path)
	if errOpen != nil {
		return failure
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil || len(data) > maxFileSize || json.Unmarshal(data, out) != nil {
		return failure
	}
	return nil
}

func saveJSON(path string, value any) error {
	failure := errors.New("cannot write Amazon Quick proxy storage")
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil || len(data) >= maxFileSize {
		return failure
	}
	dir := filepath.Dir(path)
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		return failure
	}
	f, errTemp := os.CreateTemp(dir, ".proxy-pool-*")
	if errTemp != nil {
		return failure
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, errWrite := f.Write(append(data, '\n'))
	errClose := f.Close()
	if errWrite != nil || errClose != nil || os.Rename(tmp, path) != nil {
		return failure
	}
	return nil
}

// View omits all raw proxy authority credentials and untrusted legacy error text.
type View struct {
	ID         string `json:"id,omitempty"`
	URL        string `json:"url"`
	Status     string `json:"status"`
	LatencyMS  int64  `json:"latency_ms,omitempty"`
	LastTested string `json:"last_tested,omitempty"`
}

func (p Pool) Views() []View {
	out := make([]View, 0, len(p.Proxies))
	for _, e := range p.Proxies {
		view := View{URL: proxyutil.Redact(e.URL), Status: "untested"}
		if e.Check == CheckHost {
			view.LastTested, view.LatencyMS = e.LastTested, e.LatencyMS
			view.Status = "unreachable"
			if e.ready() {
				view.ID, view.Status = e.id(), "ready"
			}
		}
		out = append(out, view)
	}
	return out
}
