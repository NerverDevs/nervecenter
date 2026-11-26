// Package amazonquick integrates Amazon Quick (AWS Q / QuickWork) accounts into
// CLIProxyAPI as a provider named "amazonquick". Accounts are stored as
// auths/*.json files with {"type":"amazonquick", ...}; the file loader maps the
// type to the provider, so each account participates in routing, cooldown and
// failover like any other credential.
//
// This file ports the OAuth token refresh from the upstream Node bridge
// (plugin/oauth.mjs) so CLIProxyAPI can keep Amazon Quick tokens fresh.
package amazonquick

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// ProviderKey is the provider identifier for Amazon Quick accounts.
const ProviderKey = "amazonquick"

// refreshTimeout bounds a single credential refresh; timeouts are only used
// during credential acquisition, never after an upstream stream is open.
const refreshTimeout = 30 * time.Second

// expiredError marks a refresh the identity provider refused: the account must
// sign in again rather than be retried.
type expiredError struct{ msg string }

func (e *expiredError) Error() string { return e.msg }

func (*expiredError) StatusCode() int { return http.StatusUnauthorized }

var refusedRe = regexp.MustCompile(`(?i)invalid_(grant|client)|InvalidGrant|InvalidClient|UnauthorizedClient|unauthorized_client|ExpiredToken|expired`)

type tokenSet struct {
	access    string
	refresh   string
	idToken   string
	expiresIn int
}

// refreshTokens obtains and applies the timeout only to credential acquisition.
func refreshTokens(ctx context.Context, meta map[string]any, proxyURL string) (map[string]any, error) {
	transport, _, err := proxyutil.BuildHTTPTransport(proxyURL)
	if err != nil {
		return nil, errors.New("Amazon Quick: invalid refresh proxy configuration")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if transport != nil {
		client.Transport = transport
		defer transport.CloseIdleConnections()
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	return exchangeTokens(ctx, client, meta)
}

func usesFormRefresh(provider string) bool {
	return provider == "enterprise" || provider == "gateway"
}

func idTokenExpired(token string, now time.Time) bool {
	exp := numClaim(decodeJWT(token), "exp")
	return exp > 0 && exp <= float64(now.Unix())
}

func exchangeTokens(ctx context.Context, client *http.Client, meta map[string]any) (map[string]any, error) {
	refresh := metaString(meta, "refresh_token", "refresh")
	if refresh == "" || refresh == "none" {
		return nil, &expiredError{"amazon quick: no refresh token is stored; sign in again"}
	}
	provider := strings.ToLower(metaString(meta, "quick_provider", "quickProvider"))
	region := firstNonEmpty(metaString(meta, "idc_region", "idcRegion"), metaString(meta, "region"), "us-east-1")
	tokenEndpoint := metaString(meta, "token_endpoint", "tokenEndpoint")
	clientID := metaString(meta, "client_id", "clientId")
	clientSecret := metaString(meta, "client_secret", "clientSecret")

	var raw map[string]any
	var err error
	if usesFormRefresh(provider) {
		if tokenEndpoint == "" {
			return nil, &expiredError{"amazon quick: the account has no token endpoint; sign in again"}
		}
		form := url.Values{}
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", refresh)
		if clientID != "" {
			form.Set("client_id", clientID)
		}
		if clientSecret != "" {
			form.Set("client_secret", clientSecret)
		}
		if res := resourceFor(metaString(meta, "tenant_url", "tenantUrl")); res != "" {
			form.Set("resource", res)
		}
		raw, err = postForm(ctx, client, tokenEndpoint, form)
	} else {
		endpoint := tokenEndpoint
		if endpoint == "" {
			endpoint = fmt.Sprintf("https://oidc.%s.amazonaws.com/token", region)
		}
		raw, err = postJSON(ctx, client, endpoint, map[string]any{
			"clientId":     clientID,
			"clientSecret": clientSecret,
			"grantType":    "refresh_token",
			"refreshToken": refresh,
		})
	}
	if err != nil {
		var he *httpError
		if errors.As(err, &he) && (he.status == 401 || (he.status == 400 && refusedRe.MatchString(he.body))) {
			return nil, &expiredError{"Amazon Quick: invalid_grant; sign in again"}
		}
		return nil, err
	}

	tok := tokensFrom(raw)
	if tok.access == "" {
		return nil, fmt.Errorf("amazon quick: refresh returned no access_token")
	}

	patch := map[string]any{"type": ProviderKey, "access_token": tok.access}
	if tok.refresh != "" {
		patch["refresh_token"] = tok.refresh
	}
	if tok.idToken != "" {
		patch["id_token"] = tok.idToken
		if _, exists := meta["idToken"]; exists {
			patch["idToken"] = tok.idToken
		}
	} else if previous := metaString(meta, "id_token", "idToken"); previous != "" {
		if idTokenExpired(previous, time.Now()) {
			patch["id_token"] = ""
			if _, exists := meta["idToken"]; exists {
				patch["idToken"] = ""
			}
		}
	}

	var expiresAt time.Time
	if tok.expiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(tok.expiresIn) * time.Second)
	} else if claims := decodeJWT(tok.idToken); claims != nil {
		if exp := numClaim(claims, "exp"); exp > 0 {
			expiresAt = time.Unix(int64(exp), 0)
		}
	}
	if !expiresAt.IsZero() {
		patch["expired"] = expiresAt.UTC().Format(time.RFC3339)
		patch["expires"] = expiresAt.UnixMilli()
	}
	return patch, nil
}

func tokensFrom(raw map[string]any) tokenSet {
	return tokenSet{
		access:    firstString(raw, "access_token", "accessToken"),
		refresh:   firstString(raw, "refresh_token", "refreshToken"),
		idToken:   firstString(raw, "id_token", "idToken"),
		expiresIn: int(firstNumber(raw, "expires_in", "expiresIn")),
	}
}

// decodeJWT returns the claims of a JWT without verifying its signature.
func decodeJWT(token string) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		if payload, err = base64.StdEncoding.DecodeString(parts[1]); err != nil {
			return nil
		}
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

// resourceFor is the tenant as an OAuth audience (RFC 8707): https://<host>.
func resourceFor(tenantURL string) string {
	tenant := strings.TrimSpace(tenantURL)
	if tenant == "" {
		return ""
	}
	if !strings.Contains(tenant, "://") {
		tenant = "https://" + tenant
	}
	u, err := url.Parse(tenant)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s", u.Scheme, u.Hostname())
}

type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("Amazon Quick token endpoint returned HTTP %d", e.status)
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, payload map[string]any) (map[string]any, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return doRequest(ctx, client, endpoint, "application/json", bytes.NewReader(body))
}

func postForm(ctx context.Context, client *http.Client, endpoint string, form url.Values) (map[string]any, error) {
	return doRequest(ctx, client, endpoint, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
}

func doRequest(ctx context.Context, client *http.Client, endpoint, contentType string, body io.Reader) (map[string]any, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("Amazon Quick: invalid secure token endpoint")
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if errReq != nil {
		return nil, errors.New("Amazon Quick: invalid token request")
	}
	req.Header.Set("content-type", contentType)
	req.Header.Set("accept", "application/json")
	resp, errDo := client.Do(req)
	if errDo != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Amazon Quick: token exchange failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if errRead != nil || len(raw) > 1<<20 {
		return nil, errors.New("Amazon Quick: invalid token response body")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &httpError{status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}

	var out map[string]any
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("Amazon Quick: invalid token response JSON")
	}
	return out, nil
}

func metaString(m map[string]any, keys ...string) string {
	return firstString(m, keys...)
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstNumber(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return v
		case int:
			return float64(v)
		case json.Number:
			f, _ := v.Float64()
			return f
		case string:
			var f float64
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%g", &f); err == nil {
				return f
			}
		}
	}
	return 0
}

func numClaim(m map[string]any, key string) float64 {
	return firstNumber(m, key)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
