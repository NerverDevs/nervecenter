package amazonquick

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const quickUserTurn = `{"messages":[{"role":"user","content":"hello"}]}`

func TestAmazonQuickToolReplyConstraints(t *testing.T) {
	const (
		lookup = `<client_tool_call>{"name":"lookup","arguments":{"query":"ok"}}</client_tool_call>`
		other  = `<client_tool_call>{"name":"other","arguments":{}}</client_tool_call>`
	)
	for _, tc := range []struct {
		name, reply, options string
		wantCalls            int
		wantErr              bool
	}{
		{name: "plain-json", reply: `{"name":"lookup","arguments":{}}`},
		{name: "fenced-json", reply: "```json\n" + `{"name":"lookup"}` + "\n```"},
		{name: "quoted-marker", reply: "Example: " + lookup},
		{name: "explicit-call", reply: lookup, wantCalls: 1},
		{name: "parallel", reply: lookup + other, wantCalls: 2},
		{name: "wrong-function", reply: other, options: `,"tool_choice":{"type":"function","function":{"name":"lookup"}}`, wantErr: true},
		{name: "extra-call", reply: lookup + other, options: `,"parallel_tool_calls":false`, wantErr: true},
		{name: "required-missing", reply: "plain text", options: `,"tool_choice":"required"`, wantErr: true},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				quotedReply, errMarshal := json.Marshal(tc.reply)
				if errMarshal != nil {
					t.Fatal(errMarshal)
				}
				ex, auth := mockQuick(t, nil, func(conn *websocket.Conn, _ []byte) {
					writeFrames(t, conn, `{"type":"text_delta","payload":{"text":`+string(quotedReply)+`}}`, `{"type":"turn_completed"}`)
				})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req := clipexec.Request{Model: "smart", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup"}},{"type":"function","function":{"name":"other"}}]` + tc.options + `}`)}
				var callCount int
				var text string
				var err error
				if stream {
					out, errStream := ex.ExecuteStream(ctx, auth, req, clipexec.Options{})
					if errStream != nil {
						t.Fatal(errStream)
					}
					for chunk := range out.Chunks {
						if chunk.Err != nil {
							err = chunk.Err
							continue
						}
						callCount += len(ojson.GetBytes(chunk.Payload, "choices.0.delta.tool_calls").Array())
						text += ojson.GetBytes(chunk.Payload, "choices.0.delta.content").String()
					}
				} else {
					out, errExecute := ex.Execute(ctx, auth, req, clipexec.Options{})
					err = errExecute
					callCount = len(ojson.GetBytes(out.Payload, "choices.0.message.tool_calls").Array())
					text = ojson.GetBytes(out.Payload, "choices.0.message.content").String()
				}
				if (err != nil) != tc.wantErr || callCount != tc.wantCalls {
					t.Fatalf("calls=%d (want %d), error=%v (want error=%t)", callCount, tc.wantCalls, err, tc.wantErr)
				}
				if tc.wantErr && text != "" {
					t.Fatal("invalid tool response was streamed as text")
				}
				if !tc.wantErr && tc.wantCalls == 0 && text != tc.reply {
					t.Fatalf("response text = %q, want %q", text, tc.reply)
				}
			})
		}
	}
}

func TestAmazonQuickRejectsUnsupportedRequestsBeforeDialing(t *testing.T) {
	ex := NewExecutor(nil)
	auth := &coreauth.Auth{Provider: ProviderKey, Metadata: map[string]any{"id_token": "not-used"}}
	for _, tc := range []struct {
		name, payload, alt string
		wantStatus         int
	}{
		{name: "compact", payload: quickUserTurn, alt: "responses/compact", wantStatus: http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := clipexec.Request{Model: "smart", Payload: []byte(tc.payload)}
			opts := clipexec.Options{Alt: tc.alt}
			_, err := ex.Execute(t.Context(), auth, req, opts)
			_, errStream := ex.ExecuteStream(t.Context(), auth, req, opts)
			for _, got := range []error{err, errStream} {
				var status interface{ StatusCode() int }
				if !errors.As(got, &status) || status.StatusCode() != tc.wantStatus {
					t.Fatalf("expected request-scoped HTTP %d, got %v", tc.wantStatus, got)
				}
			}
		})
	}
}

func TestAmazonQuickCollectsInlineImagesAsAttachments(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	payload := `{"messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + png + `"}}]}]}`
	var req openaiChatRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		t.Fatal(err)
	}
	ci, err := buildComposeInput(req, "")
	if err != nil {
		t.Fatalf("buildComposeInput error: %v", err)
	}
	if len(ci.images) != 1 {
		t.Fatalf("images = %d, want 1", len(ci.images))
	}
	if ci.images[0].name != "image_1.png" || ci.images[0].mimeType != "image/png" || len(ci.images[0].data) != 8 {
		t.Fatalf("unexpected image ref %+v", ci.images[0])
	}
	if len(ci.items) != 1 || !strings.Contains(ci.items[0].block, "[image: attached file image_1.png]") {
		t.Fatalf("message block missing image marker: %q", ci.items[0].block)
	}
}

func TestAmazonQuickRemoteImageBecomesMarkerNotError(t *testing.T) {
	payload := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/x.png"}}]}]}`
	var req openaiChatRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		t.Fatal(err)
	}
	ci, err := buildComposeInput(req, "")
	if err != nil {
		t.Fatalf("remote image should not error, got %v", err)
	}
	if len(ci.images) != 0 {
		t.Fatalf("remote image must not be collected, images = %d", len(ci.images))
	}
	if len(ci.items) != 1 || !strings.Contains(ci.items[0].block, "[image: https://example.test/x.png]") {
		block := ""
		if len(ci.items) > 0 {
			block = ci.items[0].block
		}
		t.Fatalf("message block = %q, want remote image marker", block)
	}
}

func TestAmazonQuickAutoModelAndThinkingSuffixBeforePayloadRules(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "smart", Protocol: ProviderKey}}, Params: map[string]any{"thinking_effort": "medium"}}},
	}}
	frames := make(chan []byte, 2)
	ex, auth := mockQuick(t, cfg, func(conn *websocket.Conn, body []byte) {
		frames <- body
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"answer"}}`, `{"type":"turn_completed"}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		model, effort string
		auto          bool
	}{
		{autoModelID + "(low)", "low", true},
		{"smart(low)", "medium", false},
	} {
		req := clipexec.Request{Model: tc.model, Payload: []byte(`{"reasoning_effort":"high","messages":[{"role":"user","content":"hello"}]}`)}
		if _, err := ex.Execute(ctx, auth, req, clipexec.Options{}); err != nil {
			t.Fatal(err)
		}
		body := <-frames
		if got := ojson.GetBytes(body, "payload.thinking_effort").String(); got != tc.effort {
			t.Errorf("%s: thinking effort = %q, want %q", tc.model, got, tc.effort)
		}
		if ojson.GetBytes(body, "payload.auto_routing").Bool() != tc.auto || ojson.GetBytes(body, "payload.agent_mode").String() != "smart" {
			t.Errorf("%s: unexpected routing fields", tc.model)
		}
	}
}

func TestAmazonQuickCancelInterruptsHTTPUpgrade(t *testing.T) {
	upgrading := make(chan struct{})
	stopHandler := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(upgrading)
		select {
		case <-stopHandler:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stopHandler) })
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	dialer := websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runChat(ctx, dialer, session{jwt: "test", wsHost: srv.URL}, defaultConfig(), nil, nil)
		done <- err
	}()
	select {
	case <-upgrading:
	case err := <-done:
		t.Fatalf("upgrade did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not receive the upgrade request")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("upgrade returned %v instead of cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downstream cancellation did not interrupt the upgrade")
	}
}

func TestAmazonQuickCompletesWithoutUsageOrSocketClose(t *testing.T) {
	const answer = `{"type":"text_delta","payload":{"text":"answer"}}`
	const complete = `{"type":"message_complete","payload":{"continuation_expected":false}}`
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{"explicit", []string{answer, complete}},
		{"implicit", []string{answer, `{"type":"message_complete","payload":{}}`}},
		{"continuation", []string{`{"type":"message_complete","payload":{"continuation_expected":true}}`, answer, complete}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ex, auth := mockQuick(t, nil, func(conn *websocket.Conn, _ []byte) {
					writeFrames(t, conn, tc.frames...)
					_, _, _ = conn.ReadMessage()
				})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req := clipexec.Request{Model: "smart", Payload: []byte(quickUserTurn)}
				if !stream {
					out, err := ex.Execute(ctx, auth, req, clipexec.Options{})
					if err != nil || ojson.GetBytes(out.Payload, "choices.0.message.content").String() != "answer" {
						t.Fatalf("did not complete without usage: %v", err)
					}
					return
				}
				out, err := ex.ExecuteStream(ctx, auth, req, clipexec.Options{})
				if err != nil {
					t.Fatal(err)
				}
				finished := false
				var text strings.Builder
				for chunk := range out.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					text.WriteString(ojson.GetBytes(chunk.Payload, "choices.0.delta.content").String())
					finished = finished || ojson.GetBytes(chunk.Payload, "choices.0.finish_reason").String() == "stop"
				}
				if !finished || text.String() != "answer" {
					t.Fatalf("stream did not emit the complete answer: finished=%t, text=%q", finished, text.String())
				}
			})
		}
	}
}

func TestAmazonQuickThreadReuseChecksHistoryAndToolSettings(t *testing.T) {
	const schema = `{"type":"object","required":["old"]}`
	const input = `{"messages":[{"role":"user","content":"first"}],"tools":[{"type":"function","function":{"name":"lookup","description":"before","parameters":` + schema + `}}]}`
	composeRequest := func(payload string) composeInput {
		t.Helper()
		req, err := parseRequest([]byte(payload), "smart")
		if err != nil {
			t.Fatal(err)
		}
		ci, err := buildComposeInput(req, "")
		if err != nil {
			t.Fatal(err)
		}
		return ci
	}
	initial := composeRequest(input)
	turns := `[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]`
	continued := strings.Replace(input, `[{"role":"user","content":"first"}]`, turns, 1)
	for _, tc := range []struct {
		name, payload string
		wantMatch     bool
	}{
		{"same", continued, true},
		{"edited-response", strings.Replace(continued, `"answer"`, `"edited"`, 1), false},
		{"changed-description", strings.Replace(continued, `"before"`, `"after"`, 1), false},
		{"changed-schema", strings.Replace(continued, `"old"`, `"new"`, 1), false},
		{"changed-parallel", strings.TrimSuffix(continued, "}") + `,"parallel_tool_calls":false}`, false},
		{"removed-tools", `{"messages":` + turns + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newThreadStore()
			s.commit("thread", "account", "session", initial.systemDigest, initial.keys(), assistantMessageKey("answer", nil))
			followup := composeRequest(tc.payload)
			if matched := s.match("account", "session", followup.systemDigest, followup.keys()); (matched != nil) != tc.wantMatch {
				t.Fatalf("thread match = %t, want %t", matched != nil, tc.wantMatch)
			}
		})
	}
	const toolHistory = `{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"lookup","arguments":"{\"a\": 1}"}}]}]}`
	key := assistantMessageKey("", []parsedReply{{id: "call_1", name: "lookup", arguments: `{"a":1}`}})
	if actual := composeRequest(toolHistory).keys()[0]; actual != key {
		t.Fatal("unchanged tool call history did not match fingerprint")
	}
	if edited := composeRequest(strings.Replace(toolHistory, `: 1`, `: 2`, 1)).keys()[0]; edited == key {
		t.Fatal("edited tool call arguments still matched")
	}
}
