package management

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/amazonquick/proxypool"
)

// AmazonQuickProxyPoolRoute is relative to /v8/management.
const AmazonQuickProxyPoolRoute = "/routing/amazonquick/proxy-pool"

type quickProxyPoolState struct {
	mu      sync.Mutex
	testing bool
	cursor  uint64
	probe   func(context.Context, string) error
}

func quickPoolError(c *gin.Context, status int, err error) {
	c.JSON(status, gin.H{"error": err.Error()})
}

func quickPoolSummary(pool proxypool.Pool) gin.H {
	return gin.H{"proxies": pool.Views(), "total": len(pool.Proxies), "ready": len(pool.Ready()), "check_host": proxypool.CheckHost}
}

func (h *Handler) GetAmazonQuickProxyPool(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	path, settingsPath, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		quickPoolError(c, http.StatusServiceUnavailable, errPath)
		return
	}
	pool, errLoad := proxypool.Load(path)
	if errLoad != nil {
		quickPoolError(c, http.StatusInternalServerError, errLoad)
		return
	}
	settings, errSettings := proxypool.LoadSettings(settingsPath)
	if errSettings != nil {
		quickPoolError(c, http.StatusInternalServerError, errSettings)
		return
	}
	result := quickPoolSummary(pool)
	result["settings"] = settings
	c.JSON(http.StatusOK, result)
}

func (h *Handler) ImportAmazonQuickProxies(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	raw, ok := readQuickBody(c, 1<<20)
	if !ok {
		return
	}
	var input struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected JSON with proxy text"})
		return
	}
	h.quickProxyPool.mu.Lock()
	defer h.quickProxyPool.mu.Unlock()
	path, _, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		quickPoolError(c, http.StatusServiceUnavailable, errPath)
		return
	}
	pool, errLoad := proxypool.Load(path)
	if errLoad != nil {
		quickPoolError(c, http.StatusInternalServerError, errLoad)
		return
	}
	added, errAdd := pool.Add(input.Text)
	if errAdd != nil {
		quickPoolError(c, http.StatusBadRequest, errAdd)
		return
	}
	if added != 0 {
		if errSave := pool.Save(path); errSave != nil {
			quickPoolError(c, http.StatusInternalServerError, errSave)
			return
		}
	}
	result := quickPoolSummary(pool)
	result["added"] = added
	c.JSON(http.StatusOK, result)
}

func (h *Handler) ExportAmazonQuickProxies(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	path, _, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		quickPoolError(c, http.StatusServiceUnavailable, errPath)
		return
	}
	pool, errLoad := proxypool.Load(path)
	if errLoad != nil {
		quickPoolError(c, http.StatusInternalServerError, errLoad)
		return
	}
	var text strings.Builder
	for _, entry := range pool.Proxies {
		text.WriteString(entry.URL)
		text.WriteByte('\n')
	}
	c.Header("Content-Disposition", `attachment; filename="amazonquick-proxies.txt"`)
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(text.String()))
}

func (h *Handler) TestAmazonQuickProxies(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	state := &h.quickProxyPool
	state.mu.Lock()
	if state.testing {
		state.mu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "a proxy pool check is already running"})
		return
	}
	path, _, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		state.mu.Unlock()
		quickPoolError(c, http.StatusServiceUnavailable, errPath)
		return
	}
	pool, errLoad := proxypool.Load(path)
	if errLoad != nil || len(pool.Proxies) == 0 {
		state.mu.Unlock()
		if errLoad != nil {
			quickPoolError(c, http.StatusInternalServerError, errLoad)
		} else {
			c.JSON(http.StatusConflict, gin.H{"error": "the proxy pool is empty"})
		}
		return
	}
	state.testing = true
	probe := state.probe
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		state.testing = false
		state.mu.Unlock()
	}()

	ctx := c.Request.Context()
	checked, errTest := pool.Test(ctx, probe)
	if errTest != nil {
		c.JSON(http.StatusRequestTimeout, gin.H{"error": "proxy pool check cancelled"})
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	currentPath, _, errCurrent := proxypool.Paths(h.currentHandlerAuthDir())
	if errCurrent != nil || currentPath != path || ctx.Err() != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "proxy pool check no longer applies"})
		return
	}
	current, errLoad := proxypool.Load(path)
	if errLoad != nil {
		quickPoolError(c, http.StatusInternalServerError, errLoad)
		return
	}
	current.MergeResults(checked)
	if errSave := current.Save(path); errSave != nil {
		quickPoolError(c, http.StatusInternalServerError, errSave)
		return
	}
	c.JSON(http.StatusOK, quickPoolSummary(current))
}

func (h *Handler) SetAmazonQuickProxyPoolSettings(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	raw, ok := readQuickBody(c, 4096)
	if !ok {
		return
	}
	var input struct {
		AutoAssign        *bool   `json:"auto_assign"`
		FirstByteDelayMs  *int    `json:"first_byte_delay_ms"`
		ThinkingEffortCap *string `json:"thinking_effort_cap"`
		WebSearch         *bool   `json:"web_search"`
	}
	if err := json.Unmarshal(raw, &input); err != nil || (input.AutoAssign == nil && input.FirstByteDelayMs == nil && input.ThinkingEffortCap == nil && input.WebSearch == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provide auto_assign, first_byte_delay_ms, thinking_effort_cap and/or web_search"})
		return
	}
	if input.FirstByteDelayMs != nil && (*input.FirstByteDelayMs < 0 || *input.FirstByteDelayMs > 60000) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "first_byte_delay_ms must be between 0 and 60000"})
		return
	}
	if input.ThinkingEffortCap != nil {
		switch *input.ThinkingEffortCap {
		case "", "off", "low", "medium", "high":
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "thinking_effort_cap must be one of off, low, medium, high or empty"})
			return
		}
	}
	h.quickProxyPool.mu.Lock()
	defer h.quickProxyPool.mu.Unlock()
	_, path, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		quickPoolError(c, http.StatusServiceUnavailable, errPath)
		return
	}
	settings, _ := proxypool.LoadSettings(path)
	if input.AutoAssign != nil {
		settings.AutoAssign = *input.AutoAssign
	}
	if input.FirstByteDelayMs != nil {
		settings.FirstByteDelayMs = *input.FirstByteDelayMs
	}
	if input.ThinkingEffortCap != nil {
		if *input.ThinkingEffortCap == "high" {
			settings.ThinkingEffortCap = ""
		} else {
			settings.ThinkingEffortCap = *input.ThinkingEffortCap
		}
	}
	if input.WebSearch != nil {
		settings.WebSearch = input.WebSearch
	}
	if errSave := settings.Save(path); errSave != nil {
		quickPoolError(c, http.StatusInternalServerError, errSave)
		return
	}
	amazonquick.SetStreamOpenDelayMs(settings.FirstByteDelayMs)
	amazonquick.SetThinkingEffortCap(settings.ThinkingEffortCap)
	if settings.WebSearch != nil {
		amazonquick.SetWebSearchDefault(*settings.WebSearch)
	}
	c.JSON(http.StatusOK, gin.H{"settings": settings})
}

// quickProxyCandidates reads a stable snapshot for an explicit or opt-in assignment.
func (h *Handler) quickProxyCandidates(explicit bool) ([]string, error) {
	state := &h.quickProxyPool
	state.mu.Lock()
	defer state.mu.Unlock()
	path, settingsPath, errPath := proxypool.Paths(h.currentHandlerAuthDir())
	if errPath != nil {
		return nil, errPath
	}
	if !explicit {
		settings, errSettings := proxypool.LoadSettings(settingsPath)
		if errSettings != nil || !settings.AutoAssign {
			return nil, errSettings
		}
	}
	pool, errLoad := proxypool.Load(path)
	if errLoad != nil {
		return nil, errLoad
	}
	return pool.Ready(), nil
}

func (h *Handler) nextQuickProxy(candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	state := &h.quickProxyPool
	state.mu.Lock()
	defer state.mu.Unlock()
	chosen := candidates[state.cursor%uint64(len(candidates))]
	state.cursor++
	return chosen
}
