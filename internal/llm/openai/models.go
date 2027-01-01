package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	minContextWindow = 1_000
	maxContextWindow = 100_000_000
	// A rate above this per 1M tokens is a misread unit, not a real price.
	maxPricePer1M = 10_000
)

// ListModels asks GET {base_url}/models for the provider's models. Metadata the
// provider adds (context length, prices, image input) is used only when it
// parses to a sane value.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	if c.isAzure() {
		return nil, errors.New("deployments are not listed by Azure; the model is the name of yours")
	}
	data, err := c.endpoint.ListModels(ctx, listAddress(c.endpoint.BaseURL), c.header())
	if err != nil {
		return nil, err
	}
	models, err := parseModelList(data)
	if c.isDeepSeek() {
		for i := range models {
			addKnown(&models[i])
		}
	}
	return models, err
}

// listAddress is where a provider lists its models. NanoGPT gives only their names unless it
// is asked for more, and kode then held models that see images for blind.
func listAddress(baseURL string) string {
	address := baseURL + "/models"
	if u, err := url.Parse(baseURL); err == nil && (u.Hostname() == "nano-gpt.com" || strings.HasSuffix(u.Hostname(), ".nano-gpt.com")) {
		address += "?detailed=true"
	}
	return address
}

// addKnown adds what DeepSeek does not say of its models.
func addKnown(info *llm.ModelInfo) {
	known, ok := config.DeepSeekModel(info.ID)
	if !ok {
		return
	}
	info.ContextWindow, info.Efforts = known.ContextWindow, known.Efforts
	info.Pricing, info.HasPricing = known.Pricing, true
	info.Vision, info.VisionKnown = known.Vision, true
}

// parseModelList reads an OpenAI-style {"data": [{"id": ...}, ...]} list.
// Providers name the extra fields differently, so each is looked up under
// the names known to be in use and dropped when it does not parse.
func parseModelList(data []byte) ([]llm.ModelInfo, error) {
	var list struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("GET /models: not a model list: %w", err)
	}
	seen := map[string]bool{}
	out := make([]llm.ModelInfo, 0, len(list.Data))
	for _, m := range list.Data {
		var id string
		if json.Unmarshal(m["id"], &id) != nil || config.CheckModelName(id) != nil || seen[strings.ToLower(id)] {
			continue
		}
		seen[strings.ToLower(id)] = true
		info := llm.ModelInfo{ID: id, ContextWindow: contextWindowOf(m)}
		info.Pricing, info.HasPricing = pricingOf(m["pricing"])
		info.Vision, info.VisionKnown = visionOf(m["architecture"])
		info.Efforts = effortsOf(m["reasoning_efforts"], m["supported_parameters"])
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b llm.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func contextWindowOf(m map[string]json.RawMessage) int {
	raws := []json.RawMessage{m["context_length"], m["context_window"], m["max_context_length"], m["max_model_len"]}
	var top struct {
		ContextLength json.RawMessage `json:"context_length"`
	}
	if json.Unmarshal(m["top_provider"], &top) == nil {
		raws = append(raws, top.ContextLength)
	}
	for _, raw := range raws {
		if v, ok := number(raw); ok && v >= minContextWindow && v <= maxContextWindow {
			return int(v)
		}
	}
	return 0
}

// pricingOf reads prompt/completion (or input/output) rates. OpenRouter gives
// USD per token as strings ("0.000003"); others give USD per 1M tokens. A
// rate below 0.001 can only be per token, so it is scaled to per 1M.
func pricingOf(raw json.RawMessage) (config.ModelPricing, bool) {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return config.ModelPricing{}, false
	}
	rate := func(names ...string) (float64, bool) {
		for _, n := range names {
			if v, ok := number(p[n]); ok && v >= 0 {
				if v < 0.001 {
					v *= 1_000_000
				}
				v = math.Round(v*10_000) / 10_000
				if v <= maxPricePer1M {
					return v, true
				}
			}
		}
		return 0, false
	}
	in, okIn := rate("prompt", "input")
	outRate, okOut := rate("completion", "output")
	if !okIn || !okOut || (in == 0 && outRate == 0) {
		// A free or unpriced model: /cost cannot say anything true about it.
		return config.ModelPricing{}, false
	}
	cached, ok := rate("input_cache_read", "cached_input", "cache_read")
	if v, known := number(p["cacheReadInputPer1kTokens"]); !ok && known && v >= 0 && v*1000 <= maxPricePer1M { // NanoGPT
		cached = math.Round(v*1000*10_000) / 10_000
	}
	return config.ModelPricing{InputPer1M: in, CachedPer1M: cached, OutputPer1M: outRate}, true
}

// visionOf reads architecture.input_modalities (OpenRouter).
func visionOf(raw json.RawMessage) (vision, known bool) {
	var arch struct {
		InputModalities []string `json:"input_modalities"`
	}
	if json.Unmarshal(raw, &arch) != nil || len(arch.InputModalities) == 0 {
		return false, false
	}
	return slices.Contains(arch.InputModalities, "image"), true
}

// effortsOf offers the reasoning levels that the provider names for the model, or the common
// ones when it only says that the model takes the reasoning_effort parameter.
func effortsOf(named, parameters json.RawMessage) []string {
	var levels, params []string
	if json.Unmarshal(named, &levels) == nil {
		if levels = slices.DeleteFunc(levels, func(l string) bool { return !slices.Contains(config.ReasoningEfforts, l) }); len(levels) > 0 {
			return levels
		}
	}
	if json.Unmarshal(parameters, &params) != nil || !slices.Contains(params, "reasoning_effort") {
		return nil
	}
	return []string{"minimal", "low", "medium", "high"}
}

// number reads a JSON number or a numeric string; NaN and infinities are not numbers.
func number(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var v float64
	if json.Unmarshal(raw, &v) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, false
		}
		var err error
		if v, err = strconv.ParseFloat(strings.TrimSpace(s), 64); err != nil {
			return 0, false
		}
	}
	return v, !math.IsNaN(v) && !math.IsInf(v, 0)
}
