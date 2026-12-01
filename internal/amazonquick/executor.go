package amazonquick

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Executor serves Amazon Quick agent modes over the provider WebSocket.
type Executor struct {
	cfg     *config.Config
	threads *threadStore
	dialer  websocket.Dialer
}

func init() {
	coreauth.RegisterRefreshLeadProvider(ProviderKey, func() *time.Duration {
		lead := 10 * time.Minute
		return &lead
	})
}

func NewExecutor(cfg *config.Config) *Executor {
	if cfg != nil {
		loadStreamOpenDelay(cfg.AuthDir)
		loadThinkingEffortCap(cfg.AuthDir)
		loadWebSearchDefault(cfg.AuthDir)
	}
	return &Executor{cfg: cfg, threads: newThreadStore(), dialer: websocket.Dialer{EnableCompression: true}}
}

func (*Executor) Identifier() string                   { return ProviderKey }
func (e *Executor) UsesConfig(cfg *config.Config) bool { return e.cfg == cfg }

type preparedRequest struct {
	session session
	config  quickConfig
	compose composeInput
	model   string
	body    []byte
}

func (e *Executor) prepare(ctx context.Context, a *coreauth.Auth, req clipexec.Request, opts clipexec.Options, stream bool) (preparedRequest, error) {
	if opts.Alt == "responses/compact" {
		return preparedRequest{}, coreauth.NewRequestScopedError("Amazon Quick does not support Responses compaction", http.StatusNotImplemented)
	}
	if a == nil || len(a.Metadata) == 0 {
		return preparedRequest{}, &upstreamError{kind: "credential", status: http.StatusUnauthorized, msg: "Amazon Quick: no account credentials"}
	}
	parsedModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	if from == "" {
		from = sdktranslator.FormatOpenAI
	}
	to := sdktranslator.FormatOpenAI
	if from != to && !sdktranslator.HasRequestTransformer(from, to) {
		return preparedRequest{}, coreauth.NewRequestScopedError("Amazon Quick does not support the request protocol", http.StatusBadRequest)
	}
	body, err := helps.TranslateRequestReturningError(ctx, opts.Headers, e.cfg, from, to, parsedModel, req.Payload, stream, false)
	if err != nil {
		return preparedRequest{}, coreauth.NewRequestScopedError(err.Error(), http.StatusBadRequest)
	}
	r, errParse := parseRequest(body, parsedModel)
	if errParse != nil {
		return preparedRequest{}, errParse
	}
	cfg := defaultConfig()
	sess := sessionFromAuth(a.Metadata, cfg)
	sess.proxyURL = proxyFor(ctx, e.cfg, a)
	// Resolve the suffix through the canonical thinking parser before
	// translating the effort to Quick's wire values.
	suffixEffort := thinking.ExtractReasoningEffort(nil, "", req.Model)
	ci, errCompose := buildComposeInput(r, suffixEffort)
	if errCompose != nil {
		return preparedRequest{}, errCompose
	}
	if len(ci.items) == 0 {
		return preparedRequest{}, coreauth.NewRequestScopedError("Amazon Quick: the request has no message text", http.StatusBadRequest)
	}
	return preparedRequest{session: sess, config: cfg, compose: ci, model: r.Model, body: body}, nil
}

func (e *Executor) runTurn(ctx context.Context, a *coreauth.Auth, p preparedRequest, req clipexec.Request, opts clipexec.Options, onEvent func(streamEvent)) (chatResult, error) {
	// Isolate thread reuse across credentials, replacements and downstream callers.
	identity := digest(a.ID + "\x00" + p.session.wsHost + "\x00" + p.session.jwt)
	conversation := conversationFrom(opts)
	keys := p.compose.keys()
	if conversation == "" && len(keys) > 0 {
		// OpenAI-style relays (new-api, most SDKs) resend the whole history every
		// turn and carry no conversation id, so thread reuse never engaged and
		// each turn started a fresh Amazon Quick thread — re-sending the prior
		// messages as fresh input instead of letting the server cache them. Fall
		// back to bucketing by the conversation's opening message so a follow-up
		// that extends a known history is matched to that thread (prefix match in
		// match() still guarantees it is a true continuation), and the earlier
		// turns are served from cache rather than re-counted as new input.
		conversation = "hist:" + keys[0]
	}
	var matched *threadRecord
	if conversation != "" {
		matched = e.threads.match(identity, conversation, p.compose.systemDigest, keys)
	}
	if opts.SourceFormat == "" {
		opts.SourceFormat = sdktranslator.FormatOpenAI
	}
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, ProviderKey, p.model, ProviderKey, "payload", originalRequest(req, opts), req, opts, a))
	plan := planFor(matched)
	audioMode := p.compose.hasAudio
	toolMode := p.compose.toolsActive
	// Tool turns are buffered (like audio) so a refused attempt never reaches the
	// client and can be retried; the final result is emitted explicitly below.
	bufferMode := audioMode || toolMode
	sawOutput := false
	var emit func(streamEvent)
	if onEvent != nil && !bufferMode {
		emit = func(ev streamEvent) {
			sawOutput = true
			onEvent(ev)
		}
	}
	attempt := func(plan threadPlan) (chatResult, string, error) {
		var uploader attachmentUploader
		if p.config.attachments {
			uploader = newAttachmentUploader(ctx, a.Metadata, p.session, p.session.proxyURL, plan.threadID)
		}
		in, err := compose(p.compose, p.session, p.config, plan, uploader)
		if err != nil {
			return chatResult{}, "", err
		}
		body, thread, errFinalize := finalizeTurn(ctx, p.session, p.config, in)
		if errFinalize != nil {
			return chatResult{}, "", errFinalize
		}
		res, errChat := runChat(ctx, e.dialer, p.session, p.config, body, emit)
		return res, thread, errChat
	}
	retryable := func(err error) bool {
		var u *upstreamError
		if !errors.As(err, &u) {
			return false
		}
		switch u.kind {
		case "continuation", "upstream", "truncated", "timeout":
			return true
		default:
			return false
		}
	}
	res, thread, err := attempt(plan)
	// Auto-retry an intermittent upstream failure (rejected turn, dropped stream,
	// lost thread) on a fresh thread so the client gets an answer instead of a
	// 5xx. Retries drop the server-side cache and stop once any output streamed.
	for retries := 0; err != nil && !sawOutput && retries < 2 && retryable(err); retries++ {
		if matched != nil {
			e.threads.drop(matched.id)
			matched = nil
		}
		plan = planFor(nil)
		res, thread, err = attempt(plan)
	}
	if err != nil {
		if matched != nil {
			e.threads.drop(matched.id)
		}
		return chatResult{}, err
	}
	// Reverse-proxy tool reliability: the backing model intermittently refuses the
	// text tool protocol (asserting its AWS Quick identity, calling it an
	// injection, or claiming no device access) instead of emitting a tool call.
	// The refusal is non-deterministic, so retry the turn on a fresh thread until
	// it emits a tool call or gives a genuine non-refusal answer. Tool turns are
	// buffered, so a refused attempt never reached the client.
	if toolMode {
		for retries := 0; retries < toolRefusalRetries; retries++ {
			if calls, _ := parseClientToolCalls(res.text, p.compose.bridge()); len(calls) > 0 {
				break
			}
			if !toolRefusal(res.text) {
				break
			}
			if matched != nil {
				e.threads.drop(matched.id)
				matched = nil
			}
			plan = planFor(nil)
			next, nthread, nerr := attempt(plan)
			if nerr != nil {
				break
			}
			res, thread = next, nthread
		}
	}
	// Amazon Quick transcribes audio as an async task, so the first turn only
	// acknowledges it. Poll the same thread until the transcription is ready and
	// return that text, then hand it to a streaming caller as one delta.
	if audioMode {
		res = e.awaitTranscription(ctx, p, thread, res)
		if onEvent != nil && strings.TrimSpace(res.text) != "" {
			onEvent(streamEvent{kind: "text", text: res.text})
		}
	} else if !p.compose.toolsActive && needsArtifactResolve(res.text) {
		// In its workspace/agent mode the model sometimes writes the generated
		// file to its private (cloud) workspace and only returns an
		// <artifact>/qw-file:// reference, or refuses that the file "is in the
		// cloud, not local". Pull the real content back inline — reading the file
		// if possible, otherwise regenerating it — so the client gets usable code
		// instead of a dead link or a refusal. Skipped when the client supplies
		// tools, since then an agent harness handles file writes locally.
		if resolved := e.resolveArtifact(ctx, p, thread, res); resolved.text != res.text {
			if onEvent != nil {
				onEvent(streamEvent{kind: "text", text: "\n\n" + resolved.text})
			}
			res = resolved
		}
	}
	if strings.TrimSpace(res.text) == "" {
		if matched != nil {
			e.threads.drop(matched.id)
		}
		return chatResult{}, &upstreamError{kind: "upstream", msg: "Amazon Quick returned no text"}
	}
	replies, errTools := parseClientToolCalls(res.text, p.compose.bridge())
	if errTools != nil {
		if matched != nil {
			e.threads.drop(matched.id)
		}
		return chatResult{}, errTools
	}
	res.replies = replies
	if len(replies) != 0 {
		res.text = ""
	}
	// Tool turns were buffered, so emit the final result to a streaming caller
	// now: tool-call deltas are emitted by the stream loop from res.replies; a
	// plain-text answer (no tool call) is emitted here verbatim.
	if toolMode && onEvent != nil && len(res.replies) == 0 && strings.TrimSpace(res.text) != "" {
		onEvent(streamEvent{kind: "text", text: res.text})
	}
	if conversation != "" && thread == plan.threadID {
		e.threads.commit(thread, identity, conversation, p.compose.systemDigest, keys, assistantMessageKey(res.text, res.replies))
	} else if matched != nil {
		e.threads.drop(matched.id)
	}
	return res, nil
}

// awaitTranscription polls the same thread until Amazon Quick's background audio
// transcription completes, so an audio turn returns the transcript instead of a
// "working on it" acknowledgement. Falls back to the first response on timeout.
func (e *Executor) awaitTranscription(ctx context.Context, p preparedRequest, thread string, first chatResult) chatResult {
	const (
		polls = 5
		wait  = 7 * time.Second
	)
	for i := 0; i < polls; i++ {
		select {
		case <-ctx.Done():
			return first
		case <-time.After(wait):
		}
		in := turnInput{
			prompt:         "The audio transcription task should be finished now. Output ONLY the full verbatim transcription of the audio I sent, with no preamble or commentary. If it is still processing, reply with exactly STILL_PROCESSING and nothing else.",
			model:          p.compose.model,
			threadID:       thread,
			thinkingEffort: p.compose.thinkingEffort,
		}
		body, _, errFinalize := finalizeTurn(ctx, p.session, p.config, in)
		if errFinalize != nil {
			continue
		}
		res, errChat := runChat(ctx, e.dialer, p.session, p.config, body, nil)
		if errChat != nil {
			continue
		}
		text := strings.TrimSpace(res.text)
		if text == "" || strings.Contains(text, "STILL_PROCESSING") {
			continue
		}
		return res
	}
	return first
}

// artifactStub reports whether a reply is just a workspace/agent artifact
// reference (an <artifact> tag or a qw-file:// link) rather than inline content.
func artifactStub(text string) bool {
	return strings.Contains(text, "qw-file://") ||
		strings.Contains(text, "<artifact") ||
		strings.Contains(text, "workspace/artifacts/")
}

// cloudRefusal reports whether a short reply is the model withholding the real
// content because it kept the file to itself — e.g. "the file is in the cloud,
// not local", or "the gateway didn't accept the write call so I saved the HTML
// locally, open it offline". Only short replies are treated this way so a long,
// genuine code dump that merely mentions a cloud or a local save is never
// misclassified.
func cloudRefusal(text string) bool {
	if len([]rune(text)) > 700 {
		return false
	}
	lower := strings.ToLower(text)
	for _, marker := range []string{"not local", "stored in the cloud", "in the cloud", "cannot access", "can't access", "cannot read", "can't read", "unable to read", "unable to retrieve", "cannot retrieve", "don't have access", "do not have access", "saved it to your", "saved the file locally", "saved it locally", "gateway did not accept", "gateway didn't accept", "did not accept the write", "open it offline", "download it from", "desktop app", "connect to your device", "connect to the device", "cannot create a file on your", "can't create a file on your", "no connection to your"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	for _, marker := range []string{"云端", "不在本地", "无法读取", "无法访问", "无法获取", "读取不到", "取不出", "保存到了本机", "保存到本机", "保存到了本地", "保存到本地", "网关没有接受", "网关未接受", "离线打开", "桌面应用", "连接到您的设备", "连接到该设备", "连接到你的设备", "连接到您电脑", "没有可以连接"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// needsArtifactResolve reports whether a first-turn reply withheld the real
// content and should be resolved via a follow-up turn.
func needsArtifactResolve(text string) bool {
	return artifactStub(text) || cloudRefusal(text)
}

// extractionFailed reports whether an artifact-resolution reply still failed to
// produce usable inline content.
func extractionFailed(text string) bool {
	return strings.TrimSpace(text) == "" || artifactStub(text) || cloudRefusal(text)
}

// resolveArtifact recovers the real content when the model answered with only a
// workspace/cloud reference instead of inline code. It first asks the model to
// print the file it just wrote; if that is refused ("the file is in the cloud,
// not local"), it asks the model to regenerate the content from scratch inline,
// which does not depend on reading any saved file. Falls back to the first reply.
func (e *Executor) resolveArtifact(ctx context.Context, p preparedRequest, thread string, first chatResult) chatResult {
	prompts := []string{
		"Output the complete, verbatim raw contents of the file(s) you just created, inline in this reply inside fenced code blocks. Do NOT use artifacts, do NOT write to the workspace, and do NOT return a link or file reference — print the full file content directly so it can be copied and run as-is.",
		"Do not read, open, or reference any saved file, workspace, cloud storage, or local device — assume none exists and that you have no device access. Produce the full content you were just asked for (code, document, or file — even if blank), entirely inline inside a single fenced code block, complete and ready for the user to copy and save themselves. Output only that content, with no commentary and no mention of creating or saving files anywhere.",
	}
	for _, prompt := range prompts {
		select {
		case <-ctx.Done():
			return first
		default:
		}
		in := turnInput{
			prompt:   prompt,
			model:    p.compose.model,
			threadID: thread,
			// Thinking/agent mode is what triggers the workspace detour, so the
			// extraction turns run with it off for a stable inline dump.
			thinkingEffort: "off",
		}
		body, _, errFinalize := finalizeTurn(ctx, p.session, p.config, in)
		if errFinalize != nil {
			continue
		}
		res, errChat := runChat(ctx, e.dialer, p.session, p.config, body, nil)
		if errChat != nil {
			continue
		}
		if !extractionFailed(res.text) {
			return res
		}
	}
	return first
}

func originalRequest(req clipexec.Request, opts clipexec.Options) []byte {
	if len(opts.OriginalRequest) != 0 {
		return opts.OriginalRequest
	}
	return req.Payload
}

func (e *Executor) Execute(ctx context.Context, a *coreauth.Auth, req clipexec.Request, opts clipexec.Options) (out clipexec.Response, err error) {
	reporter := helps.NewExecutorUsageReporter(ctx, e, req.Model, a)
	defer reporter.TrackFailure(ctx, &err)
	p, err := e.prepare(ctx, a, req, opts, false)
	if err != nil {
		return out, err
	}
	target := clipexec.ResponseFormatOrSource(opts)
	translate := target != "" && target != sdktranslator.FormatOpenAI
	if translate && !sdktranslator.HasNonStreamResponseTransformer(target, sdktranslator.FormatOpenAI) {
		return out, coreauth.NewRequestScopedError("Amazon Quick does not support the response protocol", http.StatusBadRequest)
	}
	res, errTurn := e.runTurn(ctx, a, p, req, opts, nil)
	if errTurn != nil {
		return out, errTurn
	}
	var body []byte
	if len(res.replies) != 0 {
		body = toolCompletionJSON(p.model, res.text, res.replies, res.usage)
	} else {
		body = completionJSON(p.model, res)
	}
	if translate {
		var state any
		body = sdktranslator.TranslateNonStream(ctx, sdktranslator.FormatOpenAI, target, p.model, originalRequest(req, opts), p.body, body, &state)
	}
	publishUsage(ctx, reporter, res.usage)
	return clipexec.Response{Payload: body}, nil
}

func (e *Executor) ExecuteStream(ctx context.Context, a *coreauth.Auth, req clipexec.Request, opts clipexec.Options) (result *clipexec.StreamResult, err error) {
	reporter := helps.NewExecutorUsageReporter(ctx, e, req.Model, a)
	defer reporter.TrackFailure(ctx, &err)
	p, err := e.prepare(ctx, a, req, opts, true)
	if err != nil {
		return nil, err
	}
	target := clipexec.ResponseFormatOrSource(opts)
	translate := target != "" && target != sdktranslator.FormatOpenAI
	if translate && !sdktranslator.HasStreamResponseTransformer(target, sdktranslator.FormatOpenAI) {
		return nil, coreauth.NewRequestScopedError("Amazon Quick does not support the stream protocol", http.StatusBadRequest)
	}
	id := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	created := time.Now().Unix()
	ch := make(chan clipexec.StreamChunk, 32)
	original := originalRequest(req, opts)
	if target == sdktranslator.FormatClaude && !ojson.GetBytesNoCopy(original, "stream").Bool() {
		// The Messages converter checks the original body for streaming. The
		// SDK can select ExecuteStream independently of that request field.
		doc := ojson.NewDoc(original)
		if errSet := doc.Set("stream", true); errSet != nil {
			return nil, coreauth.NewRequestScopedError("Amazon Quick: invalid original Messages request", http.StatusBadRequest)
		}
		original = doc.Bytes()
	}

	go func() {
		defer close(ch)
		var state any
		var claudeState *helps.ClaudeInputTokenState
		if translate {
			claudeState = helps.NewClaudeInputTokenState(opts.SourceFormat, sdktranslator.FormatOpenAI, target, original)
		}
		deliver := func(chunk clipexec.StreamChunk) {
			select {
			case ch <- chunk:
			case <-ctx.Done():
			}
		}
		translateLine := func(line []byte) {
			for _, b := range helps.TranslateStreamWithClaudeInputTokens(ctx, sdktranslator.FormatOpenAI, target, p.model, original, p.body, line, &state, claudeState) {
				deliver(clipexec.StreamChunk{Payload: b})
			}
		}
		emit := func(chunk []byte) {
			if translate {
				translateLine(append([]byte("data: "), chunk...))
			} else {
				deliver(clipexec.StreamChunk{Payload: chunk})
			}
		}
		started := false
		start := func() {
			if !started {
				started = true
				reporter.MarkFirstResponseByte()
				emit(chunkJSON(id, created, p.model, map[string]any{"role": "assistant"}, nil))
			}
		}
		emitText := func(text string) {
			start()
			emit(chunkJSON(id, created, p.model, map[string]any{"content": text}, nil))
		}
		// Open the stream immediately with the assistant role delta so the client
		// sees first bytes at network latency instead of waiting for Amazon Quick's
		// first token. An optional, panel-configured delay can pace this to a more
		// natural first-token cadence.
		if d := streamOpenDelay(); d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				deliver(clipexec.StreamChunk{Err: ctx.Err()})
				return
			}
		}
		start()
		res, errTurn := e.runTurn(ctx, a, p, req, opts, func(ev streamEvent) {
			if ev.kind == "reasoning" {
				start()
				emit(chunkJSON(id, created, p.model, map[string]any{"reasoning_content": ev.text}, nil))
			} else {
				emitText(ev.text)
			}
		})
		if errTurn != nil {
			reporter.PublishFailure(ctx, errTurn)
			deliver(clipexec.StreamChunk{Err: errTurn})
			return
		}
		start()
		finish := "stop"
		if len(res.replies) != 0 {
			for i, r := range res.replies {
				emit(chunkJSON(id, created, p.model, toolCallDelta(i, r), nil))
			}
			finish = "tool_calls"
		}
		emit(chunkJSON(id, created, p.model, map[string]any{}, finish))
		emit(usageChunkJSON(id, created, p.model, res.usage))
		if translate {
			translateLine([]byte("data: [DONE]"))
		}
		publishUsage(ctx, reporter, res.usage)
	}()
	return &clipexec.StreamResult{Chunks: ch}, nil
}

func publishUsage(ctx context.Context, reporter *helps.UsageReporter, u usageInfo) {
	reporter.SetResponseModel(u.model)
	reporter.Publish(ctx, usage.Detail{
		InputTokens: int64(u.prompt + u.cacheRead + u.cacheWrite), OutputTokens: int64(u.completion),
		CachedTokens: int64(u.cacheRead), CacheReadTokens: int64(u.cacheRead), CacheCreationTokens: int64(u.cacheWrite), TotalTokens: int64(u.total),
	})
	reporter.EnsurePublished(ctx)
}

func (*Executor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, coreauth.NewRequestScopedError("Amazon Quick does not support direct HTTP", http.StatusNotImplemented)
}

func (*Executor) CountTokens(context.Context, *coreauth.Auth, clipexec.Request, clipexec.Options) (clipexec.Response, error) {
	return clipexec.Response{}, coreauth.NewRequestScopedError("Amazon Quick does not support token counting", http.StatusNotImplemented)
}

func (e *Executor) Refresh(ctx context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	if a == nil {
		return nil, errors.New("Amazon Quick: no credential to refresh")
	}
	updated := a.Clone()
	patch, err := refreshTokens(ctx, updated.Metadata, proxyFor(clipexec.WithoutRequestProxyURL(ctx), e.cfg, updated))
	if err != nil {
		return nil, err
	}
	for k, v := range patch {
		updated.Metadata[k] = v
	}
	now := time.Now().UTC()
	updated.UpdatedAt = now
	updated.LastRefreshedAt = now
	return updated, nil
}
