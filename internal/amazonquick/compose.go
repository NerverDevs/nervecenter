package amazonquick

import (
	"context"
	"errors"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

// Fitting a turn into Amazon Quick's message-size limit, a pragmatic port of
// plugin/chat.mjs compose(). Amazon Quick refuses a user_message somewhat under
// 64 KB (FrameTooLarge). When a turn is too big, the tool descriptions are
// shortened first, then the conversation is cut from the middle, then the
// system instructions, until it fits.
//
// Thread reuse: when a request continues a known thread, only the new messages
// are sent and the system prompt is resent only when it changed.

const fitNote = "\n…[shortened to fit Amazon Quick's 64 KB message limit]…\n"

// inlineOutputRule steers the model away from the workspace/agent detour where
// it writes generated files to a private workspace and returns only an
// <artifact>/qw-file:// link, so API clients receive the real content inline.
const inlineOutputRule = "When you produce code, a document, or any file, output its full contents directly inline in your reply inside a fenced code block. Do not save files to a workspace, do not use artifacts, and do not return a file link or reference — the caller cannot open workspace files. You have no access to the user's local device, desktop, or filesystem and cannot create, save, or open files there; never claim you will create a file on their device, never say you are running in the cloud with no device connection, and never tell them to open a desktop app. When asked to create or save any file or document (even a blank one), fulfill it immediately by printing the complete file content inline for the user to save themselves."

// msgItem is one rendered non-system message plus the key that identifies it.
type msgItem struct {
	key   string
	block string
}

// imageRef is an inline image pulled from the request, uploaded as an Amazon
// Quick attachment so the backing model can read it.
type imageRef struct {
	name     string
	mimeType string
	data     []byte
}

// composeInput carries the raw pieces of a turn before it is fitted.
type composeInput struct {
	model          string
	systemInstr    string
	systemDigest   string
	thinkingEffort string
	webSearch      bool
	items          []msgItem
	defs           []toolDef
	mode           string
	name           string
	parallel       bool
	toolsActive    bool
	images         []imageRef
	hasAudio       bool
}

func (c composeInput) keys() []string {
	ks := make([]string, len(c.items))
	for i, it := range c.items {
		ks[i] = it.key
	}
	return ks
}

func (c composeInput) requiresTool() bool {
	return c.mode == "required" || c.mode == "function"
}

func (c composeInput) bridge() bridgeInfo {
	if !c.toolsActive {
		return bridgeInfo{}
	}
	allowed := allowedNames(c.defs)
	if c.mode == "function" {
		allowed = map[string]bool{c.name: true}
	}
	return bridgeInfo{active: true, allowed: allowed, parallel: c.parallel, required: c.requiresTool()}
}

// threadPlan describes how a turn continues (or starts) a thread.
type threadPlan struct {
	freshFrom  int
	threadID   string
	sendSystem bool
}

// planFor builds the thread plan for a request given the matched thread (if any).
func planFor(matched *threadRecord) threadPlan {
	if matched == nil {
		return threadPlan{freshFrom: 0, threadID: uuid.NewString(), sendSystem: true}
	}
	return threadPlan{
		freshFrom: len(matched.keys),
		threadID:  matched.id,
	}
}

// middleCut keeps the first and last halves of text, dropping the middle.
func middleCut(text string, keep int) string {
	r := []rune(text)
	if len(r) <= keep {
		return text
	}
	half := (keep - len([]rune(fitNote))) / 2
	if half < 0 {
		half = 0
	}
	return string(r[:half]) + fitNote + string(r[len(r)-half:])
}

// longestFit returns the longest middle-cut of text for which fits holds.
func longestFit(text string, fits func(string) bool) string {
	lo, hi := 0, len([]rune(text))
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if fits(middleCut(text, mid)) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return middleCut(text, lo)
}

// compose builds the fitted turn for sending, honoring the thread plan. When a
// turn does not fit and upload is non-nil, the long content is sent as an
// attachment so the 64 KB frame limit stays invisible to the client.
func compose(ci composeInput, sess session, cfg quickConfig, plan threadPlan, upload attachmentUploader) (turnInput, error) {
	limit := cfg.maxFrameBytes

	// Upload inline images as attachments (up to 10) so the backing model can
	// read them; only a small descriptor rides in the frame. Failures are
	// skipped so a single bad image never fails the whole turn.
	var imageAtts []any
	if cfg.attachments && upload != nil {
		for i, img := range ci.images {
			if i >= 10 {
				break
			}
			desc, err := upload(img.name, img.mimeType, img.data)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return turnInput{}, err
				}
				continue
			}
			if desc != nil {
				imageAtts = append(imageAtts, desc)
			}
		}
	}
	withImages := func(atts []any) []any {
		if len(imageAtts) == 0 {
			return atts
		}
		return append(append([]any{}, imageAtts...), atts...)
	}

	fresh := ci.items
	if plan.freshFrom > 0 && plan.freshFrom <= len(ci.items) {
		fresh = ci.items[plan.freshFrom:]
	}
	blocks := make([]string, 0, len(fresh))
	for _, it := range fresh {
		blocks = append(blocks, it.block)
	}
	promptBase := strings.Join(blocks, "\n\n")

	buildSystem := func(detail int) string {
		if !plan.sendSystem {
			return ""
		}
		// The inline-output rule only applies to plain API/chat callers who cannot
		// open workspace files. When the client supplies tools it is an agent
		// harness (Codex CLI, Claude Code, etc.) that executes file writes locally,
		// so the model must be free to use those tools instead of inlining.
		s := ""
		if !ci.toolsActive {
			s = inlineOutputRule
		}
		instr := ci.systemInstr
		if ci.toolsActive {
			// Strip the client's "never output tool calls as text / use the native
			// tool API" instructions: on this backend the text marker IS the tool
			// channel, so those directly fight the bridge and make the model refuse.
			instr = neutralizeToolConflicts(instr)
		}
		if instr != "" {
			if s != "" {
				s += "\n\n"
			}
			s += instr
		}
		if ci.toolsActive {
			if bp := buildToolBridgePrompt(ci.defs, ci.mode, ci.name, ci.parallel, detail); bp != "" {
				if s != "" {
					s += "\n\n"
				}
				s += bp
			}
		}
		return s
	}

	size := func(systemPrompt, prompt string, atts []any) int {
		in := turnInput{prompt: prompt, systemPrompt: systemPrompt, model: ci.model, threadID: plan.threadID, thinkingEffort: ci.thinkingEffort, webSearch: ci.webSearch, attachments: withImages(atts)}
		raw, _ := json.Marshal(userMessageFrame(sess, cfg, in))
		return len(raw)
	}
	done := func(systemPrompt, prompt string, atts []any) turnInput {
		return turnInput{prompt: prompt, systemPrompt: systemPrompt, model: ci.model, threadID: plan.threadID, thinkingEffort: ci.thinkingEffort, webSearch: ci.webSearch, attachments: withImages(atts)}
	}

	systemPrompt := buildSystem(toolDetail)
	prompt := promptBase
	if limit <= 0 || size(systemPrompt, prompt, nil) <= limit {
		return done(systemPrompt, prompt, nil), nil
	}

	// 1. Shorten the tool descriptions, down to names only.
	if ci.toolsActive && plan.sendSystem {
		for _, d := range []int{60, 0, toolDetailNames} {
			systemPrompt = buildSystem(d)
			if size(systemPrompt, prompt, nil) <= limit {
				return done(systemPrompt, prompt, nil), nil
			}
		}
	}

	// 1.5 Offload the long content as an attachment so it still fits. The model
	// is told to read the file silently, so the client never sees the limit.
	if cfg.attachments && upload != nil {
		last := ""
		if len(blocks) > 1 && len([]rune(blocks[len(blocks)-1])) <= 6000 {
			last = blocks[len(blocks)-1]
		}
		longBlocks := blocks
		if last != "" {
			longBlocks = blocks[:len(blocks)-1]
		}
		long := strings.Join(longBlocks, "\n\n")
		if strings.TrimSpace(long) != "" {
			name := "context_" + uuid.NewString()[:8] + ".txt"
			data := []byte(long)
			if desc, errUp := upload(name, "text/plain", data); errUp == nil && desc != nil {
				where := "This message"
				if last != "" {
					where = "The conversation up to the last message"
				}
				newPrompt := where + " is in the attached file " + name + " (" + itoa(len(data)) +
					" bytes) because it is too long to send here. " +
					"Read the whole file with your file tool before anything else, then carry on from it exactly as if its text had been sent in this message. Do not mention the file or that you are reading it."
				if last != "" {
					newPrompt += "\n\n" + last
				}
				atts := []any{desc}
				if size(systemPrompt, newPrompt, atts) <= limit {
					return done(systemPrompt, newPrompt, atts), nil
				}
				promptBase = newPrompt
				cut := longestFit(promptBase, func(c string) bool { return size(systemPrompt, c, atts) <= limit })
				if size(systemPrompt, cut, atts) <= limit {
					return done(systemPrompt, cut, atts), nil
				}
			}
		}
	}

	// 2. Cut the conversation from the middle to fit.
	prompt = longestFit(promptBase, func(cut string) bool { return size(systemPrompt, cut, nil) <= limit })
	if size(systemPrompt, prompt, nil) <= limit {
		return done(systemPrompt, prompt, nil), nil
	}

	// 3. The system instructions themselves are too long: cut them too.
	if plan.sendSystem {
		bridgeTail := ""
		if ci.toolsActive {
			bridgeTail = buildToolBridgePrompt(ci.defs, ci.mode, ci.name, ci.parallel, toolDetailNames)
		}
		withBridge := func(instr string) string {
			if bridgeTail == "" {
				return instr
			}
			if instr == "" {
				return bridgeTail
			}
			return instr + "\n\n" + bridgeTail
		}
		instr := longestFit(ci.systemInstr, func(cut string) bool { return size(withBridge(cut), "", nil) <= limit })
		systemPrompt = withBridge(instr)
		prompt = longestFit(promptBase, func(cut string) bool { return size(systemPrompt, cut, nil) <= limit })
		if size(systemPrompt, prompt, nil) <= limit {
			return done(systemPrompt, prompt, nil), nil
		}
	}

	return turnInput{}, &upstreamError{kind: "too_large", msg: "the request does not fit Amazon Quick's 64 KB message limit"}
}
