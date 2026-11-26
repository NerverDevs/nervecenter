package amazonquick

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// upstreamError describes a turn that failed at the Amazon Quick transport.
// kind is one of: handshake, upstream, too_large, blocked, timeout, transport.
type upstreamError struct {
	kind   string
	msg    string
	status int
}

func (e *upstreamError) Error() string { return e.msg }

var terminalTypes = map[string]bool{"turn_completed": true, "turn_ended": true, "stream_ended": true, "chat_complete": true}
var failureTypes = map[string]bool{"error": true, "session_error": true, "stream_error": true, "turn_failed": true, "turn_aborted": true}

// turnInput is one prompt to send over the WebSocket.
type turnInput struct {
	prompt         string
	systemPrompt   string
	model          string // quick mode: smart/fast/balanced/auto
	threadID       string
	thinkingEffort string
	webSearch      bool
	attachments    []any
}

type usageInfo struct {
	prompt, completion, total, cacheRead, cacheWrite int
	model                                            string
}

type chatResult struct {
	text      string
	reasoning string
	usage     usageInfo
	replies   []parsedReply
}

// streamEvent is reported to the caller as deltas arrive.
type streamEvent struct {
	kind string // "text" or "reasoning"
	text string
}

// userMessageFrame builds the user_message turn payload (plugin/upstream.mjs).
func userMessageFrame(sess session, cfg quickConfig, in turnInput) map[string]any {
	mode := in.model
	if mode == "auto" {
		mode = "smart"
	}
	payload := map[string]any{
		"text":               in.prompt,
		"send_origin":        "programmatic",
		"had_physical_input": false,
		"surfaceType":        sess.surface,
		"outpostId":          sess.outpostID,
		"appVersion":         cfg.appVersion,
		"traceId":            uuid.NewString(),
		"message_id":         uuid.NewString(),
		"thread_id":          in.threadID,
		"agent_mode":         mode,
		"user_timezone":      cfg.timezone,
		"user_locale":        cfg.locale,
		"chat_agent_id":      nil,
		"auto_routing":       in.model == "auto",
		"web_search_enabled": in.webSearch,
		"pre_approved_tools": []any{},
		"preload_skills":     []any{},
		"panel_edits":        []any{},
		"incognito":          true,
	}
	if strings.TrimSpace(in.systemPrompt) != "" {
		payload["custom_prompt"] = in.systemPrompt
	} else {
		payload["custom_prompt"] = nil
	}
	if in.thinkingEffort != "" && in.thinkingEffort != "off" {
		payload["thinking_effort"] = in.thinkingEffort
	}
	if len(in.attachments) > 0 {
		payload["attachments"] = in.attachments
	}
	return map[string]any{"type": "user_message", "payload": payload}
}

// runChat runs one turn over the Amazon Quick WebSocket and returns the reply.
// onEvent, when non-nil, receives text and reasoning deltas as they arrive.
func runChat(ctx context.Context, dialer websocket.Dialer, sess session, cfg quickConfig, body []byte, onEvent func(streamEvent)) (chatResult, error) {
	d, err := dialInfo(sess)
	if err != nil {
		return chatResult{}, err
	}
	if errProxy := applyWebsocketProxy(&dialer, sess.proxyURL); errProxy != nil {
		return chatResult{}, errProxy
	}
	// Closing the raw connection also interrupts Gorilla's HTTP upgrade read.
	// A context cancellation alone does not interrupt that read after dialing.
	var stop func() bool
	closeOnCancel := func(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
		return func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := dial(dialCtx, network, addr)
			if errDial == nil {
				stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
			}
			return conn, errDial
		}
	}
	if dialer.NetDialTLSContext != nil {
		dialer.NetDialTLSContext = closeOnCancel(dialer.NetDialTLSContext)
	} else {
		dial := dialer.NetDialContext
		if dial == nil && dialer.NetDial != nil {
			netDial := dialer.NetDial
			dial = func(_ context.Context, network, addr string) (net.Conn, error) { return netDial(network, addr) }
		}
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		dialer.NetDialContext = closeOnCancel(dial)
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	conn, resp, errDial := dialer.DialContext(ctx, d.url, d.headers)
	if errDial != nil {
		status := http.StatusBadGateway
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		if ctx.Err() != nil {
			return chatResult{}, ctx.Err()
		}
		// Dial errors may embed a URL with a bearer token.
		return chatResult{}, &upstreamError{kind: "handshake", status: status, msg: "Amazon Quick WebSocket handshake failed"}
	}
	closeConn := func() { _ = conn.Close() }
	defer closeConn()
	conn.SetReadLimit(32 << 20)
	send := func(kind string, payload map[string]any) error {
		raw, errMarshal := json.Marshal(map[string]any{"type": kind, "payload": payload})
		if errMarshal != nil {
			return errMarshal
		}
		return conn.WriteMessage(websocket.BinaryMessage, aidpEncode(raw))
	}
	if errSend := send("session_connect", map[string]any{
		"actor_id": sess.actorArn, "surfaceType": sess.surface, "outpostId": sess.outpostID,
		"appVersion": cfg.appVersion, "external_agent_sign_in": 1, "recents_promotion": 1,
	}); errSend != nil {
		return chatResult{}, turnTransportError(ctx, "send WebSocket setup")
	}
	if errSend := send("federate_status", map[string]any{}); errSend != nil {
		return chatResult{}, turnTransportError(ctx, "send federation status")
	}
	if errSend := conn.WriteMessage(websocket.BinaryMessage, aidpEncode(body)); errSend != nil {
		return chatResult{}, turnTransportError(ctx, "send user message")
	}
	keepaliveCtx, cancelKeepalive := context.WithCancel(ctx)
	defer cancelKeepalive()
	go func() {
		ping := time.NewTicker(keepaliveInterval * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-keepaliveCtx.Done():
				return
			case now := <-ping.C:
				if errPing := send("ping", map[string]any{"timestamp": now.UnixMilli()}); errPing != nil {
					closeConn()
					return
				}
			}
		}
	}()
	st := &turnState{chunks: map[string]*chunkBuf{}}
	for {
		_, data, errRead := conn.ReadMessage()
		if errRead != nil {
			if ctx.Err() == nil && onEvent != nil && (st.text != "" || st.reasoning != "") {
				return chatResult{}, &upstreamError{kind: "truncated", msg: "Amazon Quick stream ended before turn completion"}
			}
			return chatResult{}, turnTransportError(ctx, "read WebSocket reply before turn completion")
		}
		frames, errDecode := aidpDecode(data)
		if errDecode != nil {
			var upstream *upstreamError
			if errors.As(errDecode, &upstream) {
				return chatResult{}, upstream
			}
			return chatResult{}, turnTransportError(ctx, "decode WebSocket reply")
		}
		finished := false
		for _, frame := range frames {
			done, errFrame := st.handleFrame(frame, onEvent)
			if errFrame != nil {
				return chatResult{}, errFrame
			}
			finished = finished || done
		}
		// Process usage in the same frame bundle, but do not wait for a
		// separate usage event once the upstream has completed the turn.
		if finished {
			return st.result(), nil
		}
	}
}

func turnTransportError(ctx context.Context, operation string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &upstreamError{kind: "transport", msg: "Amazon Quick: " + operation}
}

// finalizeTurn applies payload rules before AIDP or WebSocket framing.
func finalizeTurn(ctx context.Context, sess session, cfg quickConfig, in turnInput) ([]byte, string, error) {
	raw, errMarshal := json.Marshal(userMessageFrame(sess, cfg, in))
	if errMarshal != nil {
		return nil, "", errMarshal
	}
	doc := ojson.NewDoc(raw)
	helps.FinalizePayloadDoc(ctx, doc)
	body := doc.Bytes()
	if cfg.maxFrameBytes > 0 && len(body) > cfg.maxFrameBytes {
		return nil, "", &upstreamError{kind: "too_large", msg: "the configured request exceeds the Amazon Quick message limit"}
	}
	return body, doc.Get("payload.thread_id").String(), nil
}

type chunkBuf struct {
	parts []string
	have  int
}

type turnState struct {
	text      string
	reasoning string
	usage     usageInfo
	chunks    map[string]*chunkBuf
}

func (s *turnState) result() chatResult {
	return chatResult{text: s.text, reasoning: s.reasoning, usage: s.usage}
}

// handleFrame decodes one inner JSON event and updates state. It returns done
// when the turn is complete, or an error for a refused turn.
func (s *turnState) handleFrame(frame string, onEvent func(streamEvent)) (bool, error) {
	var env struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
		Code    string          `json:"code"`
	}
	if json.Unmarshal([]byte(frame), &env) != nil || env.Type == "" {
		return false, nil
	}
	p := decodeMap(env.Payload)

	switch env.Type {
	case "_chunked_frame":
		if inner := s.chunked(p); inner != "" {
			return s.handleFrame(inner, onEvent)
		}
		return false, nil
	case "thinking_delta":
		if delta := deltaText(env.Payload); delta != "" {
			s.reasoning += delta
			if onEvent != nil {
				onEvent(streamEvent{kind: "reasoning", text: delta})
			}
		}
	case "text_delta":
		if delta := deltaText(env.Payload); delta != "" {
			s.text += delta
			if onEvent != nil {
				onEvent(streamEvent{kind: "text", text: delta})
			}
		}
	case "text_complete":
		if s.text == "" {
			if t, _ := p["text"].(string); t != "" {
				s.text = t
				if onEvent != nil {
					onEvent(streamEvent{kind: "text", text: t})
				}
			}
		}
	case "guardrail_blocked":
		return false, &upstreamError{kind: "blocked", msg: "Amazon Quick blocked the reply"}
	case "turn_usage":
		s.applyUsage(p)
	case "message_complete":
		// Quick can omit the flag on the last message. Only an explicit
		// continuation keeps the turn open.
		if cont, _ := p["continuation_expected"].(bool); !cont {
			return true, nil
		}
	default:
		if failureTypes[env.Type] {
			code := env.Code
			if code == "" {
				code, _ = p["code"].(string)
			}
			ue := upstreamTurnError(code)
			if ue.msg == "Amazon Quick rejected the turn" {
				ue.msg += " [" + failureDetail(env.Type, code, p) + "]"
			}
			return false, ue
		}
		if terminalTypes[env.Type] {
			return true, nil
		}
	}
	return false, nil
}

// failureDetail renders the real upstream failure (frame type, error code and
// any reason text or raw payload) so a generic "rejected the turn" can be
// diagnosed from the logs instead of hiding why Amazon Quick refused.
func failureDetail(failType, code string, p map[string]any) string {
	parts := []string{"type=" + failType}
	if code != "" {
		parts = append(parts, "code="+code)
	}
	if reason := strings.TrimSpace(firstString(p, "message", "errorMessage", "reason", "error", "detail", "errorType", "status")); reason != "" {
		parts = append(parts, "reason="+clampStr(reason, 300))
	} else if nested, ok := p["error"].(map[string]any); ok {
		if reason := strings.TrimSpace(firstString(nested, "message", "reason", "code", "type")); reason != "" {
			parts = append(parts, "reason="+clampStr(reason, 300))
		}
	}
	if len(parts) == 1 && len(p) > 0 {
		if raw, err := json.Marshal(p); err == nil && len(raw) > 2 {
			parts = append(parts, "payload="+clampStr(string(raw), 300))
		}
	}
	return strings.Join(parts, " ")
}

func clampStr(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func upstreamTurnError(code string) *upstreamError {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "frametoolarge":
		return &upstreamError{kind: "too_large", msg: "the request exceeds the Amazon Quick message limit"}
	case "threadnotfound", "thread_not_found", "sessionnotfound", "session_not_found", "threadnotfoundexception", "sessionnotfoundexception":
		return &upstreamError{kind: "continuation", msg: "Amazon Quick no longer has this thread"}
	case "unauthorized", "unauthorizedexception", "expiredtoken", "expiredtokenexception":
		return &upstreamError{kind: "upstream", status: http.StatusUnauthorized, msg: "Amazon Quick rejected the account token"}
	case "throttlingexception", "throttled", "toomanyrequests", "toomanyrequestsexception":
		return &upstreamError{kind: "upstream", status: http.StatusTooManyRequests, msg: "Amazon Quick throttled the request"}
	default:
		return &upstreamError{kind: "upstream", msg: "Amazon Quick rejected the turn"}
	}

}

func (s *turnState) applyUsage(p map[string]any) {
	inTok := intAny(p["input_tokens"])
	cr := intAny(p["cache_read_tokens"])
	cw := intAny(p["cache_write_tokens"])
	if inTok > 0 || cr > 0 || cw > 0 {
		s.usage.prompt, s.usage.cacheRead, s.usage.cacheWrite = inTok, cr, cw
	}
	s.usage.completion += intAny(p["output_tokens"])
	s.usage.total = s.usage.prompt + s.usage.cacheRead + s.usage.cacheWrite + s.usage.completion
	if m, _ := p["resolved_model_id"].(string); m != "" {
		s.usage.model = m
	}
}

func (s *turnState) chunked(p map[string]any) string {
	id, _ := p["chunk_id"].(string)
	data, _ := p["data"].(string)
	index := intAny(p["chunk_index"])
	total := intAny(p["total_chunks"])
	if id == "" || data == "" || total < 1 || total > 4096 || index < 0 || index >= total {
		return ""
	}
	entry := s.chunks[id]
	if entry == nil || len(entry.parts) != total {
		entry = &chunkBuf{parts: make([]string, total)}
		s.chunks[id] = entry
	}
	if entry.parts[index] == "" {
		entry.have++
	}
	entry.parts[index] = data
	if entry.have < total {
		return ""
	}
	delete(s.chunks, id)
	return strings.Join(entry.parts, "")
}
