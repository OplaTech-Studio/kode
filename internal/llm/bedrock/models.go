package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// claudeMaxTokens is within what every Claude since 4 can write. Bedrock's
	// own default is low for many models, and what a request allows counts
	// against the quota from its start, so the most is no good choice either.
	claudeMaxTokens = 32_000
	// reasoningRoom is added to a limit: reasoning counts as output, and would
	// leave a short answer cut off.
	reasoningRoom = 16_000
)

var claudeID = regexp.MustCompile(`anthropic\.claude-[a-z]+-(\d{1,2})(?:-(\d{1,2}))?(?:\D|$)`)

func isClaude(model string) bool { return strings.Contains(model, "anthropic.claude") }

// claudeVersion returns 506 for Claude Opus 5.6, 400 for Claude Sonnet 4, and 0
// for Claude 3, whose IDs are built in another way, and for other models.
func claudeVersion(model string) int {
	m := claudeID.FindStringSubmatch(model)
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2]) // none is 0
	return major*100 + minor
}

// settings returns the limits of the answer, and how the family of the model
// takes a reasoning effort. One whose documentation names no field for it in
// ConverseStream gets none.
func settings(req llm.ChatRequest) (inferenceConfig, map[string]any) {
	limits := inferenceConfig{MaxTokens: req.MaxTokens, Temperature: req.Temperature}
	model, effort := req.Model, req.ReasoningEffort
	if effort == "minimal" { // known to none of them
		effort = "low"
	}
	if version := claudeVersion(model); version >= 400 {
		return claudeSettings(version, limits, effort)
	}
	switch {
	case effort == "":
	case strings.Contains(model, "amazon.nova-2-"):
		if effort == "high" { // refuses limits
			limits = inferenceConfig{}
		} else if limits.MaxTokens > 0 {
			limits.MaxTokens += reasoningRoom
		}
		return limits, map[string]any{"reasoningConfig": map[string]string{"type": "enabled", "maxReasoningEffort": effort}}
	case strings.Contains(model, "zai.glm-5.4") && effort == "medium": // it has low, high and max
		return limits, map[string]any{"reasoning_effort": "high"}
	case strings.Contains(model, "zai.glm-5."), strings.Contains(model, "openai.gpt-oss-"):
		return limits, map[string]any{"reasoning_effort": effort}
	}
	return limits, nil
}

// claudeSettings follows
// https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-adaptive-thinking.html.
// Claude 5 always thinks, and shows it only when asked to.
func claudeSettings(version int, limits inferenceConfig, effort string) (inferenceConfig, map[string]any) {
	if version < 406 {
		effort = ""
	}
	thinks := effort != "" || version >= 500
	if thinks || version >= 407 {
		limits.Temperature = nil
	}
	if limits.MaxTokens == 0 {
		limits.MaxTokens = claudeMaxTokens
	} else if thinks {
		limits.MaxTokens += reasoningRoom
	}
	if !thinks {
		return limits, nil
	}
	extra := map[string]any{"thinking": map[string]string{"type": "adaptive", "display": "summarized"}}
	if effort != "" {
		extra["output_config"] = map[string]string{"effort": effort}
	}
	return limits, extra
}

// cachePlaces returns where a model takes cache points:
// https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html. A
// request with one in another place is refused. The ID of an application
// inference profile does not say which model is behind it, so the user's
// cache_mode decides.
func cachePlaces(model string) (tools, system, messages bool) {
	switch {
	case isClaude(model), strings.Contains(model, ":application-inference-profile/"):
		return true, true, true
	case strings.Contains(model, "amazon.nova"):
		return false, true, true
	case strings.Contains(model, "amazon.ergo"):
		return true, true, false
	}
	return false, false, false
}

// ListModels lists the models that answer in a stream of text, by the ID to call
// them with: their own, or that of an inference profile, which most newer models
// need.
func (c *Client) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	var models struct {
		Summaries []struct {
			ID              string   `json:"modelId"`
			Input           []string `json:"inputModalities"`
			InferenceTypes  []string `json:"inferenceTypesSupported"`
			StreamsResponse bool     `json:"responseStreamingSupported"`
		} `json:"modelSummaries"`
	}
	if err := c.list(ctx, "/foundation-models?byOutputModality=TEXT", &models); err != nil {
		return nil, err
	}
	var profiles struct {
		Summaries []struct {
			ID     string `json:"inferenceProfileId"`
			Models []struct {
				ARN string `json:"modelArn"`
			} `json:"models"`
		} `json:"inferenceProfileSummaries"`
	}
	if err := c.list(ctx, "/inference-profiles?maxResults=1000", &profiles); err != nil {
		return nil, err
	}

	var infos []llm.ModelInfo
	vision := map[string]bool{}
	add := func(id string, vision bool) {
		info := llm.ModelInfo{ID: id, Vision: vision, VisionKnown: true}
		if _, extra := settings(llm.ChatRequest{Model: id, ReasoningEffort: "high"}); extra != nil {
			info.Efforts = config.ReasoningEfforts
		}
		infos = append(infos, info)
	}
	for _, m := range models.Summaries {
		if !m.StreamsResponse {
			continue
		}
		vision[m.ID] = slices.Contains(m.Input, "IMAGE")
		if slices.Contains(m.InferenceTypes, "ON_DEMAND") {
			add(m.ID, vision[m.ID])
		}
	}
	for _, p := range profiles.Summaries {
		if len(p.Models) == 0 {
			continue
		}
		_, base, _ := strings.Cut(p.Models[0].ARN, ":foundation-model/")
		if sees, ok := vision[base]; ok {
			add(p.ID, sees)
		}
	}
	return infos, nil
}

// list reads from the control plane, whose host is next to the one that serves
// the models.
func (c *Client) list(ctx context.Context, path string, out any) error {
	base := strings.Replace(c.endpoint.BaseURL, "://bedrock-runtime", "://bedrock", 1)
	if base == c.endpoint.BaseURL {
		return errors.New("only Amazon's own endpoint lists the models of Bedrock, not a base_url of your own")
	}
	if c.endpoint.APIKey.IsEmpty() {
		return c.explain(llm.ErrNoAPIKey)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, http.NoBody)
	if err != nil {
		return fmt.Errorf("build models request: %w", err)
	}
	req.Header.Set("Accept", jsonType)
	c.authorize(req, nil)
	data, err := c.endpoint.ListModels(ctx, req.URL.String(), req.Header)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}
