package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestAModelThatSendsOneCallAtATimeIsTold(t *testing.T) {
	t.Parallel()
	read := llm.ToolCall{Name: "read_file", Arguments: `{"path":"a.go"}`}
	bash := func(command string) llm.ToolCall {
		return llm.ToolCall{Name: "bash", Arguments: fmt.Sprintf(`{"command":%q}`, command)}
	}
	var lone loneSteps
	told := func(calls ...llm.ToolCall) bool {
		return strings.Contains(lone.add(calls), "together in one step")
	}
	for step := 1; step <= 12; step++ {
		if got, want := told(read), step == 3 || step == 11; got != want {
			t.Errorf("step %d: told %v", step, got)
		}
	}
	// A step with company, or one that waits for a result, begins the count again.
	for _, calls := range [][]llm.ToolCall{{read, read}, {bash("go test ./...")}, {{Name: "bash", Arguments: `{`}}, {{Name: "todo_write"}}} {
		if told(calls...) || told(read) || told(read) || !told(bash("cd /x && grep -n a b.go")) {
			t.Errorf("after %v", calls)
		}
	}
}
