package amazonquick

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	clipexec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Thread reuse, ported from the Node bridge (plugin/threads.mjs). Amazon Quick
// keeps each thread's history server-side, so a request whose messages begin
// with those of a thread answered here before is continued on that thread with
// only the messages that are new. This saves credits and latency on long chats.

const (
	threadTTL  = 6 * time.Hour
	maxThreads = 300
)

// conversationHeaders name the conversation a request belongs to.
var conversationHeaders = []string{
	"x-aws-quick-conversation", "x-magpie-session", "session_id", "session-id",
	"x-session-id", "x-session-affinity", "x-thread-id", "x-conversation-id", "conversation_id",
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:24]
}
// normalizeKeyText canonicalizes message text before fingerprinting so thread
// reuse survives insignificant differences between the reply we produced and the
// reply a client echoes back on the next turn (CRLF vs LF and trailing
// whitespace in particular). The same normalization is applied to both sides, so
// only cosmetic differences are collapsed.
func normalizeKeyText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// messageKey identifies a user message or tool result when the client repeats it.
func messageKey(role, toolCallID, name, content string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" {
		role = "user"
	}
	return role + ":" + digest(toolCallID+"\n"+name+"\n"+normalizeKeyText(content))
}

// conversationFrom resolves the conversation id for a request.
func conversationFrom(opts clipexec.Options) string {
	scope, _ := opts.Metadata[clipexec.CallerScopeMetadataKey].(string)
	if strings.TrimSpace(scope) == "" {
		return ""
	}
	for _, k := range []string{clipexec.CanonicalSessionIDMetadataKey, clipexec.DerivedSessionIDMetadataKey, clipexec.ExecutionSessionMetadataKey} {
		if v, ok := opts.Metadata[k].(string); ok && strings.TrimSpace(v) != "" {
			return digest(scope + "\x00" + v)
		}
	}
	if opts.Headers != nil {
		for _, h := range conversationHeaders {
			if v := strings.TrimSpace(opts.Headers.Get(h)); v != "" {
				return digest(scope + "\x00" + v)
			}
		}
	}
	return ""
}

type threadRecord struct {
	id      string
	keys    []string
	custom  string
	account string
	session string
	busy    bool
	at      time.Time
}

type threadStore struct {
	mu      sync.Mutex
	threads map[string]*threadRecord
}

func newThreadStore() *threadStore {
	return &threadStore{threads: map[string]*threadRecord{}}
}

func hasPrefix(keys, prefix []string) bool {
	if len(prefix) > len(keys) {
		return false
	}
	for i := range prefix {
		if keys[i] != prefix[i] {
			return false
		}
	}
	return true
}

// match returns the thread that keys continues, marking it busy. It returns nil
// when none applies or when the new messages include an assistant reply (which
// must have been written elsewhere).
func (s *threadStore) match(account, session, custom string, keys []string) *threadRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var best *threadRecord
	for id, t := range s.threads {
		if now.Sub(t.at) > threadTTL {
			delete(s.threads, id)
			continue
		}
		if t.busy || t.account != account || t.session != session || t.custom != custom {
			continue
		}
		if len(t.keys) >= len(keys) {
			continue
		}
		if best != nil && len(t.keys) <= len(best.keys) {
			continue
		}
		if hasPrefix(keys, t.keys) {
			best = t
		}
	}
	if best == nil {
		return nil
	}
	for _, k := range keys[len(best.keys):] {
		if strings.HasPrefix(k, "assistant:") {
			return nil
		}
	}
	best.busy = true
	return best
}

// commit records the thread after a successful turn, including the reply.
func (s *threadStore) commit(id, account, session, custom string, keys []string, replyKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.threads, id)
	for len(s.threads) >= maxThreads {
		for k := range s.threads {
			delete(s.threads, k)
			break
		}
	}
	next := make([]string, 0, len(keys)+1)
	next = append(next, keys...)
	next = append(next, replyKey)
	s.threads[id] = &threadRecord{id: id, keys: next, custom: custom, account: account, session: session, at: time.Now()}
}

func (s *threadStore) drop(id string) {
	s.mu.Lock()
	delete(s.threads, id)
	s.mu.Unlock()
}
