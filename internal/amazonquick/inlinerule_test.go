package amazonquick

import (
	"encoding/json"
	"strings"
	"testing"
)

func composeSystemPrompt(t *testing.T, payload string) string {
	t.Helper()
	var req openaiChatRequest
	if err := json.Unmarshal([]byte(payload), &req); err != nil {
		t.Fatal(err)
	}
	ci, err := buildComposeInput(req, "")
	if err != nil {
		t.Fatalf("buildComposeInput: %v", err)
	}
	in, err := compose(ci, session{}, defaultConfig(), planFor(nil), nil)
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	return in.systemPrompt
}

func TestInlineRuleOnlyWithoutClientTools(t *testing.T) {
	noTools := composeSystemPrompt(t, `{"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(noTools, "output its full contents directly inline") {
		t.Errorf("plain chat should carry the inline-output rule, got %q", noTools)
	}

	withTools := composeSystemPrompt(t, `{"messages":[{"role":"user","content":"write a file"}],"tools":[{"type":"function","function":{"name":"write_file","description":"write","parameters":{"type":"object"}}}]}`)
	if strings.Contains(withTools, "output its full contents directly inline") {
		t.Errorf("agentic (tools) requests must not carry the inline-output rule, got %q", withTools)
	}
	if !strings.Contains(withTools, "client_tool_call") {
		t.Errorf("agentic requests should still carry the tool bridge prompt, got %q", withTools)
	}
}
