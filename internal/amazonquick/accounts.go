package amazonquick

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const maxImportedAccounts = 100

var awsRegionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+){1,4}-[0-9]+$`)
var fileLabelPattern = regexp.MustCompile(`[^a-z0-9._-]+`)

func isAWSRegion(region string) bool {
	return len(region) <= 32 && awsRegionPattern.MatchString(region)
}

func isQuickServiceHost(host string) bool {
	for _, domain := range []string{"quick.aws.com", "quicksight.aws.amazon.com", "quicksuite.aws.dev", "quicksight.aws.dev", "prod.plato.ai.aws.dev"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func quickHTTPSOrigin(raw string) *url.URL {
	if raw = strings.TrimSpace(raw); raw == "" {
		return nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || strings.HasSuffix(u.Host, ":") ||
		(u.Port() != "" && u.Port() != "443") || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") ||
		u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if !isQuickServiceHost(host) {
		return nil
	}
	return &url.URL{Scheme: "https", Host: host}
}

func oidcOrigin(region string) string { return "https://oidc." + region + ".amazonaws.com" }

func validImportedTokenEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(raw, "#") || (u.Port() != "" && u.Port() != "443") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if region, ok := strings.CutPrefix(host, "oidc."); ok && strings.HasSuffix(region, ".amazonaws.com") {
		return isAWSRegion(strings.TrimSuffix(region, ".amazonaws.com")) && u.Path == "/token"
	}
	if prefix, ok := strings.CutSuffix(host, ".amazoncognito.com"); ok {
		domain, region, found := strings.Cut(prefix, ".auth.")
		return found && domain != "" && !strings.Contains(domain, ".") && isAWSRegion(region) && u.Path == "/oauth2/token"
	}
	return isQuickServiceHost(host) && (u.Path == "/token" || u.Path == "/oauth/token" || u.Path == "/oauth2/token")
}

// ParseAccountImport accepts legacy account objects, arrays, and accounts.json wrappers.
// It validates the entire batch before the caller writes any account.
func ParseAccountImport(raw []byte) ([]*coreauth.Auth, error) {
	raw = bytes.TrimSpace(raw)
	var records []map[string]any
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &records); err != nil {
			return nil, errors.New("invalid Amazon Quick account array")
		}
	} else {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			return nil, errors.New("invalid Amazon Quick account JSON")
		}
		if wrapped, exists := object["accounts"]; exists {
			if err := json.Unmarshal(wrapped, &records); err != nil {
				return nil, errors.New("invalid Amazon Quick accounts array")
			}
		} else {
			var record map[string]any
			if err := json.Unmarshal(raw, &record); err != nil {
				return nil, errors.New("invalid Amazon Quick account JSON")
			}
			records = []map[string]any{record}
		}
	}
	if len(records) == 0 || len(records) > maxImportedAccounts {
		return nil, fmt.Errorf("provide between 1 and %d Amazon Quick accounts", maxImportedAccounts)
	}
	out := make([]*coreauth.Auth, 0, len(records))
	for i, record := range records {
		account, err := normalizeAccount(record)
		if err != nil {
			return nil, fmt.Errorf("account %d: %w", i+1, err)
		}
		for _, previous := range out {
			if previous.ID == account.ID || SameAccount(previous, account) {
				return nil, fmt.Errorf("account %d: duplicate account in import", i+1)
			}
		}
		out = append(out, account)
	}
	return out, nil
}

func normalizeAccount(record map[string]any) (*coreauth.Auth, error) {
	if raw, exists := record["type"]; exists {
		if value, ok := raw.(string); !ok || !strings.EqualFold(strings.TrimSpace(value), ProviderKey) {
			return nil, errors.New("credential type must be amazonquick")
		}
	}
	email := firstString(record, "email", "userName")
	identity := firstNonEmpty(firstString(record, "account_id", "accountId"), email, firstString(record, "actor_arn", "actorArn"))
	if identity == "" || len(identity) > 512 || len(email) > 512 || strings.ContainsAny(identity+email, "\r\n\x00") {
		return nil, errors.New("credential requires a valid account identity")
	}
	tenant := quickHTTPSOrigin(firstString(record, "tenant_url", "tenantUrl"))
	if tenant == nil {
		return nil, errors.New("tenant_url must be an HTTPS Amazon Quick tenant origin")
	}
	region := firstNonEmpty(firstString(record, "region"), "us-east-1")
	idcRegion := firstNonEmpty(firstString(record, "idc_region", "idcRegion"), region)
	if !isAWSRegion(region) || !isAWSRegion(idcRegion) {
		return nil, errors.New("invalid AWS region")
	}
	provider := strings.ToLower(firstNonEmpty(firstString(record, "quick_provider", "quickProvider"), "social"))
	endpoint := firstString(record, "token_endpoint", "tokenEndpoint")
	if endpoint == "" && provider != "gateway" && provider != "enterprise" {
		endpoint = oidcOrigin(idcRegion) + "/token"
	}
	if endpoint != "" && !validImportedTokenEndpoint(endpoint) {
		return nil, errors.New("invalid Amazon Quick token endpoint")
	}
	access := firstString(record, "access_token", "access", "accessToken")
	idToken := firstString(record, "id_token", "idToken")
	refresh := firstString(record, "refresh_token", "refresh", "refreshToken")
	if refresh == "none" {
		refresh = ""
	}
	if access == "" && idToken == "" {
		if refresh == "" || endpoint == "" {
			return nil, errors.New("credential requires an access or ID token, or a usable refresh token")
		}
		if !usesFormRefresh(provider) && firstString(record, "client_id", "clientId") == "" {
			return nil, errors.New("credential with only a refresh token requires client_id for OIDC refresh")
		}
	}
	wsPath := firstString(record, "ws_path", "wsPath")
	wsHost, errWS := normalizeWebSocketEndpoint(firstNonEmpty(firstString(record, "ws_host", "wsHost"), tenant.Host), wsPath, provider)
	if errWS != nil {
		return nil, errWS
	}

	metadata := map[string]any{
		"type": ProviderKey, "email": email, "account_id": identity,
		"access_token": access, "id_token": idToken, "refresh_token": refresh,
		"tenant_url": tenant.String(), "ws_host": wsHost, "ws_path": wsPath,
		"region": region, "idc_region": idcRegion, "quick_provider": provider,
		"stage": firstNonEmpty(firstString(record, "stage"), "prod"), "token_endpoint": endpoint,
		"device_id": firstNonEmpty(firstString(record, "device_id", "deviceId"), uuid.NewString()),
	}
	for _, keys := range [][]string{
		{"client_id", "clientId"}, {"client_secret", "clientSecret"}, {"proxy_url", "proxyUrl"},
		{"issuer_url", "issuerUrl"}, {"redirect_uri", "redirectUri"}, {"actor_arn", "actorArn"},
		{"aws_account_id", "awsAccountId"}, {"display_name", "displayName"}, {"account_name", "accountName"},
	} {
		if val := firstString(record, keys...); val != "" {
			metadata[keys[0]] = val
		}
	}
	for _, key := range []string{"disabled", "prefix", "priority", "weight", "excluded_models", "note"} {
		if val, ok := record[key]; ok {
			metadata[key] = val
		}
	}
	stamp, errExpiry := accountExpiry(record)
	if errExpiry != nil {
		return nil, errExpiry
	}
	if !stamp.IsZero() {
		metadata["expires"], metadata["expired"] = stamp.UnixMilli(), stamp.UTC().Format(time.RFC3339)
	}
	label := strings.Trim(fileLabelPattern.ReplaceAllString(strings.ToLower(firstNonEmpty(email, identity)), "_"), "._-")
	if len(label) > 55 {
		label = label[:55]
	}
	hash := sha256.Sum256([]byte(tenant.Host + "\x00" + strings.ToLower(identity)))
	name := fmt.Sprintf("amazonquick-%s-%x.json", firstNonEmpty(label, "account"), hash[:12])
	disabled, _ := metadata["disabled"].(bool)
	return &coreauth.Auth{ID: name, FileName: name, Provider: ProviderKey, Label: firstNonEmpty(email, identity),
		Metadata: metadata, ProxyURL: firstString(metadata, "proxy_url"), Disabled: disabled}, nil
}

func normalizeWebSocketEndpoint(host, path, provider string) (string, error) {
	origin := quickHTTPSOrigin(strings.Replace(host, "wss://", "https://", 1))
	if origin == nil {
		return "", errors.New("invalid Amazon Quick WebSocket host")
	}
	if _, err := dialInfo(session{jwt: "validation", wsHost: origin.Host, wsPath: path, provider: provider}); err != nil {
		return "", errors.New("invalid Amazon Quick WebSocket path")
	}
	return origin.Host, nil
}

// PreserveWebSocketSettings carries custom endpoints through reauthorization,
// subject to the same host and path checks as account import.
func PreserveWebSocketSettings(existing, candidate *coreauth.Auth) error {
	host := firstNonEmpty(metaString(existing.Metadata, "ws_host", "wsHost"), metaString(candidate.Metadata, "ws_host"))
	path := firstNonEmpty(metaString(existing.Metadata, "ws_path", "wsPath"), metaString(candidate.Metadata, "ws_path"))
	host, err := normalizeWebSocketEndpoint(host, path, metaString(candidate.Metadata, "quick_provider"))
	if err != nil {
		return err
	}
	candidate.Metadata["ws_host"] = host
	candidate.Metadata["ws_path"] = path
	return nil
}

func accountExpiry(record map[string]any) (time.Time, error) {
	if expired := firstString(record, "expired"); expired != "" {
		stamp, err := time.Parse(time.RFC3339, expired)
		if err != nil {
			return time.Time{}, errors.New("invalid credential expiration time")
		}
		return stamp, nil
	}
	if epoch := firstNumber(record, "expires", "expires_at", "expiresAt"); epoch > 0 {
		if epoch < 1e11 {
			epoch *= 1e3
		}
		if epoch > 253402300799999 {
			return time.Time{}, errors.New("invalid credential expiration time")
		}
		return time.UnixMilli(int64(epoch)), nil
	}
	return time.Time{}, nil
}

// SameAccount detects legacy files for the same account before creating a new writer.
// The same email may belong to different tenants.
func SameAccount(existing, candidate *coreauth.Auth) bool {
	if existing == nil || candidate == nil || !strings.EqualFold(existing.Provider, ProviderKey) {
		return false
	}
	a := quickHTTPSOrigin(firstString(existing.Metadata, "tenant_url", "tenantUrl"))
	b := quickHTTPSOrigin(firstString(candidate.Metadata, "tenant_url", "tenantUrl"))
	if a == nil || b == nil || a.Host != b.Host {
		return false
	}
	for _, key := range [][]string{{"account_id", "accountId"}, {"email"}, {"actor_arn", "actorArn"}} {
		if id := firstString(existing.Metadata, key...); id != "" && strings.EqualFold(id, firstString(candidate.Metadata, key...)) {
			return true
		}
	}
	return false
}
