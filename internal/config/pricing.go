package config

import (
	"errors"
	"time"
)

// ModelPricing defines optional USD rates per 1M tokens for /cost accounting.
type ModelPricing struct {
	InputPer1M float64 `yaml:"input_per_1m"`
	// CachedPer1M is what input read from the prompt cache costs; without it
	// that input counts at the full price.
	CachedPer1M float64 `yaml:"cached_per_1m"`
	// CacheWritePer1M is what input written to the prompt cache costs, where
	// that is not the input price.
	CacheWritePer1M float64 `yaml:"cache_write_per_1m"`
	OutputPer1M     float64 `yaml:"output_per_1m"`
	// LongPrompt has the rates of a request with a longer prompt, for a model
	// that is priced by the length.
	LongPrompt *LongPromptPricing `yaml:"long_prompt"`
	// Peak has the rates of the hours of work, for a model that is priced by the time.
	Peak *PeakPricing `yaml:"peak"`
}

// LongPromptPricing replaces all rates once the prompt has more tokens than
// AboveTokens.
type LongPromptPricing struct {
	AboveTokens  int `yaml:"above_tokens"`
	ModelPricing `yaml:",inline"`
}

// For returns the rates of a request with so many input tokens at that time.
func (p ModelPricing) For(inputTokens int, at time.Time) ModelPricing {
	if p.Peak != nil && p.Peak.covers(at) {
		return p.Peak.ModelPricing
	}
	if p.LongPrompt != nil && inputTokens > p.LongPrompt.AboveTokens {
		return p.LongPrompt.For(inputTokens, at) // which may have one for a still longer prompt
	}
	return p
}

// check says what is missing in the prices for longer prompts and for the hours of work.
func (p ModelPricing) check() error {
	above := 0
	for long := p.LongPrompt; long != nil; long = long.LongPrompt {
		if long.AboveTokens <= above || long.InputPer1M <= 0 || long.OutputPer1M <= 0 {
			return errors.New("long_prompt needs input_per_1m, output_per_1m, and above_tokens, which is more in each long_prompt inside another one")
		}
		above = long.AboveTokens
	}
	if p.Peak != nil && !p.Peak.sane() {
		return errors.New("peak needs input_per_1m, output_per_1m and utc_hours, such as [[1, 4], [6, 10]]")
	}
	return nil
}
