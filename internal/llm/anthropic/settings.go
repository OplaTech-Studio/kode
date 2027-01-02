package anthropic

import (
	"cmp"
	"regexp"
	"strconv"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// adaptiveRoom is what a model that decides itself how much to think gets on
// top of a limit for the answer, because its thinking counts too.
const adaptiveRoom = 16_000

// thinkingBudgets are the tokens for each effort of the models that think
// within a budget.
var thinkingBudgets = map[string]int{"minimal": 1024, "low": 4096, "medium": 10_000, "high": 24_000}

// modelVersion finds the version in the name of a model, such as
// claude-opus-5-6, claude-haiku-4-5-20251001 or, at a gateway,
// anthropic/claude-opus-4.8. The date of claude-opus-4-20250514 is not one.
var modelVersion = regexp.MustCompile(`claude-[a-z]+-(\d{1,2})(?:[-.](\d{1,2}))?(?:\D|$)`)

type wireThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

// ClaudeVersion returns 506 for Claude 5.6 and 0 for a name without a version.
func ClaudeVersion(model string) int {
	m := modelVersion.FindStringSubmatch(model)
	if m == nil {
		return 0
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2]) // none is 0
	return major*100 + minor
}

// settingsFor returns the settings that the model of req takes. The output
// limit is the most it can write, so that no long edit is cut short.
func settingsFor(req llm.ChatRequest) (maxTokens int, think *wireThinking, out *outputConfig) {
	version, effort := ClaudeVersion(req.Model), req.ReasoningEffort
	limit := 32_000 // Claude 4.1, and what models of other makers take
	switch {
	case version >= 406:
		limit = 128_000
	case version == 405:
		limit = 64_000
	}

	var config outputConfig
	room := 0
	switch {
	// From Claude 5 on models think unless told not to, which some refuse, and
	// show it only when asked. Before, an effort is what turns thinking on.
	case version >= 500, effort != "" && (version == 0 || version >= 406):
		think, room = &wireThinking{Type: "adaptive", Display: "summarized"}, adaptiveRoom
		config.Effort = effort
		if effort == "minimal" {
			config.Effort = "low"
		}
		if effort == "xhigh" && version > 0 && version < 407 {
			config.Effort = "high"
		}
	case effort != "":
		room = cmp.Or(thinkingBudgets[effort], thinkingBudgets["high"])
		think = &wireThinking{Type: "enabled", BudgetTokens: room}
	}
	if len(req.ResponseSchema) > 0 {
		config.Format = &outputFormat{Type: "json_schema", Schema: CloseObjects(req.ResponseSchema)}
	}
	if config != (outputConfig{}) {
		out = &config
	}
	if req.MaxTokens > 0 {
		limit = min(limit, req.MaxTokens+room)
	}
	return limit, think, out
}
