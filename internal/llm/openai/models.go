package openai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

const (
	minContextWindow = 1_000
	maxContextWindow = 100_000_000
	// A rate above this per 1M tokens is a misread unit, not a real price.
	maxPricePer1M = 10_000
)

// ListModels asks the provider for its models, and reads what it says of them as its catalog
// does. What does not parse to a sane value is dropped.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	return c.ListModelsFor(ctx, "chat-completions")
}

// ListModelsFor is ListModels for a client that talks to the provider by protocol.
func (c *Client) ListModelsFor(ctx context.Context, protocol string) ([]llm.ModelInfo, error) {
	if c.isAzure() {
		return nil, errors.New("deployments are not listed by Azure; the model is the name of yours")
	}
	cat := catalogOf(c.endpoint.BaseURL)
	entries, err := c.entriesOf(ctx, cat)
	if err != nil {
		return nil, err
	}
	models := cat.models(entries, asking{protocol: protocol, now: time.Now()})
	if c.isDeepSeek() {
		for i := range models {
			addKnown(&models[i])
		}
	}
	return models, nil
}

// entriesOf asks for the list where its catalog says, and where every provider has one when there is
// none.
func (c *Client) entriesOf(ctx context.Context, cat catalog) (entries []entry, err error) {
	if cat.gather != nil {
		if entries, err = cat.gather(ctx, c); err == nil {
			return entries, nil
		}
	}
	for _, address := range cat.addresses(c.endpoint.BaseURL) {
		var data []byte
		if data, err = c.endpoint.ListModels(ctx, address, c.header()); err == nil {
			return parseList(data)
		}
		if _, answered := errors.AsType[stream.GetStatusError](err); !answered {
			break
		}
	}
	return nil, err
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

// parseList reads {"data": [{"id": ...}, ...]} as OpenAI has it, and the same under another name or
// without one.
func parseList(data []byte) ([]entry, error) {
	var list struct {
		Data   []entry `json:"data"`
		Models []entry `json:"models"`
	}
	target := any(&list)
	if strings.HasPrefix(strings.TrimSpace(string(data[:min(len(data), 64)])), "[") {
		target = &list.Data
	}
	if err := json.Unmarshal(data, target); err != nil {
		return nil, fmt.Errorf("GET /models: not a model list: %w", err)
	}
	return append(list.Data, list.Models...), nil
}

// models reads what each entry says.
func (c catalog) models(entries []entry, asked asking) []llm.ModelInfo {
	seen := map[string]bool{}
	out := make([]llm.ModelInfo, 0, len(entries))
	for _, m := range entries {
		info := llm.ModelInfo{ID: cmp.Or(m.text("id"), m.text("key"))}
		if config.CheckModelName(info.ID) != nil || seen[strings.ToLower(info.ID)] || !c.read(m, &info, asked) {
			continue
		}
		seen[strings.ToLower(info.ID)] = true
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b llm.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return out
}
