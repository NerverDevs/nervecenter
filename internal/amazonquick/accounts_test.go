package amazonquick

import (
	"strings"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestParseAccountImportLegacyFormats(t *testing.T) {
	const record = `{"email":"me@example.test","tenantUrl":"https://tenant.prod.plato.ai.aws.dev/","accessToken":"access","refreshToken":"refresh","idToken":"id","expiresAt":1893456000000,"idcRegion":"us-west-2","clientId":"client","clientSecret":"secret","proxyUrl":"direct"}`
	for _, raw := range []string{record, "[" + record + "]", `{"accounts":[` + record + `]}`} {
		accounts, err := ParseAccountImport([]byte(raw))
		if err != nil || len(accounts) != 1 {
			t.Fatalf("could not parse account: %v", err)
		}
		account := accounts[0]
		checks := map[string]string{
			"type": ProviderKey, "account_id": "me@example.test", "tenant_url": "https://tenant.prod.plato.ai.aws.dev",
			"ws_host": "tenant.prod.plato.ai.aws.dev", "token_endpoint": "https://oidc.us-west-2.amazonaws.com/token",
			"access_token": "access", "refresh_token": "refresh", "id_token": "id", "client_id": "client",
			"client_secret": "secret", "expired": "2030-01-01T00:00:00Z", "proxy_url": "direct",
		}
		for key, want := range checks {
			if account.Metadata[key] != want {
				t.Errorf("unexpected normalized %s", key)
			}
		}
		if account.Provider != ProviderKey || account.ProxyURL != "direct" || account.FileName != account.ID || !strings.HasPrefix(account.ID, "amazonquick-me_example.test-") {
			t.Fatal("unexpected credential identity")
		}
	}
}

func TestParseAccountImportRejectsInvalidBatch(t *testing.T) {
	const valid = `{"email":"me@example.test","tenant_url":"https://tenant.quick.aws.com","access_token":"secret-fixture"}`
	for _, tc := range []struct{ name, raw string }{
		{"invalid-object", `null`},
		{"wrong-wrapper-type", `{"accounts":{}}`},
		{"invalid-last-entry", `[` + valid + `,null]`},
		{"duplicate", `[` + valid + `,` + valid + `]`},
		{"same-email-different-id", `[` + valid + `,` + strings.Replace(valid, "{", `{"account_id":"different",`, 1) + `]`},
		{"untrusted-tenant", strings.Replace(valid, "tenant.quick.aws.com", "quick.aws.com.example.test", 1)},
		{"wrong-provider", strings.Replace(valid, "{", `{"type":"codex",`, 1)},
		{"bad-region", strings.Replace(valid, "{", `{"idc_region":"invalid/region",`, 1)},
		{"wrong-token-endpoint", strings.Replace(valid, "{", `{"token_endpoint":"https://other.example.test/token",`, 1)},
		{"wrong-websocket-host", strings.Replace(valid, "{", `{"ws_host":"other.example.test",`, 1)},
		{"wrong-websocket-path", strings.Replace(valid, "{", `{"ws_path":"wss://other.quick.aws.com/chat",`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts, err := ParseAccountImport([]byte(tc.raw))
			if err == nil || len(accounts) != 0 || strings.Contains(err.Error(), "secret-fixture") {
				t.Fatal("expected sanitized validation error and no account records")
			}
		})
	}
	other := strings.Replace(valid, "tenant.quick.aws.com", "other.quick.aws.com", 1)
	accounts, err := ParseAccountImport([]byte(`[` + valid + `,` + other + `]`))
	if err != nil || len(accounts) != 2 || accounts[0].ID == accounts[1].ID || SameAccount(accounts[0], accounts[1]) {
		t.Fatal("same email in a distinct tenant was incorrectly treated as the same account")
	}
}

func TestAmazonQuickImportRefreshOnlyRequiresOIDCClientID(t *testing.T) {
	const basic = `{"email":"me@example.test","tenant_url":"https://tenant.quick.aws.com","refresh_token":"fixture"`
	if accounts, err := ParseAccountImport([]byte(basic + `}`)); len(accounts) != 0 || err == nil || !strings.Contains(err.Error(), "client_id") {
		t.Fatal("accepted a refresh-only OIDC account without a client ID")
	}
	if accounts, err := ParseAccountImport([]byte(basic + `,"clientId":"oidc-client"}`)); len(accounts) != 1 || err != nil {
		t.Fatalf("rejected a refresh-only OIDC account with a client ID: %v", err)
	}
}

func TestAmazonQuickReloginPreservesOnlyTrustedWebSocketEndpoints(t *testing.T) {
	for _, meta := range []map[string]any{
		{"wsHost": "untrusted.example.test", "wsPath": "/chat"},
		{"ws_host": "tenant.quick.aws.com", "ws_path": "wss://other.quick.aws.com/chat"},
	} {
		candidate := &coreauth.Auth{Metadata: map[string]any{"ws_host": "tenant.quick.aws.com", "ws_path": ""}}
		if err := PreserveWebSocketSettings(&coreauth.Auth{Metadata: meta}, candidate); err == nil {
			t.Fatal("preserved an invalid legacy WebSocket endpoint")
		}
		if candidate.Metadata["ws_host"] != "tenant.quick.aws.com" || candidate.Metadata["ws_path"] != "" {
			t.Fatal("invalid endpoint overwrote the candidate's settings")
		}
	}
}
