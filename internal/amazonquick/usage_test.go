package amazonquick

import "testing"

func TestUsageJSONFoldsCacheWriteIntoInput(t *testing.T) {
	u := usageInfo{prompt: 2, cacheRead: 69278, cacheWrite: 1266, completion: 17}
	out := usageJSON(u)

	promptTokens, _ := out["prompt_tokens"].(int)
	if promptTokens != 2+69278+1266 {
		t.Fatalf("prompt_tokens = %v, want %d", out["prompt_tokens"], 2+69278+1266)
	}
	details, ok := out["prompt_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("prompt_tokens_details missing: %v", out["prompt_tokens_details"])
	}
	cached, _ := details["cached_tokens"].(int)
	if cached != 69278 {
		t.Errorf("cached_tokens = %v, want 69278", details["cached_tokens"])
	}
	if _, present := details["cache_creation_tokens"]; present {
		t.Errorf("cache_creation_tokens must not be reported so cache-write folds into input_tokens, got %v", details["cache_creation_tokens"])
	}
	// Downstream derives input_tokens as prompt_tokens - cached_tokens, which must
	// now reflect the caller's fresh input (2 + 1266) instead of a constant 2.
	if input := promptTokens - cached; input != 2+1266 {
		t.Errorf("derived input_tokens = %d, want %d", input, 2+1266)
	}

	// With no cache at all, there is no cached breakdown.
	if out2 := usageJSON(usageInfo{prompt: 40, completion: 5}); out2["prompt_tokens_details"] != nil {
		t.Errorf("no cache should omit prompt_tokens_details, got %v", out2["prompt_tokens_details"])
	}
}
