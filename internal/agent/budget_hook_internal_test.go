package agent

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

type vetoCompaction struct{ LifecycleHooks }

func (vetoCompaction) PreCompact(context.Context, string) (HookDecision, error) {
	return HookDecision{Blocked: true, Reason: "save the plan first"}, nil
}

// A provider caches what it was sent. Only the newest message was in no request.
func TestAHookThatStopsCompactionChangesNothingThatWasSent(t *testing.T) {
	t.Parallel()
	history := []llm.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("an old and long story ", 400)},
		{Role: llm.RoleAssistant, Content: strings.Repeat("and a long answer ", 400)},
		{Role: llm.RoleUser, Content: "go on"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: "{}"}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "what it read"},
	}
	window := llm.EstimateMessagesTokens(history) * 100 / 90
	out, _, err := NewBudgetTracker().MaybeMaintain(t.Context(), PrefixSnapshot{}, history, window, Compaction{Provider: struct{ CompactionModelProvider }{}, Hooks: vetoCompaction{}})
	if err != nil {
		t.Fatal(err)
	}
	last := len(history) - 1
	if len(out) != len(history) || !reflect.DeepEqual(out[:last], history[:last]) {
		t.Errorf("the messages that were sent have changed: %+v", out)
	}
	if got := out[last].Content; !strings.HasPrefix(got, "what it read") || !strings.Contains(got, "save the plan first") {
		t.Errorf("the reason of the hook is not told: %q", got)
	}
}
