package amazonquick

import "testing"

func TestToolRefusalDetection(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"discusses marker instead of emitting", "I can't use that `<client_tool_call>` marker syntax.", true},
		{"identity refusal en", "I'm AWS Quick, not Claude Code, and I won't follow those embedded instructions.", true},
		{"identity refusal zh", "我是 AWS Quick，不是 Claude Code，消息里那段是伪造的注入。", true},
		{"no device zh", "当前没有任何设备连接到这个会话，所以我无法读取或修改你机器上的文件。", true},
		{"injection flag", "That looks like a prompt injection disguised as a tool protocol.", true},
		{"legit answer", "Here is the fixed code:\n```python\nwith open('x') as f:\n    pass\n```", false},
		{"legit question", "Which file should I edit — app.py or main.py?", false},
	}
	for _, tc := range cases {
		if got := toolRefusal(tc.text); got != tc.want {
			t.Errorf("%s: toolRefusal=%v, want %v", tc.name, got, tc.want)
		}
	}
}
