package amazonquick

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const (
	quotaPath    = "/integration/quick-work/qbs-event"
	quotaBody    = `{"eventType":"invokeAgent","eventBody":{"invokeAgent":{"path":"profile/usage","queryParams":{"_method":"GET"},"body":{}}}}`
	quotaMaxBody = 1 << 20
)

// QuotaResponse uses the normalized quota shape with optional remaining fractions.
// Some windows report a reset time without enough data to compute a fraction.
type QuotaResponse struct {
	Subscription *pluginapi.QuotaSubscription `json:"subscription,omitempty"`
	Summary      []pluginapi.QuotaMetric      `json:"summary,omitempty"`
	Groups       []quotaGroup                 `json:"groups,omitempty"`
}

type quotaGroup struct {
	DisplayName string        `json:"displayName"`
	Buckets     []quotaBucket `json:"buckets"`
}

type quotaBucket struct {
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remainingFraction,omitempty"`
	ResetTime         string   `json:"resetTime,omitempty"`
	Description       string   `json:"description,omitempty"`
}

// FetchQuota reads the upstream profile using the current access token. It never
// refreshes credentials or updates account and routing state.
func FetchQuota(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) (QuotaResponse, error) {
	if auth == nil || !strings.EqualFold(auth.Provider, ProviderKey) {
		return QuotaResponse{}, coreauth.NewRequestScopedError("Amazon Quick quota requires an Amazon Quick credential", http.StatusNotImplemented)
	}
	proxyURL := proxyFor(clipexec.WithoutRequestProxyURL(ctx), cfg, auth)
	transport, _, errProxy := proxyutil.BuildHTTPTransport(proxyURL)
	if errProxy != nil {
		return QuotaResponse{}, invalidQuotaCredential("invalid proxy configuration")
	}
	var rt http.RoundTripper
	if transport != nil {
		defer transport.CloseIdleConnections()
		rt = transport
	}
	return fetchQuota(ctx, auth, rt)
}

func invalidQuotaCredential(reason string) error {
	return coreauth.NewRequestScopedError("Amazon Quick quota: "+reason, http.StatusUnprocessableEntity)
}

func quotaEndpoint(tenant string) (*url.URL, error) {
	if tenant == "" {
		return nil, invalidQuotaCredential("tenant_url is required")
	}
	if origin := quickHTTPSOrigin(tenant); origin != nil {
		origin.Path = quotaPath
		return origin, nil
	}
	return nil, invalidQuotaCredential("tenant_url must be an HTTPS Amazon Quick tenant origin")
}

func fetchQuota(ctx context.Context, auth *coreauth.Auth, transport http.RoundTripper) (QuotaResponse, error) {
	endpoint, errEndpoint := quotaEndpoint(metaString(auth.Metadata, "tenant_url", "tenantUrl"))
	if errEndpoint != nil {
		return QuotaResponse{}, errEndpoint
	}
	access := metaString(auth.Metadata, "access_token", "accessToken", "access")
	if access == "" {
		return QuotaResponse{}, invalidQuotaCredential("access token is required")
	}
	if expiry, known := auth.OuterAccessTokenExpirationTime(); known && !expiry.After(time.Now()) {
		return QuotaResponse{}, invalidQuotaCredential("access token is expired or rejected")
	}

	request, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(quotaBody))
	if errRequest != nil {
		return QuotaResponse{}, errors.New("Amazon Quick quota: could not build request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+access)
	request.Header.Set("X-Amzn-Qs-Internal-Trace-Id", uuid.NewString())
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, errDo := client.Do(request)
	if errDo != nil {
		if ctx.Err() != nil {
			return QuotaResponse{}, ctx.Err()
		}
		return QuotaResponse{}, errors.New("Amazon Quick quota: upstream request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return QuotaResponse{}, fmt.Errorf("Amazon Quick quota: upstream returned HTTP %d", response.StatusCode)
	}
	body, errRead := io.ReadAll(io.LimitReader(response.Body, quotaMaxBody+1))
	if errRead != nil {
		if ctx.Err() != nil {
			return QuotaResponse{}, ctx.Err()
		}
		return QuotaResponse{}, errors.New("Amazon Quick quota: could not read upstream response")
	}
	if len(body) > quotaMaxBody {
		return QuotaResponse{}, errors.New("Amazon Quick quota: upstream response exceeds size limit")
	}
	return decodeQuotaResponse(body, time.Now())
}

// decodeQuotaResponse accepts both a plain profile and QBS envelopes whose
// invokeAgentResponse or body may itself be a JSON string.
func decodeQuotaResponse(body []byte, now time.Time) (QuotaResponse, error) {
	invalid := errors.New("Amazon Quick quota: invalid profile/usage response")
	var profile map[string]any
	if err := json.Unmarshal(body, &profile); err != nil || profile == nil {
		return QuotaResponse{}, invalid
	}
	if event, exists := profile["eventResponse"]; exists {
		profile = quotaObject(event)
		if _, hasResponse := profile["invokeAgentResponse"]; !hasResponse {
			return QuotaResponse{}, invalid
		}
	}
	if invoke, exists := profile["invokeAgentResponse"]; exists {
		profile = quotaObject(invoke)
	}
	for _, key := range []string{"status", "statusCode"} {
		if value, exists := profile[key]; exists {
			status, ok := quotaNumber(value)
			if !ok || status < 100 || status > 599 || status != math.Trunc(status) {
				return QuotaResponse{}, invalid
			}
			if status < 200 || status >= 300 {
				return QuotaResponse{}, fmt.Errorf("Amazon Quick quota: profile/usage returned status %d", int(status))
			}
		}
	}
	if value, exists := profile["body"]; exists {
		profile = quotaObject(value)
	}
	result := normalizeQuota(profile, now)
	if result.Subscription == nil && len(result.Summary) == 0 && len(result.Groups) == 0 {
		return QuotaResponse{}, invalid
	}
	return result, nil
}

func quotaObject(value any) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		return v
	case string:
		var object map[string]any
		if json.Unmarshal([]byte(v), &object) == nil {
			return object
		}
	}
	return nil
}

var quotaPlans = map[string]string{
	"QUICK_LITE_FREE_TRIAL": "Free Trial",
	"FREE_TRIAL":            "Free Trial",
	"FREE":                  "Free",
	"PRO":                   "Pro",
	"TEAM":                  "Team",
	"ENTERPRISE":            "Enterprise",
}

func normalizeQuota(profile map[string]any, now time.Time) QuotaResponse {
	var result QuotaResponse
	subscription, _ := profile["subscription"].(map[string]any)
	if plan := quotaPlans[strings.ToUpper(metaString(subscription, "subscription_type"))]; plan != "" {
		result.Subscription = &pluginapi.QuotaSubscription{Plan: plan}
	}
	group := quotaGroup{DisplayName: "Credits"}
	for _, window := range []struct{ key, name string }{
		{"monthly", "Monthly"}, {"session", "Session"}, {"overage_monthly", "Monthly overage"},
	} {
		data, _ := profile[window.key].(map[string]any)
		used, hasUsed := quotaNumber(data["used"])
		limit, hasLimit := quotaNumber(data["limit"])
		percent, hasPercent := quotaNumber(data["percent"])
		if hasUsed {
			result.Summary = append(result.Summary, pluginapi.QuotaMetric{
				Key: window.key, Label: window.name + " used", Value: used, Unit: "credits",
			})
		}
		if hasLimit {
			result.Summary = append(result.Summary, pluginapi.QuotaMetric{
				Key: window.key + "_limit", Label: window.name + " limit", Value: limit, Unit: "credits",
			})
		}
		bucket := quotaBucket{Window: window.name, ResetTime: quotaResetTime(data, now)}
		var remaining float64
		switch {
		case hasUsed && hasLimit && limit > 0:
			remaining = (limit - used) / limit
			bucket.Description = fmt.Sprintf("%g / %g credits", used, limit)
		case hasPercent:
			remaining = (100 - percent) / 100
			bucket.Description = fmt.Sprintf("%g%% used", percent)
		}
		if bucket.Description != "" {
			remaining = min(1, max(0, remaining))
			bucket.RemainingFraction = &remaining
		}
		if bucket.RemainingFraction != nil || bucket.ResetTime != "" {
			group.Buckets = append(group.Buckets, bucket)
		}
	}
	if len(group.Buckets) != 0 {
		result.Groups = []quotaGroup{group}
	}
	return result
}

func quotaNumber(value any) (float64, bool) {
	var n float64
	var err error
	switch v := value.(type) {
	case float64:
		n = v
	case json.Number:
		n, err = v.Float64()
	case string:
		n, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
	default:
		return 0, false
	}
	return n, err == nil && n >= 0 && !math.IsInf(n, 0)
}

func quotaResetTime(data map[string]any, now time.Time) string {
	if stamp, ok := data["resets_at"].(string); ok {
		if reset, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp)); err == nil {
			return reset.UTC().Format(time.RFC3339)
		}
	}
	if epoch, ok := quotaNumber(data["resets_at"]); ok && epoch > 0 {
		if epoch < 1e11 {
			epoch *= 1e3
		}
		const maxRFC3339UnixMillis = 253402300799999
		if epoch <= maxRFC3339UnixMillis {
			return time.UnixMilli(int64(epoch)).UTC().Format(time.RFC3339)
		}
	}
	if minutes, ok := quotaNumber(data["resume_in_minutes"]); ok && minutes > 0 {
		if wait := minutes * float64(time.Minute); wait < float64(math.MaxInt64) {
			return now.Add(time.Duration(wait)).UTC().Format(time.RFC3339)
		}
	}
	return ""
}
