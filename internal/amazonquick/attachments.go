package amazonquick

// Oversized-message handling via attachments, ported from plugin/qbs.mjs upload
// and plugin/chat.mjs compose. Amazon Quick hard-caps a single user_message
// frame near 64 KB (server-side FrameTooLarge). When a turn does not fit, the
// long content is uploaded as a text attachment — only a small descriptor rides
// in the frame — and the model is told to read the file silently and continue
// as if its text had been sent inline. This makes the limit invisible to the
// client (no truncation, no error) for non-Gateway accounts.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

var dlpDone = map[string]bool{"COMPLETED": true, "SKIPPED": true, "NOT_APPLICABLE": true}

// attachmentUploader uploads one attachment and returns its frame descriptor.
type attachmentUploader func(name, mimeType string, data []byte) (map[string]any, error)

// newAttachmentUploader returns an uploader bound to an account + thread, or nil
// when the account is a Gateway account (attachments unsupported) or lacks the
// tenant/access needed to upload.
func newAttachmentUploader(ctx context.Context, meta map[string]any, sess session, proxyURL, threadID string) attachmentUploader {
	if isGatewayProvider(sess.provider) {
		return nil
	}
	tenant := strings.TrimRight(metaString(meta, "tenant_url", "tenantUrl"), "/")
	access := metaString(meta, "access_token", "accessToken", "access")
	if tenant == "" || access == "" || strings.TrimSpace(threadID) == "" {
		return nil
	}
	return func(name, mimeType string, data []byte) (map[string]any, error) {
		return uploadAttachment(ctx, proxyURL, tenant, access, threadID, name, mimeType, data)
	}
}

// attachmentHTTPClient builds an HTTP client honoring the account proxy.
func attachmentHTTPClient(proxyURL string) *http.Client {
	transport, _, err := proxyutil.BuildHTTPTransport(proxyURL)
	if err != nil {
		return &http.Client{Timeout: 90 * time.Second}
	}
	return &http.Client{Transport: transport, Timeout: 90 * time.Second}
}

// uploadAttachment runs the three-step Amazon Quick upload: upload-attachment →
// attachment-dlp-status poll → files/upload, returning the frame descriptor.
func uploadAttachment(ctx context.Context, proxyURL, tenant, access, threadID, name, mimeType string, data []byte) (map[string]any, error) {
	if len(data) == 0 {
		return nil, &upstreamError{kind: "upstream", msg: "the attachment is empty"}
	}
	mimeType = strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	client := attachmentHTTPClient(proxyURL)

	// 1. upload the bytes
	q := url.Values{"name": {name}, "contentType": {mimeType}, "contentLength": {itoa(len(data))}}
	up, err := attachBytesPost(ctx, client, tenant+"/integration/quick-work/upload-attachment?"+q.Encode(), access, "application/octet-stream", data)
	if err != nil {
		return nil, err
	}
	attachmentID := firstString(up, "attachmentId", "attachment_id")
	if attachmentID == "" {
		return nil, &upstreamError{kind: "upstream", msg: "Amazon Quick returned no attachment id"}
	}

	// 2. wait for the data-protection scan
	for i := 0; i < 20; i++ {
		dlp, errDLP := attachGet(ctx, client, tenant+"/integration/quick-work/attachment-dlp-status?"+url.Values{"attachmentId": {attachmentID}}.Encode(), access)
		if errDLP == nil {
			status := strings.ToUpper(firstString(dlp, "dlpJobStatus", "DlpJobStatus"))
			action := strings.ToUpper(firstString(dlp, "policyAction", "PolicyAction"))
			if dlpDone[status] {
				if action != "" && action != "ALLOW" && action != "WARN" {
					return nil, &upstreamError{kind: "blocked", msg: "Amazon Quick's data protection policy blocked the attachment (" + action + ")"}
				}
				break
			}
			if status == "FAILED" || status == "ERROR" {
				return nil, &upstreamError{kind: "upstream", msg: "Amazon Quick could not scan the attachment (" + status + ")"}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(600 * time.Millisecond):
		}
	}

	// 3. deliver into the thread (best-effort path extraction)
	event := map[string]any{
		"eventType": "invokeAgent",
		"eventBody": map[string]any{
			"invokeAgent": map[string]any{
				"path":        "files/upload/" + url.PathEscape(threadID),
				"queryParams": map[string]any{"_method": "POST"},
				"body":        map[string]any{"attachmentId": attachmentID},
			},
		},
	}
	raw, _ := json.Marshal(event)
	delivered, _ := attachBytesPost(ctx, client, tenant+"/integration/quick-work/qbs-event", access, "application/json", raw)

	sum := sha256.Sum256(data)
	kind := "file"
	if strings.HasPrefix(mimeType, "image/") {
		kind = "image"
	}
	return map[string]any{
		"type":          kind,
		"name":          name,
		"size":          len(data),
		"mimeType":      mimeType,
		"path":          firstNonEmpty(extractDeliveredPath(delivered), name),
		"attachmentId":  attachmentID,
		"contentSha256": hex.EncodeToString(sum[:]),
	}, nil
}

// extractDeliveredPath pulls the delivered workspace path out of the qbs-event
// files/upload response. The useful fields are nested and JSON-encoded as
// strings (eventResponse.invokeAgentResponse is a JSON string whose body is in
// turn a JSON string), so plain map walking misses them.
func extractDeliveredPath(m map[string]any) string {
	if m == nil {
		return ""
	}
	er := asMapAny(m["eventResponse"])
	if er == nil {
		return ""
	}
	iar := asMapAny(er["invokeAgentResponse"])
	if iar == nil {
		return ""
	}
	body := asMapAny(iar["body"])
	if body == nil {
		return ""
	}
	if p := firstString(body, "path", "workspace_path"); p != "" {
		return p
	}
	return ""
}

// asMapAny returns v as a map, decoding it first when it is a JSON string.
func asMapAny(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		var mm map[string]any
		if json.Unmarshal([]byte(t), &mm) == nil {
			return mm
		}
	}
	return nil
}

func attachGet(ctx context.Context, client *http.Client, endpoint, access string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("X-Amzn-Qs-Internal-Trace-Id", uuid.NewString())
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return nil, &upstreamError{kind: "upstream", msg: "attachment status " + itoa(resp.StatusCode)}
	}
	var mm map[string]any
	if json.Unmarshal(raw, &mm) != nil {
		return nil, &upstreamError{kind: "upstream", msg: "invalid attachment JSON"}
	}
	return mm, nil
}

func attachBytesPost(ctx context.Context, client *http.Client, endpoint, access, contentType string, body []byte) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("X-Amzn-Qs-Internal-Trace-Id", uuid.NewString())
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, &upstreamError{kind: "upstream", msg: "Amazon Quick attachment upload " + itoa(resp.StatusCode) + ": " + snippet}
	}
	var mm map[string]any
	if json.Unmarshal(raw, &mm) != nil {
		return map[string]any{}, nil
	}
	return mm, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
