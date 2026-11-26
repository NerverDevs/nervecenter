package amazonquick

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

func TestAmazonQuickExchangeRotatesLegacyCredential(t *testing.T) {
	cases := []struct{ name, provider, contentType string }{
		{"social", "social", "application/json"},
		{"enterprise", "enterprise", "application/x-www-form-urlencoded"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.Header.Get("Content-Type") != test.contentType {
					t.Errorf("unexpected token request: %s %s", r.Method, r.Header.Get("Content-Type"))
				}
				if test.provider == "enterprise" {
					if r.FormValue("refresh_token") != "old-refresh" || r.FormValue("grant_type") != "refresh_token" {
						t.Error("form omitted refresh parameters")
					}
				} else {
					body, err := io.ReadAll(r.Body)
					if err != nil || ojson.GetBytes(body, "refreshToken").String() != "old-refresh" || ojson.GetBytes(body, "grantType").String() != "refresh_token" {
						t.Error("JSON omitted refresh parameters")
					}
				}
				_, _ = io.WriteString(w, `{"accessToken":"new-access","refreshToken":"new-refresh","idToken":"new-id","expiresIn":300}`)
			}))
			t.Cleanup(srv.Close)
			meta := map[string]any{"quickProvider": test.provider, "tokenEndpoint": srv.URL, "refresh": "old-refresh", "idToken": "old-id"}
			patch, err := exchangeTokens(t.Context(), srv.Client(), meta)
			if err != nil {
				t.Fatal(err)
			}
			expires, errTime := time.Parse(time.RFC3339, metaString(patch, "expired"))
			if patch["access_token"] != "new-access" || patch["refresh_token"] != "new-refresh" || patch["id_token"] != "new-id" || patch["idToken"] != "new-id" || errTime != nil || !expires.After(time.Now()) {
				t.Fatal("refresh did not produce a complete rotated credential snapshot")
			}
			if meta["refresh"] != "old-refresh" || meta["idToken"] != "old-id" {
				t.Fatal("refresh mutated the input metadata")
			}
		})
	}
}

func TestAmazonQuickExchangeDoesNotKeepExpiredIDToken(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"accessToken":"new-access","expiresIn":300}`)
	}))
	t.Cleanup(srv.Close)
	expiredJWT := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1}`)) + ".signature"
	patch, err := exchangeTokens(t.Context(), srv.Client(), map[string]any{"token_endpoint": srv.URL, "refresh_token": "old", "idToken": expiredJWT})
	if err != nil {
		t.Fatal(err)
	}
	if patch["id_token"] != "" || patch["idToken"] != "" {
		t.Fatal("the expired ID token would shadow the new access token")
	}
	if _, exists := patch["refresh_token"]; exists {
		t.Fatal("a response without a refresh token would overwrite the saved token")
	}
}

func TestAmazonQuickRefreshRefusalDoesNotEchoResponseBody(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","detail":"secret-sample"}`)
	}))
	t.Cleanup(srv.Close)
	_, err := exchangeTokens(t.Context(), srv.Client(), map[string]any{"token_endpoint": srv.URL, "refresh_token": "old"})
	var expired *expiredError
	if !errors.As(err, &expired) || strings.Contains(err.Error(), "secret-sample") {
		t.Fatalf("unexpected refresh refusal: %v", err)
	}
}

func TestAmazonQuickWebSocketSelectsUnexpiredTokenAtDial(t *testing.T) {
	id := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":2000}`)) + ".signature"
	meta := map[string]any{"idToken": id, "access_token": "new-access"}
	if got := websocketToken(meta, time.Unix(1999, 0)); got != id {
		t.Fatal("valid ID token was not preferred")
	}
	if got := websocketToken(meta, time.Unix(2000, 0)); got != "new-access" {
		t.Fatal("expired ID token shadowed the current access token")
	}
}
