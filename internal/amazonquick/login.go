package amazonquick

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const quickRedirect = "http://127.0.0.1:18080"

// Login holds the private PKCE and discovery state for one browser sign-in.
// The caller serializes its steps and enforces a session lifetime.
type Login struct {
	state, verifier, nonce string
	stage, region, proxy   string
	tenant, issuer, idc    string
	clientID, clientSecret string
}

func NewLogin(stage, region, proxy string) (*Login, error) {
	stage = strings.ToLower(firstNonEmpty(stage, "prod"))
	if stage != "prod" && stage != "devtest" {
		return nil, invalidLogin("stage must be prod or devtest")
	}
	region = firstNonEmpty(region, "us-east-1")
	if !isAWSRegion(region) {
		return nil, invalidLogin("invalid AWS region")
	}
	var verifier [32]byte
	if _, err := rand.Read(verifier[:]); err != nil {
		return nil, errors.New("could not generate Amazon Quick PKCE verifier")
	}
	return &Login{state: rand.Text(), verifier: base64.RawURLEncoding.EncodeToString(verifier[:]), nonce: rand.Text(),
		stage: stage, region: region, proxy: proxy}, nil
}

func (l *Login) State() string { return l.state }

func (l *Login) DiscoveryURL() string {
	base := "https://quick.aws.com/sn"
	if l.stage == "devtest" {
		base = "https://devtest.quicksuite.aws.dev/sn"
	}
	return base + "?" + url.Values{"qwSurface": {fmt.Sprintf("desktop:%s:18080:%s", l.nonce, defaultAppVersion)}}.Encode()
}

func invalidLogin(message string) error {
	return coreauth.NewRequestScopedError(message, http.StatusBadRequest)
}

func quickCallback(raw string, discovery bool) (url.Values, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.Host != "127.0.0.1:18080" || u.User != nil || u.RawPath != "" ||
		strings.Contains(raw, "#") || (!discovery && u.Path != "" && u.Path != "/") {
		return nil, invalidLogin("expected the Amazon Quick loopback callback URL")
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, invalidLogin("invalid callback query")
	}
	for _, values := range values {
		if len(values) != 1 {
			return nil, invalidLogin("ambiguous callback query")
		}
	}
	return values, nil
}

func (l *Login) Discover(ctx context.Context, callback string) (string, error) {
	q, err := quickCallback(callback, true)
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("nonce")), []byte(l.nonce)) != 1 {
		return "", invalidLogin("Amazon Quick discovery nonce is missing or does not match")
	}
	if q.Get("error") != "" {
		return "", invalidLogin("Amazon Quick discovery was not approved")
	}
	return l.Authorize(ctx,
		firstNonEmpty(q.Get("tenantUrl"), q.Get("tenant_url")),
		firstNonEmpty(q.Get("issuerUrl"), q.Get("issuer_url"), q.Get("issuer")),
		firstNonEmpty(q.Get("idcRegion"), q.Get("idc_region")))
}

// Authorize registers a client with the discovered or explicitly selected issuer.
// The issuer is data for AWS, never a URL fetched by CPA.
func (l *Login) Authorize(ctx context.Context, tenant, issuer, idc string) (string, error) {
	if l.clientID != "" {
		return "", invalidLogin("Amazon Quick discovery is already complete")
	}
	origin := quickHTTPSOrigin(tenant)
	if origin == nil {
		return "", invalidLogin("tenant_url must be an HTTPS Amazon Quick tenant origin")
	}
	issuerURL, errIssuer := url.Parse(strings.TrimSpace(issuer))
	if errIssuer != nil || issuerURL.Scheme != "https" || issuerURL.Hostname() == "" || issuerURL.User != nil ||
		issuerURL.RawQuery != "" || issuerURL.ForceQuery || strings.Contains(issuer, "#") ||
		(issuerURL.Port() != "" && issuerURL.Port() != "443") {
		return "", invalidLogin("issuer_url must be a secure IAM Identity Center issuer URL")
	}
	idc = firstNonEmpty(idc, l.region)
	if !isAWSRegion(idc) {
		return "", invalidLogin("invalid IAM Identity Center region")
	}
	scope := "quicksight:read_write"
	if l.stage == "devtest" {
		scope = "quicksight_test:read_write"
	}
	client, closeClient, errClient := l.httpClient()
	if errClient != nil {
		return "", errClient
	}
	defer closeClient()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	oidc := oidcOrigin(idc)
	reg, errReg := postJSON(ctx, client, oidc+"/client/register", map[string]any{
		"clientName": "AmazonQuick-Desktop", "clientType": "public", "scopes": []string{scope},
		"grantTypes": []string{"authorization_code", "refresh_token"}, "redirectUris": []string{quickRedirect}, "issuerUrl": issuerURL.String(),
	})
	if errReg != nil {
		return "", errors.New("Amazon Quick client registration failed")
	}
	clientID := firstString(reg, "clientId", "client_id")
	if clientID == "" {
		return "", errors.New("Amazon Quick client registration returned no client ID")
	}
	l.clientID, l.clientSecret = clientID, firstString(reg, "clientSecret", "client_secret")
	l.tenant, l.issuer, l.idc = origin.String(), issuerURL.String(), idc
	challenge := sha256.Sum256([]byte(l.verifier))
	return oidc + "/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {l.clientID}, "redirect_uri": {quickRedirect}, "scope": {scope},
		"state": {l.state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"}, "prompt": {"login"},
	}.Encode(), nil
}

// Complete validates the authorization redirect and consumes the code once.
func (l *Login) Complete(ctx context.Context, redirect string) (*coreauth.Auth, error) {
	if l.clientID == "" || l.verifier == "" {
		return nil, invalidLogin("Amazon Quick authorization is not ready or has already been used")
	}
	q, err := quickCallback(redirect, false)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(l.state)) != 1 {
		return nil, invalidLogin("Amazon Quick authorization state is missing or does not match")
	}
	if q.Get("error") != "" {
		return nil, invalidLogin("Amazon Quick authorization was not approved")
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		return nil, invalidLogin("Amazon Quick authorization code is missing")
	}
	client, closeClient, errClient := l.httpClient()
	if errClient != nil {
		return nil, errClient
	}
	defer closeClient()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	verifier := l.verifier
	l.verifier = ""
	endpoint := oidcOrigin(l.idc) + "/token"
	raw, errToken := postJSON(ctx, client, endpoint, map[string]any{
		"clientId": l.clientID, "clientSecret": l.clientSecret, "grantType": "authorization_code",
		"redirectUri": quickRedirect, "codeVerifier": verifier, "code": code,
	})
	if errToken != nil {
		return nil, errors.New("Amazon Quick authorization code exchange failed")
	}
	tokens := tokensFrom(raw)
	if tokens.access == "" {
		return nil, errors.New("Amazon Quick authorization did not return an access token")
	}
	info, errInfo := quickUserInfo(ctx, client, l.tenant, tokens.access)
	if errInfo != nil {
		return nil, errInfo
	}
	email := firstString(info, "email", "emailAddress")
	actor := firstString(info, "userArn", "user_arn")
	user := firstString(info, "userName", "user_name", "username")
	meta := map[string]any{
		"email": firstNonEmpty(email, user), "account_id": firstNonEmpty(email, actor, user), "actor_arn": actor,
		"aws_account_id": firstString(info, "awsAccountId", "aws_account_id", "accountId"),
		"account_name":   firstString(info, "accountName", "account_name"), "display_name": firstString(info, "displayName", "display_name"),
		"access_token": tokens.access, "refresh_token": tokens.refresh, "id_token": tokens.idToken,
		"region": l.region, "idc_region": l.idc, "tenant_url": l.tenant, "issuer_url": l.issuer, "stage": l.stage,
		"client_id": l.clientID, "client_secret": l.clientSecret, "token_endpoint": endpoint, "redirect_uri": quickRedirect,
	}
	if tokens.expiresIn > 0 && tokens.expiresIn <= 365*24*60*60 {
		meta["expired"] = time.Now().Add(time.Duration(tokens.expiresIn) * time.Second).UTC().Format(time.RFC3339)
	} else if exp := numClaim(decodeJWT(tokens.idToken), "exp"); exp > 0 && exp <= 253402300799 {
		meta["expired"] = time.Unix(int64(exp), 0).UTC().Format(time.RFC3339)
	}
	account, errAccount := normalizeAccount(meta)
	if errAccount != nil {
		return nil, errors.New("Amazon Quick user-info did not identify a usable account")
	}
	return account, nil
}

func (l *Login) httpClient() (*http.Client, func(), error) {
	transport, _, err := proxyutil.BuildHTTPTransport(l.proxy)
	if err != nil {
		return nil, nil, invalidLogin("invalid Amazon Quick login proxy configuration")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	closeClient := func() {}
	if transport != nil {
		client.Transport = transport
		closeClient = transport.CloseIdleConnections
	}
	return client, closeClient, nil
}

func quickUserInfo(ctx context.Context, client *http.Client, tenant, access string) (map[string]any, error) {
	failure := errors.New("Amazon Quick user-info request failed")
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, tenant+"/integration/quick-work/user-info", strings.NewReader("{}"))
	if errReq != nil {
		return nil, failure
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+access)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, failure
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Amazon Quick user-info returned HTTP %d", resp.StatusCode)
	}
	const maxBody = 1 << 20
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	var info map[string]any
	if errRead != nil || len(raw) > maxBody || json.Unmarshal(raw, &info) != nil || info == nil {
		return nil, failure
	}
	if nested, ok := info["userInfo"].(map[string]any); ok {
		info = nested
	}
	return info, nil
}
