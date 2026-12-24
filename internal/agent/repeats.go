package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	// repeatsNoted is how many equal steps in a row the model is told about,
	// and repeatsStopped how many end the turn.
	repeatsNoted   = 3
	repeatsStopped = 10

	repeatedStepsNote = "[stopped: the same tool call gave the same result 10 times in a row]"
)

// repeatedSteps counts steps in a row that made the same calls and got the same
// results: such a turn goes nowhere and is paid for all the same.
type repeatedSteps struct {
	last  string
	count int
}

// mayWait reports whether a call that keeps giving the same result can still be
// getting somewhere: a check on something that runs elsewhere.
func mayWait(c llm.ToolCall) bool {
	return c.Name == "bash" || c.Name == "bash_output" || c.Name == "web_fetch" || strings.HasPrefix(c.Name, "mcp__")
}

// actsOnScreen reports whether a call changes what its result does not show.
func actsOnScreen(c llm.ToolCall) bool {
	return strings.HasPrefix(c.Name, "browser_") || strings.HasPrefix(c.Name, "debug_")
}

// add takes a finished step and returns a note for the model, or "", and
// whether the turn goes on.
func (r *repeatedSteps) add(calls []llm.ToolCall, results []llm.Message) (note string, next batchContinuation) {
	var step strings.Builder
	for i, c := range calls {
		_, _ = fmt.Fprintf(&step, "%q %q %q\n", c.Name, c.Arguments, results[i].Content)
	}
	if step.String() != r.last {
		r.last, r.count = step.String(), 0
	}
	r.count++
	if r.count < repeatsNoted || slices.ContainsFunc(calls, actsOnScreen) {
		return "", batchContinue
	}
	if r.count >= repeatsStopped && !slices.ContainsFunc(calls, mayWait) {
		next = batchRepeated
	}
	return fmt.Sprintf("\n\n[kode: this call gave the same result %d times in a row. If you are waiting for something, wait longer before the next check. Otherwise do something else, or say what is missing.]", r.count), next
}
