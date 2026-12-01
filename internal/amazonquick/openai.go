package amazonquick

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var quickModes = map[string]bool{"smart": true, "fast": true, "balanced": true, "auto": true, "advanced": true}

// one-line tool listing with up to this many description characters
const toolDetail = 160

type openaiMessage struct {
	Role       string           `json:"role"`
	Content    json.RawMessage  `json:"content"`
	Name       string           `json:"name"`
	ToolCallID string           `json:"tool_call_id"`
	ToolCalls  []openaiToolCall `json:"tool_calls"`
}

type openaiChatRequest struct {
	Model             string          `json:"model"`
	Messages          []openaiMessage `json:"messages"`
	Stream            bool            `json:"stream"`
	Tools             []openaiTool    `json:"tools"`
	Functions         []toolDef       `json:"functions"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls"`
	ReasoningEffort   string          `json:"reasoning_effort"`
	Reasoning         *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	WebSearchEnabled *bool `json:"web_search_enabled"`
}

// resolveThinkingEffort maps a request's requested reasoning effort to Amazon
// Quick's thinking_effort (off/low/medium/high). When a request does not ask
// for one, a sensible default is chosen from the Quick mode so "smart" actually
// reasons by default; fast stays off to keep it fast.
func resolveThinkingEffort(requested, mode string) string {
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "none", "off":
		return "off"
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high", "xhigh", "max":
		return "high"
	}
	switch mode {
	case "fast":
		return "off"
	case "balanced":
		return "medium"
	case "smart", "auto":
		return "high"
	default:
		return ""
	}
}

// bridgeInfo describes the client-tool bridge for one request.
type bridgeInfo struct {
	active   bool
	allowed  map[string]bool
	parallel bool
	required bool
}

func (e *upstreamError) StatusCode() int {
	if e.status != 0 {
		return e.status
	}
	if e.IsRequestScoped() {
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

func (e *upstreamError) IsRequestScoped() bool {
	return e.kind == "too_large" || e.kind == "blocked"
}

func (e *upstreamError) IsStreamTruncated() bool { return e.kind == "truncated" }

// imageExt maps the inline image MIME types Amazon Quick accepts as attachments
// to a file extension. Other media (remote images, audio, files) become short
// text markers instead of being uploaded.
var imageExt = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}

// imagePartURL extracts the URL from an OpenAI image_url content part.
func imagePartURL(part map[string]any) string {
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		if u, ok := v["url"].(string); ok {
			return u
		}
	}
	return ""
}

// parseDataImage parses a data:image/...;base64,<data> URL into its MIME type
// and base64 payload.
func parseDataImage(raw string) (mimeType, b64 string, ok bool) {
	mimeType, b64, ok = parseDataURL(raw)
	if !ok || !strings.HasPrefix(mimeType, "image/") {
		return "", "", false
	}
	return mimeType, b64, true
}

// parseDataURL parses any data:<mime>;base64,<data> URL.
func parseDataURL(raw string) (mimeType, b64 string, ok bool) {
	if !strings.HasPrefix(strings.ToLower(raw), "data:") {
		return "", "", false
	}
	semi := strings.IndexByte(raw, ';')
	comma := strings.IndexByte(raw, ',')
	if semi < 0 || comma < 0 || comma < semi {
		return "", "", false
	}
	if !strings.HasPrefix(strings.ToLower(raw[semi:comma]), ";base64") {
		return "", "", false
	}
	return strings.ToLower(raw[len("data:"):semi]), raw[comma+1:], true
}

// mediaExt returns a file extension for a MIME type, defaulting to ".bin".
func mediaExt(mimeType string) string {
	switch mimeType {
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/csv":
		return ".csv"
	case "text/markdown":
		return ".md"
	case "application/json":
		return ".json"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "video/mp4":
		return ".mp4"
	}
	if ext := imageExt[mimeType]; ext != "" {
		return "." + ext
	}
	return ".bin"
}

// allowedMediaMIME is Amazon Quick's accepted attachment content-type set (from
// the upload-attachment validation). Uploading anything else returns 400, so
// unsupported media (e.g. audio/wav) stays a text marker instead.
var allowedMediaMIME = map[string]bool{
	"application/pdf": true, "image/png": true, "image/jpeg": true,
	"audio/mpeg": true, "audio/mp4": true, "audio/x-m4a": true,
	"video/mp4": true, "video/quicktime": true, "video/webm": true, "video/x-matroska": true,
	"video/x-msvideo": true, "video/x-ms-wmv": true, "video/x-m4v": true, "video/mpeg": true,
	"text/plain": true, "text/csv": true, "text/markdown": true, "text/html": true, "text/rtf": true,
	"text/xml": true, "text/vtt": true, "text/javascript": true, "text/x-java-source": true, "text/x-python-script": true,
	"application/json": true, "application/yaml": true, "application/x-yaml": true, "application/zip": true,
	"application/msword": true, "application/vnd.ms-excel": true, "application/vnd.ms-powerpoint": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
}

// audioFormatMIME maps an OpenAI input_audio format to Amazon Quick's content type.
func audioFormatMIME(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "mp3", "mpeg", "mpga":
		return "audio/mpeg"
	case "m4a":
		return "audio/x-m4a"
	case "mp4", "m4b":
		return "audio/mp4"
	}
	return "audio/" + strings.ToLower(strings.TrimSpace(format))
}

// collectMediaPart extracts a file/audio content part (OpenAI file.file_data
// data URL, or input_audio {data, format}) into the attachment list and writes
// a marker. Returns false when there is nothing usable or the type is not one
// Amazon Quick accepts.
func collectMediaPart(v any, kind string, images *[]imageRef, b *strings.Builder) bool {
	if images == nil {
		return false
	}
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	var mimeType, data64 string
	if fd, _ := m["file_data"].(string); fd != "" {
		if mt, d, ok := parseDataURL(fd); ok {
			mimeType, data64 = mt, d
		}
	}
	if data64 == "" {
		if d, _ := m["data"].(string); d != "" {
			if mt, dd, ok := parseDataURL(d); ok {
				mimeType, data64 = mt, dd
			} else {
				data64 = d
				if f, _ := m["format"].(string); f != "" {
					mimeType = audioFormatMIME(f)
				}
			}
		}
	}
	if data64 == "" || !allowedMediaMIME[mimeType] {
		return false
	}
	data, err := base64.StdEncoding.DecodeString(data64)
	if err != nil || len(data) == 0 {
		return false
	}
	name, _ := m["filename"].(string)
	if name == "" {
		name, _ = m["name"].(string)
	}
	if name == "" {
		prefix := "file"
		if kind == "audio" {
			prefix = "audio"
		}
		name = prefix + "_" + itoa(len(*images)+1) + mediaExt(mimeType)
	}
	*images = append(*images, imageRef{name: name, mimeType: mimeType, data: data})
	b.WriteString("[" + kind + ": attached file " + name + "]")
	return true
}

// contentText flattens an OpenAI message content (string or content parts). When
// images is non-nil, inline data:image attachments are collected into it and
// named in the text so the upstream (Claude Opus behind Amazon Quick) can read
// them as uploaded files; other non-text parts become short markers.
func contentText(raw json.RawMessage, images *[]imageRef) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var parts []map[string]any
	if json.Unmarshal(raw, &parts) != nil {
		return "", false
	}
	var b strings.Builder
	for _, part := range parts {
		typ, _ := part["type"].(string)
		switch typ {
		case "text", "input_text", "output_text":
			if t, ok := part["text"].(string); ok {
				b.WriteString(t)
			}
		case "image_url":
			url := imagePartURL(part)
			if mimeType, data64, ok := parseDataImage(url); ok && images != nil && allowedMediaMIME[mimeType] {
				if data, err := base64.StdEncoding.DecodeString(data64); err == nil && len(data) > 0 {
					name := "image_" + itoa(len(*images)+1) + mediaExt(mimeType)
					*images = append(*images, imageRef{name: name, mimeType: mimeType, data: data})
					b.WriteString("[image: attached file " + name + "]")
					continue
				}
			}
			if url != "" && !strings.HasPrefix(strings.ToLower(url), "data:") {
				b.WriteString("[image: " + url + "]")
			} else {
				b.WriteString("[image]")
			}
		case "input_audio":
			if collectMediaPart(part["input_audio"], "audio", images, &b) {
				continue
			}
			b.WriteString("[audio]")
		case "file":
			if collectMediaPart(part["file"], "file", images, &b) {
				continue
			}
			b.WriteString("[file]")
		default:
			if t, ok := part["text"].(string); ok {
				b.WriteString(t)
			}
		}
	}
	return b.String(), true
}

// quickMode maps a requested model name to an Amazon Quick agent mode.
func quickMode(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	if m == autoModelID {
		return "auto"
	}
	if quickModes[m] {
		return m
	}
	if strings.Contains(m, "haiku") || strings.Contains(m, "mini") || strings.Contains(m, "nano") || strings.Contains(m, "fast") || strings.Contains(m, "flash") {
		return "fast"
	}
	return "smart"
}

func parseToolChoice(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return "auto", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.ToLower(strings.TrimSpace(s)), ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		if fn, ok := m["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok {
				return "function", strings.TrimSpace(n)
			}
		}
		if n, ok := m["name"].(string); ok {
			return "function", strings.TrimSpace(n)
		}
		if t, ok := m["type"].(string); ok {
			return strings.ToLower(strings.TrimSpace(t)), ""
		}
	}
	return "auto", ""
}

func argOrEmpty(args string) string {
	if strings.TrimSpace(args) == "" {
		return "{}"
	}
	return args
}

// buildComposeInput converts an OpenAI chat request into the raw pieces of one
// Amazon Quick turn: one item per non-system message (with the key that
// identifies it for thread reuse) and the system instructions. Assistant tool
// calls and tool results are labelled as history (not markers) so the model
// does not repeat a call.
func buildComposeInput(req openaiChatRequest, suffixEffort string) (composeInput, error) {
	defs := toolDefinitions(req.Tools, req.Functions)
	mode, name := parseToolChoice(req.ToolChoice)
	parallel := req.ParallelToolCalls == nil || *req.ParallelToolCalls
	if (mode == "required" && len(defs) == 0) || (mode == "function" && !allowedNames(defs)[name]) {
		return composeInput{}, coreauth.NewRequestScopedError("Amazon Quick: tool_choice requires a declared tool", http.StatusBadRequest)
	}

	// Map tool-call ids to names so tool results can name their call.
	toolNames := map[string]string{}
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				toolNames[tc.ID] = tc.Function.Name
			}
		}
	}

	var systems []string
	var items []msgItem
	var images []imageRef
	for _, m := range req.Messages {
		role := strings.ToLower(m.Role)
		var imgs *[]imageRef
		if role == "user" || role == "tool" {
			imgs = &images
		}
		text, supported := contentText(m.Content, imgs)
		if !supported {
			return composeInput{}, coreauth.NewRequestScopedError("Amazon Quick supports text message content only", http.StatusBadRequest)
		}
		switch role {
		case "system", "developer":
			if strings.TrimSpace(text) != "" {
				systems = append(systems, text)
			}
		case "assistant":
			var lines []string
			var calls []parsedReply
			if strings.TrimSpace(text) != "" {
				lines = append(lines, "Assistant: "+text)
			}
			for _, tc := range m.ToolCalls {
				id := strings.TrimSpace(tc.ID)
				if id == "" {
					id = "unknown"
				}
				nm := strings.TrimSpace(tc.Function.Name)
				if nm == "" {
					nm = "unknown"
				}
				args := strings.TrimSpace(argOrEmpty(tc.Function.Arguments))
				calls = append(calls, parsedReply{id: id, name: nm, arguments: args})
				lines = append(lines, fmt.Sprintf("Assistant tool call (id=%s, name=%s): %s", id, nm, args))
			}
			if len(lines) > 0 {
				items = append(items, msgItem{key: assistantMessageKey(text, calls), block: strings.Join(lines, "\n")})
			}
		case "tool":
			id := strings.TrimSpace(m.ToolCallID)
			nm := strings.TrimSpace(m.Name)
			if nm == "" && id != "" {
				nm = toolNames[id]
			}
			var meta []string
			if id != "" {
				meta = append(meta, "call_id="+id)
			}
			if nm != "" {
				meta = append(meta, "name="+nm)
			}
			body := text
			if strings.TrimSpace(body) == "" {
				body = "(empty)"
			}
			label := ""
			if len(meta) > 0 {
				label = " (" + strings.Join(meta, ", ") + ")"
			}
			items = append(items, msgItem{
				key:   messageKey("tool", id, nm, text),
				block: fmt.Sprintf("Tool result%s: %s", label, body),
			})
		default:
			if strings.TrimSpace(text) != "" {
				items = append(items, msgItem{key: messageKey("user", "", "", text), block: text})
			}
		}
	}

	systemInstr := strings.Join(systems, "\n\n")
	toolsActive := len(defs) > 0 && mode != "none"
	toolSig := ""
	if toolsActive {
		definitions, errDefinitions := json.Marshal(defs)
		if errDefinitions != nil {
			return composeInput{}, coreauth.NewRequestScopedError("Amazon Quick: invalid tool definitions", http.StatusBadRequest)
		}
		toolSig = fmt.Sprintf("%q:%q:%t:%s", mode, name, parallel, definitions)
	}

	reqEffort := firstNonEmpty(suffixEffort, strings.TrimSpace(req.ReasoningEffort))
	if reqEffort == "" && req.Reasoning != nil {
		reqEffort = strings.TrimSpace(req.Reasoning.Effort)
	}
	quick := quickMode(req.Model)
	webSearch := WebSearchDefaultOn()
	if req.WebSearchEnabled != nil {
		webSearch = *req.WebSearchEnabled
	}
	hasAudio := false
	for _, media := range images {
		if strings.HasPrefix(media.mimeType, "audio/") {
			hasAudio = true
			break
		}
	}

	return composeInput{
		model:          quick,
		systemInstr:    systemInstr,
		systemDigest:   digest(systemInstr + "\x00" + toolSig),
		items:          items,
		defs:           defs,
		mode:           mode,
		name:           name,
		parallel:       parallel,
		toolsActive:    toolsActive,
		thinkingEffort: capEffort(resolveThinkingEffort(reqEffort, quick)),
		webSearch:      webSearch,
		images:         images,
		hasAudio:       hasAudio,
	}, nil
}

// assistantMessageKey fingerprints the downstream-visible reply, including
// function calls. Ignore JSON formatting differences in returned arguments.
func assistantMessageKey(text string, calls []parsedReply) string {
	var fingerprint strings.Builder
	fmt.Fprintf(&fingerprint, "%q", normalizeKeyText(text))
	for _, call := range calls {
		args := strings.TrimSpace(call.arguments)
		var compact bytes.Buffer
		if errCompact := json.Compact(&compact, []byte(args)); errCompact == nil {
			args = compact.String()
		}
		fmt.Fprintf(&fingerprint, ":%q:%q:%q", call.id, call.name, args)
	}
	return "assistant:" + digest(fingerprint.String())
}

// parseRequest decodes the translated chat request and trusts the routed model
// over the model alias that arrived in the request body.
func parseRequest(payload []byte, model string) (openaiChatRequest, error) {
	var r openaiChatRequest
	if err := json.Unmarshal(payload, &r); err != nil {
		return r, coreauth.NewRequestScopedError("Amazon Quick: invalid chat request", http.StatusBadRequest)
	}
	if model != "" {
		r.Model = model
	}
	return r, nil
}

func usageJSON(u usageInfo) map[string]any {
	prompt := u.prompt + u.cacheRead + u.cacheWrite
	out := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": u.completion,
		"total_tokens":      prompt + u.completion,
	}
	// Only the cache-read context (the large reused agent context) is reported as
	// cached. Tokens written to the cache this turn are the caller's fresh input,
	// so they are folded into input_tokens (prompt_tokens - cached_tokens) rather
	// than split out as cache creation — otherwise aggressive caching leaves the
	// visible input_tokens stuck at a tiny constant (~2) that never reflects the
	// actual request size.
	if u.cacheRead > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": u.cacheRead}
	}
	return out
}

// usageChunkJSON builds the terminal streaming chunk that carries only usage,
// following the OpenAI include_usage convention (empty choices + usage). The
// host's stream usage parser reads this to record output and cache tokens.
func usageChunkJSON(id string, created int64, model string, u usageInfo) []byte {
	out := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{},
		"usage":   usageJSON(u),
	}
	b, _ := json.Marshal(out)
	return b
}

// completionJSON builds a non-streaming OpenAI chat completion of plain text.
func completionJSON(model string, res chatResult) []byte {
	message := map[string]any{"role": "assistant", "content": res.text}
	if strings.TrimSpace(res.reasoning) != "" {
		message["reasoning_content"] = res.reasoning
	}
	out := map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": "stop",
		}},
		"usage": usageJSON(res.usage),
	}
	b, _ := json.Marshal(out)
	return b
}

// toolCompletionJSON builds a non-streaming completion that returns tool calls.
func toolCompletionJSON(model, text string, replies []parsedReply, usage usageInfo) []byte {
	calls := make([]any, 0, len(replies))
	for i, r := range replies {
		calls = append(calls, map[string]any{
			"id":       r.id,
			"type":     "function",
			"index":    i,
			"function": map[string]any{"name": r.name, "arguments": r.arguments},
		})
	}
	var content any
	if strings.TrimSpace(text) != "" {
		content = text
	}
	out := map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content, "tool_calls": calls},
			"finish_reason": "tool_calls",
		}},
		"usage": usageJSON(usage),
	}
	b, _ := json.Marshal(out)
	return b
}

// chunkJSON builds one OpenAI streaming chunk.
func chunkJSON(id string, created int64, model string, delta map[string]any, finish any) []byte {
	out := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	b, _ := json.Marshal(out)
	return b
}

// toolCallDelta builds a streaming delta that carries one tool call.
func toolCallDelta(index int, r parsedReply) map[string]any {
	return map[string]any{
		"tool_calls": []any{map[string]any{
			"index":    index,
			"id":       r.id,
			"type":     "function",
			"function": map[string]any{"name": r.name, "arguments": r.arguments},
		}},
	}
}
