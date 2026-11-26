# Amazon Quick

CLIProxyAPI serves Amazon Quick chat using credentials from existing account files, browser sign-in, or JSON import. It includes a built-in management page and native v8 proxy pool administration. Chat is text-only. Multimodal content, Responses compaction, and token counting are not supported.

1. Place the existing account JSON, with `"type": "amazonquick"`, in `auth-dir`. Keep the file private. The integration reads the legacy token (`id_token` or `access_token`), `ws_host`, and optional `ws_path`, `quick_provider`, and `proxy_url` metadata. The refresh fields from the legacy account file should remain intact.
2. Start CLIProxyAPI with the configured `auth-dir`. Confirm `smart`, `fast`, `balanced`, and `amazonquick-auto` in `GET /v1/models`. The IDs are agent modes, not guarantees about which backing model Quick selects. Use `amazonquick-auto` for Quick automatic routing; the bare `auto` name remains the proxy-wide model selector. Set the credential's standard `prefix` if the mode IDs conflict with other providers.
3. Send an OpenAI chat completions request using one of those IDs (for example, `{"model":"smart","messages":[{"role":"user","content":"Hello"}]}`). Both ordinary and streaming requests are supported. With a configured downstream API key, send the same `X-Session-Id` and append the history on subsequent requests to allow thread continuation.

Use only one active refresh writer per account. The executor can rotate refresh tokens and saves refreshed credentials through the configured credential store. For an integration test alongside an existing deployment, use a separate account or coordinate a single writer instead of starting another instance on the same credentials.

Payload rules for protocol `amazonquick` apply to the final native `user_message` payload. For example, a rule path of `web_search_enabled` addresses that field in the native payload, not the OpenAI input body. Rules run on each new upstream attempt, including a retry on a fresh thread, before transport framing.

## Management page

Open `/management/amazonquick` on the same server, for example `http://127.0.0.1:8317/management/amazonquick`. This page is embedded in CLIProxyAPI and is independent of the external `/management.html` asset. It is available when the Management API is enabled, `management.disable-control-panel` is false, and Home mode is off. For remote access, use HTTPS and enable remote management.

Enter the server's **management key**, not an inference API key. The page keeps the key in memory only and uses it for same-origin v8 Management API calls. It does not receive AWS passwords or share the key with the general management page. Locking or reloading the page clears the key.

The page supports signing in or reauthorizing an account, batch JSON import, read-only quota, and the proxy pool. You can run proxy import, verification, and assignment together, or individually. Bulk assignment preserves existing proxy settings by default, and pool selection does not expose proxy passwords. The export includes proxy credentials; store it privately.

The [Management Center patch](management-center/README.md) adds the same read-only quota to Amazon Quick cards in the separate general management page.

## Read-only quota

Use the `auth_index` from `GET /v8/management/credentials` to read an account's quota:

```http
GET /v8/management/credentials/quota?auth_index=<index>
Authorization: Bearer <management-key>
```

The account must have its original Quick `tenant_url` (or `tenantUrl`) and a current access token. The tenant origin must use HTTPS on a Quick service domain: `quick.aws.com`, `quicksight.aws.amazon.com`, `quicksuite.aws.dev`, `quicksight.aws.dev`, `prod.plato.ai.aws.dev`, or a subdomain of one of those. The request uses the credential proxy if configured, then the global proxy. It never follows redirects.

The response uses `subscription` for a recognized plan, `summary` for available used and limit values, and `groups` for the monthly, session, and monthly overage windows. `remainingFraction` is omitted when it cannot be calculated; a reported zero is retained. Reset times, when available, are returned in UTC. An account with an expired token needs to be renewed separately: this endpoint does not refresh credentials, write auth files, reset quota, or alter routing state.

## Browser sign-in

Use the following v8 management operations with `Authorization: Bearer <management-key>`.
Amazon Quick collects sign-in and consent in the browser. CPA never receives the account password.

1. Start with `POST /v8/management/oauth/auth-url?provider=amazonquick` (empty body or `{}`). Keep the returned `state` and open `url` in the browser. `stage: discovery` means Quick will first discover the AWS IAM Identity Center tenant.
2. After Quick redirects to `http://127.0.0.1:18080/...`, copy the full address from the browser. A connection error is expected if nothing is listening on that port. Submit `POST /v8/management/oauth/amazonquick/discovery` with `{"state":"<state>","callback_url":"<full loopback address>"}`. Open the `url` in the `stage: authorize` response.
3. After authenticating and approving access, copy the new loopback address. Submit `POST /v8/management/oauth/amazonquick/complete` with `{"state":"<state>","redirect_url":"<full loopback address>"}`. Check `saved` and `adopted` in the result. Do not share either callback address or put it in a request query string.

For a known tenant, include `issuer_url`, `tenant_url`, and optionally `idc_region` in the start request body to go directly to `stage: authorize`. To reauthorize an existing social credential, include its `auth_index` in the start request; CPA uses that credential's known issuer and tenant when available, and updates only a matching account. To verify inference afterward, use the separate `/v8/management/credentials/verify` endpoint. For other account types, import an existing credential instead.

Sessions expire after 20 minutes and do not survive a restart. Inspect one with `GET /v8/management/oauth/status?state=<state>` or cancel it before saving with `DELETE /v8/management/oauth/session?state=<state>`. The public OAuth callback route does not accept Amazon Quick callbacks.

## Batch import

Send UTF-8 JSON to `POST /v8/management/oauth/import?provider=amazonquick` using the management key. The endpoint accepts one object, an array, or an `{"accounts":[...]}` wrapper. It maps legacy camelCase fields and CPA snake_case fields to CPA credentials. Each record needs an account identity, the trusted Quick tenant origin, and an access token, ID token, or usable refresh grant. Explicit WebSocket and refresh endpoints must also use supported AWS service hosts. The import operation itself does not call AWS.

The entire batch (up to 100 accounts and 4 MiB) is validated before any writes. Existing accounts and destination files are not overwritten. If some entries cannot be written or adopted, HTTP 207 reports `files` saved and `failed` entries by one-based account number. No tokens or proxy secrets are returned.

An account-specific proxy in an exported record is retained. For the legacy `{"text":"<account JSON>",...}` form, `proxy_mode: manual` applies the supplied `proxy_url` to each account, and `proxy_mode: none` removes the per-account proxy (the server's global proxy still applies). Use `proxy_mode: auto` to require assignment from the verified pool; if no proxy is ready, the request does not import any accounts.

## Proxy pool

Use the management key to access `/v8/management/routing/amazonquick/proxy-pool` and its subpaths:

| Method and subpath | Input and behavior |
| --- | --- |
| `GET` | List redacted proxies, verified connectivity status, and `auto_assign`. Verified entries include an opaque `id` scoped to the server process. |
| `POST /import` | `{"text":"<one proxy per line>"}` adds up to 256 proxies per pool. Accepts HTTP, HTTPS, SOCKS5, SOCKS5H, and legacy `host:port` or `host:port:user:pass` lines. Invalid batches are rejected before saving. |
| `POST /test` | Check the configured proxies with up to eight concurrent tunnels to `quick.aws.com:443`. A successful TLS handshake makes a proxy ready. The check sends no AWS token and does not call a third-party IP service. Cancel the request to stop; cancelled checks do not replace saved results. |
| `GET /accounts` | List Quick credentials with `auth_index`, filename, and redacted proxy URL. |
| `POST /apply` | `{"all":true}` assigns verified proxies round-robin to Quick credentials, skipping accounts with an explicit proxy. `{"all":true,"replace":true}` permits replacing those assignments. |
| `POST /apply` | `{"auth_index":"<index>","mode":"auto"}` assigns one verified proxy. Use `mode: manual` with `proxy_url` for a specific proxy, or `mode: none` to clear the account-level proxy and inherit the global setting. |
| `POST /apply` | `{"auth_index":"<index>","mode":"manual","proxy_id":"<id>"}` selects a specific verified pool entry without exposing its credentials. Pass either `proxy_id` or `proxy_url`, not both. Refresh the pool if the entry is no longer verified or the server restarted. |
| `PATCH /settings` | `{"auto_assign":true}` opts new browser sign-ins and imports without an explicit proxy into automatic assignment. If no proxy is ready, implicit assignment leaves the proxy unset. |
| `GET /export` | Explicitly download the full proxy list. **The export contains proxy secrets.** |

Assignment persists only the proxy setting through credential management. It does not refresh or replace tokens. It does not rotate proxies per request or change other providers. Credentials acquired through an explicitly configured proxy keep it unless an operator requests a replacement.

The server reads `proxies.json` and `proxy_settings.json` next to `auth-dir`, using the legacy file layout. Old egress-IP checks are not treated as proof of connectivity to Amazon Quick: run the Quick check before assigning legacy entries. The pool and exports can contain plaintext proxy passwords. Keep these files and exported lists private, and do not edit them concurrently with a running server.

### proxyctl

Build the client with `go build -o proxyctl ./cmd/proxyctl`. Set `CPA_MANAGEMENT_KEY` in the environment. The client defaults to `http://127.0.0.1:8317`; use `CPA_MANAGEMENT_URL` or `--url` for a different server (HTTPS is required for non-loopback addresses).

```sh
proxyctl import proxies.txt
proxyctl test
proxyctl list
proxyctl apply
proxyctl settings on
```

`proxyctl auto proxies.txt` runs import, test, and apply in order. Pass `--replace` to `apply` or `auto` to change existing assignments. `proxyctl accounts` shows account assignments; `proxyctl export --out backup.txt` writes a new private file without printing the URLs. This client uses the management API instead of writing credential files directly, and no longer accepts the old offline `--auth-dir`, `--file`, or timeout flags.
