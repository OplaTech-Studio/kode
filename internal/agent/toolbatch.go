package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// toolBatch holds the calls of one step and what answering them leaves behind;
// every slice is indexed by the call's slot in the step.
type toolBatch struct {
	calls         []llm.ToolCall
	results       []llm.Message
	risks         []ToolRisk
	events        []ToolEvent
	answered      []bool // answered without running: bad arguments or over a cap
	hooks         TurnHooks
	subagentsLeft *int
	subagentsRun  int
	ended         bool              // a call was not approved: the batch ends at it
	outcome       batchContinuation // how the batch ends when it does
}

func newToolBatch(calls []llm.ToolCall, subagentsLeft *int, hooks TurnHooks) *toolBatch {
	n := len(calls)
	return &toolBatch{
		calls:         calls,
		results:       make([]llm.Message, n),
		risks:         make([]ToolRisk, n),
		events:        make([]ToolEvent, n),
		answered:      make([]bool, n),
		hooks:         hooks,
		subagentsLeft: subagentsLeft,
	}
}

// screenBatch classifies every call of the step and answers the ones that never
// run: arguments that are not a JSON object, and sub-agents over a cap.
func (l *Loop) screenBatch(step int, calls []llm.ToolCall, subagentsLeft *int, hooks TurnHooks) *toolBatch {
	b := newToolBatch(calls, subagentsLeft, hooks)
	for i, tc := range calls {
		r, sum := l.executor.Risk(tc.Name, json.RawMessage(tc.Arguments))
		b.risks[i] = r
		b.events[i] = ToolEvent{
			AgentName: l.agentName, ToolName: tc.Name, Summary: sum, CallID: tc.ID, Arguments: tc.Arguments,
			Step: step, Index: i, Count: len(calls),
		}
		b.screen(i, r)
	}
	return b
}

// screen answers call i when it must not run, and takes the sub-agent slot of
// one that may.
func (b *toolBatch) screen(i int, risk ToolRisk) {
	tc := b.calls[i]
	if !llm.ValidToolArguments(tc.Arguments) {
		b.answer(i, InvalidToolArguments(tc.Name, errTruncatedArguments))
		return
	}
	if !isSubagentCall(tc.Name, risk) {
		return
	}
	if b.subagentsRun >= maxSubagentCallsPerStep || *b.subagentsLeft <= 0 {
		b.answer(i, ToolResult{
			Content: fmt.Sprintf("%s was not run: sub-agent calls are capped at %d per step and %d per turn; "+
				"do the remaining work directly or in fewer calls", tc.Name, maxSubagentCallsPerStep, maxSubagentCallsPerTurn),
			IsError: true,
		})
		return
	}
	b.subagentsRun++
	*b.subagentsLeft--
}

// answer records res for call i without running it; the hooks see it as started
// and done, as they would a call that ran.
func (b *toolBatch) answer(i int, res ToolResult) {
	b.answered[i] = true
	b.results[i] = toolMessage(b.calls[i].ID, res)
	if b.hooks.OnToolStart != nil {
		b.hooks.OnToolStart(b.events[i])
	}
	if b.hooks.OnToolDone != nil {
		b.hooks.OnToolDone(b.events[i], res)
	}
}

// fillInterrupted gives a result to every call that has none yet.
func (b *toolBatch) fillInterrupted() {
	for k := range b.results {
		if b.results[k].Role == "" {
			b.results[k] = toolMessage(b.calls[k].ID, ToolResult{Content: interruptedToolResult, IsError: true})
		}
	}
}

// endOnRejection answers every call from slot from on as skipped and ends the
// batch there: no feedback from the user ends the turn too.
func (b *toolBatch) endOnRejection(from int, noFeedback bool) {
	for k := from; k < len(b.calls); k++ {
		b.results[k] = toolMessage(b.calls[k].ID, ToolResult{Content: skippedAfterRejection, IsError: true})
	}
	b.ended = true
	if noFeedback {
		b.outcome = batchStopWithoutFeedback
	}
}

// runBatch answers the calls of b in call order, up to the one a rejection ends
// the batch at.
func (l *Loop) runBatch(ctx context.Context, b *toolBatch) (batchContinuation, error) {
	for i := 0; i < len(b.calls) && !b.ended; {
		if b.answered[i] {
			i++
			continue
		}
		if err := ctx.Err(); err != nil {
			return batchContinue, err
		}
		next, err := l.runCallsFrom(ctx, b, i)
		if err != nil {
			return batchContinue, err
		}
		i = next
	}
	return b.outcome, nil
}

// runCallsFrom runs what starts at slot i: a slice of read-only calls or
// sub-agents at the same time, a single edit or shell command on its own. It
// reports the slot to go on from.
func (l *Loop) runCallsFrom(ctx context.Context, b *toolBatch, i int) (int, error) {
	risk := b.risks[i]
	if risk != ToolRiskReadOnly && risk != ToolRiskSubagent {
		return l.runSequentialCall(ctx, b, i)
	}
	return l.runParallelCalls(ctx, b, i, risk)
}

// runParallelCalls runs the longest stretch of calls from slot i on that share
// risk at the same time.
func (l *Loop) runParallelCalls(ctx context.Context, b *toolBatch, i int, risk ToolRisk) (int, error) {
	end := b.parallelEnd(i)
	slice := parallelSlice{calls: b.calls, events: b.events, results: b.results, start: i, end: end}
	rejected, stop, err := l.runParallelSlice(ctx, slice, parallelLimit(risk), b.hooks)
	if err != nil {
		return end, err
	}
	if rejected {
		b.endOnRejection(end, stop)
	}
	return end, nil
}

// runSequentialCall runs call i alone, as direct file edits and shell commands
// do.
func (l *Loop) runSequentialCall(ctx context.Context, b *toolBatch, i int) (int, error) {
	res, err := l.runTool(ctx, b.calls[i], b.events[i], b.hooks)
	if err == nil || res.Content != "" { // a sub-agent that is stopped says what there is of its work
		b.results[i] = toolMessage(b.calls[i].ID, res)
	}
	if err != nil {
		return i, err
	}
	if res.UserRejected {
		b.endOnRejection(i+1, strings.TrimSpace(res.Feedback) == "")
	}
	return i + 1, nil
}

// parallelEnd is the slot one past the longest stretch of calls from i on that
// share their risk and have not been answered yet.
func (b *toolBatch) parallelEnd(i int) int {
	risk := b.risks[i]
	j := i + 1
	for j < len(b.calls) && b.risks[j] == risk && !b.answered[j] {
		j++
	}
	return j
}

// parallelLimit is how many calls of risk may run at the same time.
func parallelLimit(risk ToolRisk) int {
	if risk == ToolRiskSubagent {
		return maxParallelSubagentCalls
	}
	return min(maxParallelReadOnlyCalls, max(2, runtime.GOMAXPROCS(0)*2))
}
