package amazonquick

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func quotaTestAuth() *coreauth.Auth {
	return &coreauth.Auth{Provider: ProviderKey, Metadata: map[string]any{
		"tenant_url": "https://fixture.quick.aws.com/", "access_token": "access-fixture",
		"id_token": "id-fixture", "refresh_token": "refresh-fixture",
	}}
}

// Route only the test's trusted tenant name to the local TLS fixture.
func quotaTestTransport(t *testing.T, handler http.HandlerFunc) *http.Transport {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig.ServerName = "127.0.0.1"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "fixture.quick.aws.com:443" {
			t.Errorf("unexpected upstream dial: %s", addr)
			return nil, errors.New("unexpected upstream dial")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

func TestAmazonQuickQuotaFetchReadOnly(t *testing.T) {
	const fixture = `{"eventResponse":{"invokeAgentResponse":"{\"statusCode\":\"200\",\"body\":\"{\\\"subscription\\\":{\\\"subscription_type\\\":\\\"PRO\\\"},\\\"monthly\\\":{\\\"used\\\":25.5,\\\"limit\\\":100}}\"}"}}`
	var calls atomic.Int32
	transport := quotaTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != quotaPath || r.URL.RawQuery != "" || r.Host != "fixture.quick.aws.com" {
			t.Error("unexpected profile request target")
		}
		if r.Header.Get("Authorization") != "Bearer access-fixture" || r.Header.Get("X-Amzn-Qs-Internal-Trace-Id") == "" {
			t.Error("quota request did not use the access token and trace ID")
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil || ojson.GetBytes(body, "eventType").String() != "invokeAgent" ||
			ojson.GetBytes(body, "eventBody.invokeAgent.path").String() != "profile/usage" ||
			ojson.GetBytes(body, "eventBody.invokeAgent.queryParams._method").String() != http.MethodGet {
			t.Error("quota request is not the read-only profile/usage operation")
		}
		if strings.Contains(string(body), "refresh-fixture") || strings.Contains(string(body), "id-fixture") {
			t.Error("quota request contained credentials besides the access header")
		}
		_, _ = io.WriteString(w, fixture)
	})
	quota, errFetch := fetchQuota(context.Background(), quotaTestAuth(), transport)
	if errFetch != nil {
		t.Fatal(errFetch)
	}
	if calls.Load() != 1 || quota.Subscription == nil || quota.Subscription.Plan != "Pro" || len(quota.Groups) != 1 || len(quota.Groups[0].Buckets) != 1 {
		t.Fatalf("unexpected quota: %#v, calls=%d", quota, calls.Load())
	}
	bucket := quota.Groups[0].Buckets[0]
	if bucket.Window != "Monthly" || bucket.RemainingFraction == nil || *bucket.RemainingFraction != 0.745 || bucket.Description != "25.5 / 100 credits" {
		t.Fatalf("unexpected monthly quota: %#v", bucket)
	}
}

func TestAmazonQuickQuotaPreservesPartialData(t *testing.T) {
	now := time.Date(2026, 11, 25, 4, 20, 0, 0, time.UTC)
	quota, errDecode := decodeQuotaResponse([]byte(`{
		"subscription":{"subscription_type":"unrecognized-secret"},
		"monthly":{"limit":"100","used":"unavailable","resets_at":"2026-12-01T08:00:00+08:00"},
		"session":{"percent":"100","resume_in_minutes":"5"},
		"overage_monthly":{"used":0,"limit":0,"resets_at":1796083200000}
	}`), now)
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	out, errMarshal := json.Marshal(quota)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if ojson.GetBytes(out, "subscription").Exists() || strings.Contains(string(out), "unrecognized-secret") {
		t.Fatal("unrecognized plan should not appear in the response")
	}
	if len(quota.Summary) != 3 || quota.Summary[0].Key != "monthly_limit" || quota.Summary[0].Value != 100 ||
		quota.Summary[1].Key != "overage_monthly" || quota.Summary[1].Value != 0 {
		t.Fatalf("missing or invalid data must not appear as zero: %#v", quota.Summary)
	}
	buckets := quota.Groups[0].Buckets
	if len(buckets) != 3 || buckets[0].ResetTime != "2026-12-01T00:00:00Z" || buckets[0].RemainingFraction != nil ||
		buckets[1].ResetTime != "2026-11-25T04:25:00Z" || buckets[1].RemainingFraction == nil || *buckets[1].RemainingFraction != 0 ||
		buckets[2].ResetTime != "2026-12-01T00:00:00Z" || buckets[2].RemainingFraction != nil {
		t.Fatalf("unexpected partial reset data: %#v", buckets)
	}
	if ojson.GetBytes(out, "groups.0.buckets.0.remainingFraction").Exists() ||
		!ojson.GetBytes(out, "groups.0.buckets.1.remainingFraction").Exists() {
		t.Fatal("unknown remaining quota must be omitted, but known zero must be retained")
	}
	for _, malformed := range []string{`{`, `null`, `{"eventResponse":{}}`,
		`{"invokeAgentResponse":{"statusCode":"200bad","body":{"session":{"percent":50}}}}`,
		`{"monthly":{"used":"NaN","limit":"Inf","percent":"5 extra"}}`} {
		if _, err := decodeQuotaResponse([]byte(malformed), now); err == nil {
			t.Errorf("malformed profile accepted: %s", malformed)
		}
	}
}

func TestAmazonQuickQuotaRejectsUpstreamFailuresWithoutLeakingBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"redirect", http.StatusTemporaryRedirect, "secret-marker", "HTTP 307"},
		{"http rejection", http.StatusUnauthorized, "secret-marker", "HTTP 401"},
		{"application rejection", http.StatusOK, `{"invokeAgentResponse":{"status":403,"body":"secret-marker"}}`, "status 403"},
		{"body size", http.StatusOK, strings.Repeat("x", quotaMaxBody+1), "size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			transport := quotaTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/not-the-quota-operation")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, errFetch := fetchQuota(context.Background(), quotaTestAuth(), transport)
			if errFetch == nil || !strings.Contains(errFetch.Error(), tc.want) || strings.Contains(errFetch.Error(), "secret-marker") {
				t.Fatalf("incorrect sanitized error: %v", errFetch)
			}
			if calls.Load() != 1 {
				t.Fatalf("quota fetch made %d requests, want one", calls.Load())
			}
		})
	}
}

func TestAmazonQuickQuotaValidatesTenantBeforeSendingCredentials(t *testing.T) {
	for _, tenant := range []string{"", "http://fixture.quick.aws.com", "https://quick.aws.com.example.net", "https://notquick.aws.com",
		"https://quick.aws.com@other.example", "https://user:password@quick.aws.com", "https://fixture.quick.aws.com:8443",
		"https://fixture.quick.aws.com/alternate", "https://fixture.quick.aws.com/?redirect=secret", "https://fixture.quick.aws.com/#frag",
		"https://127.0.0.1", "https://tenant.us-east-1.beta.plato.ai.aws.dev", "https://tenant.prod.plato.ai.aws.dev.example.net"} {
		endpoint, err := quotaEndpoint(tenant)
		if endpoint != nil || clienterror.HTTPStatusFromError(err) != http.StatusUnprocessableEntity || strings.Contains(err.Error(), "secret") {
			t.Errorf("bad tenant endpoint was not safely rejected: %q: %v", tenant, err)
		}
	}
	for _, tenant := range []string{"tenant.quick.aws.com", "https://tenant.us-east-1.quicksight.aws.amazon.com/", "https://devtest.quicksuite.aws.dev:443", "https://tenant.us-east-1.prod.plato.ai.aws.dev"} {
		endpoint, err := quotaEndpoint(tenant)
		if err != nil || endpoint.Scheme != "https" || endpoint.Path != quotaPath {
			t.Errorf("trusted tenant was not accepted: %q: %v", tenant, err)
		}
	}
	transport := quotaTestTransport(t, func(http.ResponseWriter, *http.Request) {
		t.Error("incomplete or expired credential reached upstream")
	})
	for _, tc := range []struct{ key, value, want string }{
		{"access_token", "", "access token is required"},
		{"expired", "2000-01-01T00:00:00Z", "access token is expired"},
	} {
		auth := quotaTestAuth()
		auth.Metadata[tc.key] = tc.value
		_, errFetch := fetchQuota(context.Background(), auth, transport)
		if clienterror.HTTPStatusFromError(errFetch) != http.StatusUnprocessableEntity || !strings.Contains(errFetch.Error(), tc.want) {
			t.Errorf("invalid credential was not rejected: %v", errFetch)
		}
	}
}

func TestAmazonQuickQuotaUsesCredentialThenGlobalProxy(t *testing.T) {
	proxy := func(calls *atomic.Int32) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method != http.MethodConnect || r.Host != "fixture.quick.aws.com:443" || r.Header.Get("Authorization") != "" {
				t.Error("unsafe request sent to the HTTPS tunnel proxy")
			}
			http.Error(w, "proxy-error-marker", http.StatusBadGateway)
		}))
		t.Cleanup(server.Close)
		return server
	}
	var localCalls, globalCalls atomic.Int32
	localProxy := proxy(&localCalls)
	globalProxy := proxy(&globalCalls)
	cfg := &config.Config{}
	cfg.ProxyURL = globalProxy.URL
	ctx := clipexec.WithRequestProxyURL(context.Background(), "invalid://request-override")
	for _, location := range []string{"auth", "metadata", "global"} {
		auth := quotaTestAuth()
		switch location {
		case "auth":
			auth.ProxyURL = localProxy.URL
		case "metadata":
			auth.Metadata["proxy_url"] = localProxy.URL
		}
		if _, errFetch := FetchQuota(ctx, cfg, auth); errFetch == nil || errFetch.Error() != "Amazon Quick quota: upstream request failed" {
			t.Fatalf("%s proxy error not sanitized: %v", location, errFetch)
		}
	}
	if localCalls.Load() != 2 || globalCalls.Load() != 1 {
		t.Fatalf("proxy selection: local=%d global=%d", localCalls.Load(), globalCalls.Load())
	}
}
