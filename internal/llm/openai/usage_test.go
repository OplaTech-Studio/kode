package openai_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestUsageOfEachProvider(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		usage string
		want  llm.TokenUsage
	}{
		// https://docs.x.ai/docs/guides/reasoning: the reasoning is beside the completion
		"xAI":        {`{"prompt_tokens":32,"completion_tokens":9,"total_tokens":151,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":110}}`, llm.TokenUsage{InputTokens: 32, CachedInputTokens: 8, OutputTokens: 119}},
		"OpenAI":     {`{"prompt_tokens":2000,"completion_tokens":300,"total_tokens":2300,"prompt_tokens_details":{"cached_tokens":1000,"cache_write_tokens":900},"completion_tokens_details":{"reasoning_tokens":200}}`, llm.TokenUsage{InputTokens: 2000, CachedInputTokens: 1000, CacheWriteTokens: 900, OutputTokens: 300}},
		"no total":   {`{"prompt_tokens":20,"completion_tokens":30,"completion_tokens_details":{"reasoning_tokens":25}}`, llm.TokenUsage{InputTokens: 20, OutputTokens: 30}},
		"Kimi":       {`{"prompt_tokens":1000,"completion_tokens":9,"total_tokens":1009,"cached_tokens":900}`, llm.TokenUsage{InputTokens: 1000, CachedInputTokens: 900, OutputTokens: 9}},
		"LiteLLM":    {`{"prompt_tokens":1000,"completion_tokens":9,"total_tokens":1009,"cache_read_input_tokens":600,"cache_creation_input_tokens":300}`, llm.TokenUsage{InputTokens: 1000, CachedInputTokens: 600, CacheWriteTokens: 300, OutputTokens: 9}},
		"impossible": {`{"prompt_tokens":10,"completion_tokens":9,"cached_tokens":600,"prompt_tokens_details":{"cache_write_tokens":-5}}`, llm.TokenUsage{InputTokens: 10, CachedInputTokens: 10, OutputTokens: 9}},
	} {
		resp, _, err := answersOf(t, chunks(`{"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}],"usage":`+tc.usage+`}`, "[DONE]"))
		if err != nil || resp.Usage != tc.want {
			t.Errorf("%s: %+v, want %+v; %v", name, resp.Usage, tc.want, err)
		}
	}
}
