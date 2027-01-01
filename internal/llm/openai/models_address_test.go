package openai

import "testing"

func TestTheListIsAskedForDetailsWhereThatIsNeeded(t *testing.T) {
	t.Parallel()
	for base, want := range map[string]string{
		"https://api.nano-gpt.com/api/v1":     "https://api.nano-gpt.com/api/v1/models?detailed=true",
		"https://nano-gpt.com/api/v1":         "https://nano-gpt.com/api/v1/models?detailed=true",
		"https://notnano-gpt.com/v1":          "https://notnano-gpt.com/v1/models",
		"https://openrouter.ai/api/v1":        "https://openrouter.ai/api/v1/models",
		"https://a.example/?x=.nano-gpt.com/": "https://a.example/?x=.nano-gpt.com//models",
	} {
		if got := listAddress(base); got != want {
			t.Errorf("listAddress(%q) = %q, want %q", base, got, want)
		}
	}
}
