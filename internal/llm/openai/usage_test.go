package openai_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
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

func TestOpenRouterBYOKUsageCost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		usage        string
		pricing      config.ModelPricing
		wantReported bool
		wantCost     float64
		capUSD       float64
		wantCapHit   bool
	}{
		"fee plus upstream cost": {
			usage:        `{"prompt_tokens":100000,"completion_tokens":10000,"total_tokens":110000,"cost":0.02,"is_byok":true,"cost_details":{"upstream_inference_cost":0.40}}`,
			pricing:      config.ModelPricing{InputPer1M: 3, OutputPer1M: 15},
			wantReported: true, wantCost: 0.42, capUSD: 0.30, wantCapHit: true,
		},
		"zero fee inside free allowance": {
			usage:        `{"prompt_tokens":100000,"completion_tokens":10000,"total_tokens":110000,"cost":0,"is_byok":true,"cost_details":{"upstream_inference_cost":0.40}}`,
			wantReported: true, wantCost: 0.40,
		},
		"fee without upstream falls back to local pricing": {
			usage:        `{"prompt_tokens":100000,"completion_tokens":10000,"total_tokens":110000,"cost":0.02,"is_byok":true,"cost_details":{}}`,
			pricing:      config.ModelPricing{InputPer1M: 3, OutputPer1M: 15},
			wantReported: false, wantCost: 0.45, capUSD: 0.30, wantCapHit: true,
		},
		"standard non-byok cost": {
			usage:        `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,"cost":0.15,"is_byok":false}`,
			wantReported: true, wantCost: 0.15,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, chunks(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}],"usage":`+tc.usage+`}`, "[DONE]"))
			}))
			t.Cleanup(srv.Close)

			client := openai.NewClient(openai.Options{
				Endpoint: stream.Endpoint{
					Protocol: config.ProtocolOpenAI,
					BaseURL:  srv.URL,
					APIKey:   config.NewSecret("sk-unit-test-key"),
				},
			})
			spec := config.ModelSpec{Provider: "gateway", Model: "m", Pricing: tc.pricing}
			router, err := llm.NewRouter(map[string]llm.Client{"gateway": client}, config.ModelsConfig{Main: spec})
			if err != nil {
				t.Fatal(err)
			}
			if tc.capUSD > 0 {
				if err := router.SetSpendCap(tc.capUSD); err != nil {
					t.Fatal(err)
				}
			}
			c, active, err := router.Main()
			if err != nil {
				t.Fatal(err)
			}
			req := llm.ChatRequest{Model: active.Model, Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}
			resp, err := c.StreamChat(context.Background(), req, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Usage.HasReportedCost != tc.wantReported {
				t.Errorf("HasReportedCost = %v, want %v", resp.Usage.HasReportedCost, tc.wantReported)
			}
			router.RecordUsage(active, resp.Usage)
			if got := router.Summary().TotalCostUSD; math.Abs(got-tc.wantCost) > 1e-9 {
				t.Errorf("TotalCostUSD = $%.6f, want $%.6f", got, tc.wantCost)
			}
			if tc.wantCapHit {
				if _, err := c.StreamChat(context.Background(), req, nil); !errors.Is(err, llm.ErrSpendCap) {
					t.Errorf("second request err = %v, want ErrSpendCap", err)
				}
			}
		})
	}
}
