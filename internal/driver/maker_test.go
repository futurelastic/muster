package driver

import "testing"

func TestProviderModelMaker(t *testing.T) {
	for id, want := range map[string]string{
		"openai/gpt-6":                         "openai",
		"openrouter/anthropic/claude-opus-5.5": "anthropic",
		"openrouter/~openai/gpt-latest":        "openai",
		// A provider's own path is not a maker's name.
		"fireworks-ai/accounts/fireworks/models/deep": "fireworks-ai",
		"cloudflare-workers-ai/@cf/meta/llama":        "cloudflare-workers-ai",
		"gpt-6":                                       "",
		"":                                            "",
		"a/":                                          "",
	} {
		if got := ProviderModelMaker(id); got != want {
			t.Errorf("ProviderModelMaker(%q) = %q, want %q", id, got, want)
		}
	}
}
