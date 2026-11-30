package amazonquick

import "testing"

func TestThinkingEffortCap(t *testing.T) {
	t.Cleanup(func() { SetThinkingEffortCap("") })

	cases := []struct {
		cap    string
		effort string
		want   string
	}{
		{"", "high", "high"},
		{"high", "high", "high"},
		{"medium", "high", "medium"},
		{"medium", "medium", "medium"},
		{"medium", "low", "low"},
		{"low", "high", "low"},
		{"low", "medium", "low"},
		{"off", "high", "off"},
		{"off", "", ""},
		{"medium", "", ""},
		{"medium", "unknown", "unknown"},
	}
	for _, tc := range cases {
		SetThinkingEffortCap(tc.cap)
		if got := capEffort(tc.effort); got != tc.want {
			t.Errorf("cap=%q effort=%q: got %q, want %q", tc.cap, tc.effort, got, tc.want)
		}
	}
}

func TestThinkingEffortCapRoundTrip(t *testing.T) {
	t.Cleanup(func() { SetThinkingEffortCap("") })
	for _, v := range []string{"off", "low", "medium"} {
		SetThinkingEffortCap(v)
		if got := ThinkingEffortCap(); got != v {
			t.Errorf("ThinkingEffortCap after set %q = %q", v, got)
		}
	}
	SetThinkingEffortCap("high")
	if got := ThinkingEffortCap(); got != "" {
		t.Errorf("high cap should report uncapped, got %q", got)
	}
}
