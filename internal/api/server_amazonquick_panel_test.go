package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestAmazonQuickPanel(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	const pass = "management-fixture"
	assets := []struct{ path, contentType, marker string }{
		{amazonQuickPanelPath, "text/html", `<script src="/management/amazonquick/panel.js" defer>`},
		{amazonQuickPanelPath + "/panel.js", "text/javascript", `"/v8/management"`},
		{amazonQuickPanelPath + "/panel.css", "text/css", `color-scheme: light dark`},
	}
	for _, tc := range []struct {
		name, key         string
		panelOff, home    bool
		wantPage, wantAPI int
	}{
		{"enabled", pass, false, false, http.StatusOK, http.StatusUnauthorized},
		{"panel disabled", pass, true, false, http.StatusNotFound, http.StatusUnauthorized},
		{"management disabled", "", false, false, http.StatusNotFound, http.StatusNotFound},
		{"home", pass, false, true, http.StatusNotFound, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.RemoteManagement.SecretKey = tc.key
			cfg.RemoteManagement.DisableControlPanel = tc.panelOff
			cfg.Home.Enabled = tc.home
			s := newTestServerWithConfig(t, cfg)
			for _, asset := range assets {
				r := quickManagementRequest(s, http.MethodGet, asset.path, nil, false)
				if r.Code != tc.wantPage {
					t.Fatalf("%s status=%d, want %d", asset.path, r.Code, tc.wantPage)
				}
				if r.Code != http.StatusOK {
					continue
				}
				if !strings.HasPrefix(r.Header().Get("Content-Type"), asset.contentType) || !strings.Contains(r.Body.String(), asset.marker) || strings.Contains(r.Body.String(), pass) {
					t.Fatalf("invalid or personalized asset at %s", asset.path)
				}
				if r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Referrer-Policy") != "no-referrer" ||
					!strings.Contains(r.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
					t.Fatalf("missing privacy headers at %s", asset.path)
				}
			}
			if got := quickManagementRequest(s, http.MethodGet, quickPoolPath+"/accounts", nil, false).Code; got != tc.wantAPI {
				t.Fatalf("unauthenticated API status=%d, want %d", got, tc.wantAPI)
			}
		})
	}
}
