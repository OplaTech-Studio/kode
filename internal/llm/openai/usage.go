package openai

import "github.com/OplaTech-Studio/kode/internal/llm"

type wireUsage struct {
	PromptTokens     int      `json:"prompt_tokens"`
	CompletionTokens int      `json:"completion_tokens"`
	TotalTokens      int      `json:"total_tokens"`
	PromptCacheHit   int      `json:"prompt_cache_hit_tokens"`
	CacheReadInput   int      `json:"cache_read_input_tokens"`
	CacheWriteInput  int      `json:"cache_creation_input_tokens"`
	CachedTokens     int      `json:"cached_tokens"`
	Cost             *float64 `json:"cost"`
	IsBYOK           bool     `json:"is_byok"`
	CostDetails      struct {
		UpstreamInferenceCost *float64 `json:"upstream_inference_cost"`
	} `json:"cost_details"`
	PromptTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func normalizeWireUsage(u wireUsage) llm.TokenUsage {
	in := max(0, u.PromptTokens)
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = max(u.PromptCacheHit, u.CacheReadInput, u.CachedTokens)
	}
	cached = min(max(0, cached), in)

	out := llm.TokenUsage{
		InputTokens:       in,
		CachedInputTokens: cached,
		CacheWriteTokens:  min(max(0, u.PromptTokensDetails.CacheWriteTokens, u.CacheWriteInput), in-cached),
		OutputTokens:      max(0, llm.WholeOutput(u.PromptTokens, u.CompletionTokens, u.CompletionTokensDetails.ReasoningTokens, u.TotalTokens)),
	}
	if u.IsBYOK {
		if up := u.CostDetails.UpstreamInferenceCost; up != nil && *up >= 0 {
			cost := *up
			if u.Cost != nil && *u.Cost > 0 {
				cost += *u.Cost
			}
			out.ReportedCostUSD = cost
			out.HasReportedCost = true
		}
	} else if u.Cost != nil && *u.Cost >= 0 {
		out.ReportedCostUSD = *u.Cost
		out.HasReportedCost = true
	}
	return out
}
