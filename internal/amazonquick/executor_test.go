package amazonquick

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func mockQuick(t *testing.T, cfg *config.Config, reply func(*websocket.Conn, []byte)) (*Executor, *coreauth.Auth) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-id-token" {
			t.Error("missing upstream authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for _, wantType := range []string{"session_connect", "federate_status", "user_message"} {
			_, raw, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Error(errRead)
				return
			}
			body, errDecode := base64.StdEncoding.DecodeString(ojson.GetBytes(raw, "payload.payload").String())
			if errDecode != nil || ojson.GetBytes(body, "type").String() != wantType {
				t.Errorf("frame type %q not received: %v", wantType, errDecode)
				return
			}
			if wantType == "user_message" {
				reply(conn, body)
			}
		}
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	ex := NewExecutor(cfg)
	ex.dialer.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return ex, &coreauth.Auth{ID: "quick-test", Provider: ProviderKey, Metadata: map[string]any{"id_token": "test-id-token", "ws_host": srv.URL}}
}

func writeFrames(t *testing.T, conn *websocket.Conn, frames ...string) {
	t.Helper()
	for _, frame := range frames {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Errorf("write upstream frame: %v", err)
			return
		}
	}
}

func TestAmazonQuickNativePayloadFinalizedOnContinuationFallback(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "fast", Protocol: ProviderKey}}, Params: map[string]any{"agent_mode": "controlled"}}},
		Filter:   []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "fast", Protocol: ProviderKey}}, Params: []string{"incognito"}}},
	}}
	var attempts atomic.Int64
	var evaluations atomic.Int64
	turns := make(chan []byte, 3)
	ex, a := mockQuick(t, cfg, func(conn *websocket.Conn, body []byte) {
		turns <- body
		if attempts.Add(1) == 2 {
			writeFrames(t, conn, `{"type":"turn_failed","code":"ThreadNotFound"}`)
			return
		}
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"answer"}}`, `{"type":"turn_usage","payload":{"input_tokens":4,"output_tokens":2}}`, `{"type":"turn_completed"}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opts := clipexec.Options{Metadata: map[string]any{
		clipexec.CallerScopeMetadataKey: "caller", clipexec.CanonicalSessionIDMetadataKey: "conversation",
		clipexec.FinalizedResponseFormatCallbackMetadataKey: func(string) { evaluations.Add(1) },
	}}
	req := clipexec.Request{Model: "fast", Payload: []byte(`{"model":"alias","messages":[{"role":"user","content":"first"}]}`)}
	out, err := ex.Execute(ctx, a, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if ojson.GetBytes(out.Payload, "choices.0.message.content").String() != "answer" || ojson.GetBytes(out.Payload, "usage.total_tokens").Int() != 6 {
		t.Fatalf("unexpected completion: %s", out.Payload)
	}
	req.Payload = []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"second"}]}`)
	if _, errNext := ex.Execute(ctx, a, req, opts); errNext != nil {
		t.Fatal(errNext)
	}
	if attempts.Load() != 3 || evaluations.Load() != 3 {
		t.Fatalf("attempts = %d; finalizer evaluations = %d", attempts.Load(), evaluations.Load())
	}
	initial, resumed, fresh := <-turns, <-turns, <-turns
	for _, actual := range [][]byte{initial, resumed, fresh} {
		if ojson.GetBytes(actual, "payload.agent_mode").String() != "controlled" || ojson.GetBytes(actual, "payload.incognito").Exists() {
			t.Fatalf("payload override/filter not preserved: %s", actual)
		}
	}
	if ojson.GetBytes(initial, "payload.thread_id").String() != ojson.GetBytes(resumed, "payload.thread_id").String() || ojson.GetBytes(resumed, "payload.thread_id").String() == ojson.GetBytes(fresh, "payload.thread_id").String() {
		t.Fatal("continuation did not retry with a fresh thread")
	}
	if ojson.GetBytes(resumed, "payload.text").String() != "second" || !strings.Contains(ojson.GetBytes(fresh, "payload.text").String(), "first") {
		t.Fatal("continuation and fresh retry did not send the expected histories")
	}
}

func TestAmazonQuickThreadReuseWithoutConversationID(t *testing.T) {
	turns := make(chan []byte, 2)
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, body []byte) {
		turns <- body
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"answer"}}`, `{"type":"turn_usage","payload":{"input_tokens":4,"output_tokens":2}}`, `{"type":"turn_completed"}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// No conversation metadata and no conversation headers, as with an OpenAI
	// relay that resends the full history every turn.
	opts := clipexec.Options{}
	req := clipexec.Request{Model: "smart", Payload: []byte(`{"messages":[{"role":"user","content":"first"}]}`)}
	if _, err := ex.Execute(ctx, a, req, opts); err != nil {
		t.Fatal(err)
	}
	req.Payload = []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"second"}]}`)
	if _, err := ex.Execute(ctx, a, req, opts); err != nil {
		t.Fatal(err)
	}
	first, second := <-turns, <-turns
	if tid1, tid2 := ojson.GetBytes(first, "payload.thread_id").String(), ojson.GetBytes(second, "payload.thread_id").String(); tid1 == "" || tid1 != tid2 {
		t.Fatalf("history-based reuse should continue the same thread: %q vs %q", tid1, tid2)
	}
	if text := ojson.GetBytes(second, "payload.text").String(); text != "second" {
		t.Fatalf("continuation should send only the new message, got %q", text)
	}
}

func TestAmazonQuickStreamReturnsClientToolCall(t *testing.T) {
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, body []byte) {
		if !strings.Contains(ojson.GetBytes(body, "payload.custom_prompt").String(), "lookup") {
			t.Error("client tool was not added before WebSocket framing")
		}
		writeFrames(t, conn,
			`{"type":"text_delta","payload":{"text":"<client_tool_"}}`,
			`{"type":"text_delta","payload":{"text":"call>{\"name\":\"lookup\",\"arguments\":{\"city\":\"Paris\"}}</client_tool_call>"}}`,
			`{"type":"turn_usage","payload":{"output_tokens":10}}`,
			`{"type":"message_complete","payload":{"continuation_expected":false}}`,
		)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := clipexec.Request{Model: "smart", Payload: []byte(`{"messages":[{"role":"user","content":"Look up Paris"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)}
	stream, err := ex.ExecuteStream(ctx, a, req, clipexec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var name, args, finish string
	var tokens int64
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		if v := ojson.GetBytes(chunk.Payload, "choices.0.delta.tool_calls.0.function.name").String(); v != "" {
			name = v
			args = ojson.GetBytes(chunk.Payload, "choices.0.delta.tool_calls.0.function.arguments").String()
		}
		if v := ojson.GetBytes(chunk.Payload, "choices.0.finish_reason").String(); v != "" {
			finish = v
		}
		if v := ojson.GetBytes(chunk.Payload, "usage.completion_tokens"); v.Exists() {
			tokens = v.Int()
		}
		if strings.Contains(ojson.GetBytes(chunk.Payload, "choices.0.delta.content").String(), "client_tool") {
			t.Fatal("tool markup leaked into the content stream")
		}
	}
	if name != "lookup" || ojson.Get(args, "city").String() != "Paris" || finish != "tool_calls" || tokens != 10 {
		t.Fatalf("unexpected tool response: name=%q args=%q finish=%q completion tokens=%d", name, args, finish, tokens)
	}
}

func TestAmazonQuickStreamDropDoesNotSucceed(t *testing.T) {
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, _ []byte) {
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"partial"}}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := clipexec.Request{Model: "smart", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	stream, err := ex.ExecuteStream(ctx, a, req, clipexec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var gotError bool
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			truncation, ok := chunk.Err.(clipexec.StreamTruncatedError)
			gotError = ok && truncation.IsStreamTruncated()
			continue
		}
		if ojson.GetBytes(chunk.Payload, "choices.0.finish_reason").String() == "stop" {
			t.Fatal("truncated stream was marked as complete")
		}
	}
	if !gotError {
		t.Fatal("did not receive a stream error")
	}
}

func TestAmazonQuickRetriesRejectedTurnOnFreshThread(t *testing.T) {
	var attempts atomic.Int64
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, _ []byte) {
		if attempts.Add(1) == 1 {
			writeFrames(t, conn, `{"type":"turn_failed","code":"InternalServerException"}`)
			return
		}
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"recovered"}}`, `{"type":"turn_completed"}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := clipexec.Request{Model: "fast", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
	out, err := ex.Execute(ctx, a, req, clipexec.Options{})
	if err != nil {
		t.Fatalf("expected auto-retry to recover a rejected turn, got %v", err)
	}
	if ojson.GetBytes(out.Payload, "choices.0.message.content").String() != "recovered" {
		t.Fatalf("unexpected completion: %s", out.Payload)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (one rejection + one retry)", attempts.Load())
	}
}

func TestAmazonQuickCancelClosesWebSocket(t *testing.T) {
	connected := make(chan struct{})
	closed := make(chan struct{})
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, _ []byte) {
		close(connected)
		_, _, _ = conn.ReadMessage()
		close(closed)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := clipexec.Request{Model: "smart", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	stream, err := ex.ExecuteStream(ctx, a, req, clipexec.Options{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("upstream did not open")
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream remained open after cancellation")
	}
	for chunk := range stream.Chunks {
		if chunk.Err == nil {
			// The stream now opens with a content-free assistant role delta before
			// cancellation lands; only leaked content/reasoning/tool output is a failure.
			payload := string(chunk.Payload)
			if strings.Contains(payload, `"content"`) || strings.Contains(payload, `"reasoning_content"`) || strings.Contains(payload, `"tool_calls"`) {
				t.Fatalf("unexpected content chunk after cancellation: %s", payload)
			}
		}
	}
}

func TestAmazonQuickConversationScopesByCaller(t *testing.T) {
	x := clipexec.Options{Headers: http.Header{"X-Session-Id": {"shared"}}}
	if got := conversationFrom(x); got != "" {
		t.Fatal("an unscoped client session was reused")
	}
	x.Metadata = map[string]any{clipexec.CallerScopeMetadataKey: "caller-a"}
	first := conversationFrom(x)
	x.Metadata[clipexec.CallerScopeMetadataKey] = "caller-b"
	second := conversationFrom(x)
	if first == "" || second == "" || first == second {
		t.Fatal("identical session IDs were not isolated by caller")
	}
}

func TestAmazonQuickTranslatesClaudeMessages(t *testing.T) {
	ex, a := mockQuick(t, nil, func(conn *websocket.Conn, body []byte) {
		if ojson.GetBytes(body, "payload.text").String() != "Hello from Messages" {
			t.Error("Messages input was not translated to native input")
		}
		writeFrames(t, conn, `{"type":"text_delta","payload":{"text":"answer"}}`, `{"type":"turn_completed"}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := clipexec.Request{Model: "smart", Payload: []byte(`{"model":"smart","max_tokens":20,"messages":[{"role":"user","content":"Hello from Messages"}]}`)}
	opts := clipexec.Options{SourceFormat: sdktranslator.FormatClaude}
	out, err := ex.Execute(ctx, a, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if ojson.GetBytes(out.Payload, "type").String() != "message" || ojson.GetBytes(out.Payload, "content.0.text").String() != "answer" {
		t.Fatalf("unexpected Messages response: %s", out.Payload)
	}
	stream, errStream := ex.ExecuteStream(ctx, a, req, opts)
	if errStream != nil {
		t.Fatal(errStream)
	}
	var output strings.Builder
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		output.Write(chunk.Payload)
	}
	if !strings.Contains(output.String(), "message_stop") || !strings.Contains(output.String(), "answer") {
		t.Fatalf("unexpected Messages stream: %s", output.String())
	}
}
