package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// maxModelPages is far more than there are, with up to 1000 models on each.
const maxModelPages = 10

type support struct {
	Supported bool `json:"supported"`
}

type wireModel struct {
	ID             string `json:"id"`
	MaxInputTokens int    `json:"max_input_tokens"`
	Capabilities   struct {
		ImageInput *support `json:"image_input"`
		Effort     struct {
			Low    support `json:"low"`
			Medium support `json:"medium"`
			High   support `json:"high"`
			XHigh  support `json:"xhigh"`
			Max    support `json:"max"`
		} `json:"effort"`
		Thinking struct {
			Types struct {
				Enabled support `json:"enabled"`
			} `json:"types"`
		} `json:"thinking"`
	} `json:"capabilities"`
}

// ListModels asks GET /v1/models for all models that the key may use.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	var out []llm.ModelInfo
	query := url.Values{"limit": {"1000"}}
	for range maxModelPages {
		data, err := c.endpoint.ListModels(ctx, c.endpoint.BaseURL+"/v1/models?"+query.Encode(), c.header())
		if err != nil {
			return nil, err
		}
		var page struct {
			Data    []wireModel `json:"data"`
			HasMore bool        `json:"has_more"`
			LastID  string      `json:"last_id"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("GET /models: not a model list: %w", err)
		}
		for _, m := range page.Data {
			if config.CheckModelName(m.ID) == nil && !slices.ContainsFunc(out, func(o llm.ModelInfo) bool { return o.ID == m.ID }) {
				out = append(out, m.info())
			}
		}
		if !page.HasMore || page.LastID == "" {
			slices.SortFunc(out, func(a, b llm.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
			return out, nil
		}
		query.Set("after_id", page.LastID)
	}
	return nil, errors.New("GET /models: a list that never ends")
}

func (m wireModel) info() llm.ModelInfo {
	info := llm.ModelInfo{ID: m.ID, ContextWindow: max(0, m.MaxInputTokens)}
	if image := m.Capabilities.ImageInput; image != nil {
		info.Vision, info.VisionKnown = image.Supported, true
	}
	effort := m.Capabilities.Effort
	budget := m.Capabilities.Thinking.Types.Enabled.Supported // an effort sets it
	for _, level := range []struct {
		name string
		support
		budget bool
	}{{"low", effort.Low, budget}, {"medium", effort.Medium, budget}, {"high", effort.High, budget}, {"xhigh", effort.XHigh, false}, {"max", effort.Max, false}} {
		if level.Supported || level.budget {
			info.Efforts = append(info.Efforts, level.name)
		}
	}
	return info
}
