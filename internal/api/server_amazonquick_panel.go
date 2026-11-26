package api

import (
	_ "embed"
	"net/http"

	"github.com/gin-gonic/gin"
)

const amazonQuickPanelPath = "/management/amazonquick"

//go:embed quickpanel/index.html
var amazonQuickPanelHTML string

//go:embed quickpanel/panel.js
var amazonQuickPanelScript string

//go:embed quickpanel/panel.css
var amazonQuickPanelStyle string

func (s *Server) registerAmazonQuickPanel() {
	serve := func(contentType, content string) gin.HandlerFunc {
		return func(c *gin.Context) {
			cfg := s.getConfig()
			if cfg == nil || cfg.RemoteManagement.DisableControlPanel {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			if !s.managementAvailable(c) {
				return
			}
			// The page is only a shell; every operation uses the authenticated v8 API.
			c.Header("Cache-Control", "no-store")
			c.Header("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			c.Header("Referrer-Policy", "no-referrer")
			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("X-Frame-Options", "DENY")
			c.Data(http.StatusOK, contentType, []byte(content))
		}
	}
	methods := []string{http.MethodGet, http.MethodHead}
	s.engine.Match(methods, amazonQuickPanelPath, serve("text/html; charset=utf-8", amazonQuickPanelHTML))
	s.engine.Match(methods, amazonQuickPanelPath+"/panel.js", serve("text/javascript; charset=utf-8", amazonQuickPanelScript))
	s.engine.Match(methods, amazonQuickPanelPath+"/panel.css", serve("text/css; charset=utf-8", amazonQuickPanelStyle))
}
