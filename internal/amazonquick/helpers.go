package amazonquick

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
)

// decodeMap parses a JSON object payload into a map, or an empty map.
func decodeMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && m != nil {
		return m
	}
	return map[string]any{}
}

// deltaText extracts delta text from a payload that may be a string, {delta} or
// {text}.
func deltaText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		if d, ok := m["delta"].(string); ok && d != "" {
			return d
		}
		if t, ok := m["text"].(string); ok {
			return t
		}
	}
	return ""
}

func intAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(x), "%d", &n); err == nil {
			return n
		}
	}
	return 0
}
