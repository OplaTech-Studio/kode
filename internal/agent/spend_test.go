package agent

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// A long task sends its whole conversation with every step. That may not end it
// while the provider has nearly all of it in its cache.
func TestCachedInputCountsByItsPrice(t *testing.T) {
	t.Parallel()
	usage := llm.TokenUsage{InputTokens: 100_000, CachedInputTokens: 90_000}
	for name, tc := range map[string]struct {
		price config.ModelPricing
		usage llm.TokenUsage
		want  int
	}{
		"a fiftieth":        {config.ModelPricing{InputPer1M: 0.15, CachedPer1M: 0.003}, usage, 11_800},
		"no price known":    {config.ModelPricing{}, usage, 19_000},
		"cached costs more": {config.ModelPricing{InputPer1M: 1, CachedPer1M: 2}, usage, 100_000},
		"nothing cached":    {config.ModelPricing{InputPer1M: 1, CachedPer1M: 0.1}, llm.TokenUsage{InputTokens: 7}, 7},
		"an odd report":     {config.ModelPricing{InputPer1M: 1, CachedPer1M: 0.5}, llm.TokenUsage{InputTokens: 10, CachedInputTokens: 50}, 5},
	} {
		s := &turnSpend{limit: 1 << 40}
		s.add(tc.usage, tc.price)
		if s.sent != tc.want {
			t.Errorf("%s: counts %d, want %d", name, s.sent, tc.want)
		}
	}
}
