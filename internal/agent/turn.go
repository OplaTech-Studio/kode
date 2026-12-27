package agent

import (
	"context"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// turnRun is one turn in flight: the history grows by whole steps (an assistant
// message with all of its tool results), so it is valid to commit at any return.
type turnRun struct {
	l              *Loop
	ctx            context.Context
	hooks          TurnHooks
	spend          *turnSpend
	prefix         PrefixSnapshot
	out            TurnOutcome
	history        []llm.Message
	whole          []llm.Message // history without the step under way, whose results may say that it was cut off
	subagentsLeft  int
	stopBlocks     int
	stopHookActive bool
	said           string // what has come of the answer under way
}

// listen keeps what the model says, for a turn that is stopped in the middle of it.
func (r *turnRun) listen() {
	if show := r.hooks.OnStreamDelta; show != nil {
		r.hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
			r.said += ev.TextDelta
			return show(ev)
		}
	}
}

// recallMemory adds what memory recalls about the prompt to the history.
func (r *turnRun) recallMemory(prompt string) error {
	recalled, err := r.l.recallMemory(r.ctx, r.prefix, prompt, r.history, r.hooks)
	if err != nil {
		return err
	}
	r.history = append(r.history, recalled...)
	r.whole = r.history
	return nil
}

// steps asks the model until the turn ends. The final step always returns:
// hasTools is false once step reaches maxSteps.
func (r *turnRun) steps() (TurnOutcome, error) {
	r.listen()
	for step := 1; ; step++ {
		r.out.Steps = step
		if err := r.ctx.Err(); err != nil {
			return r.fail(err)
		}
		if r.beforeStep() {
			return r.out, nil
		}
		finished, err := r.step(step)
		if err != nil {
			return r.fail(err)
		}
		if finished {
			return r.out, nil
		}
	}
}

// beforeStep gives the caller the history so far before the model is asked, and
// reports whether it took the turn over.
func (r *turnRun) beforeStep() bool {
	if r.hooks.BeforeStep == nil {
		return false
	}
	r.l.session.setHistory(r.history)
	if !r.hooks.BeforeStep() {
		return false
	}
	r.out.HandedOver = true
	return true
}

// step asks the model once, and either ends the turn on its answer or runs the
// tool calls the answer asked for. finished reports that the turn ended.
func (r *turnRun) step(step int) (finished bool, err error) {
	resp, spec, history, err := r.l.ask(r.ctx, step, r.prefix, r.history, r.hooks)
	r.history = history
	r.out.ContextWindow = r.l.window(spec)
	if err != nil {
		return false, err
	}
	r.said = "" // it is in resp

	r.l.count(resp, spec, r.spend, &r.out, r.hooks)

	hasTools := r.l.runsCalls(resp, step, r.spend)
	if r.hooks.OnStepComplete != nil {
		if cErr := r.hooks.OnStepComplete(step, hasTools); cErr != nil {
			return false, cErr
		}
	}

	if resp.HasUsage {
		sent := resp.Usage // most providers do not get the thoughts back
		sent.OutputTokens = min(sent.OutputTokens, EstimateMessagesTokens([]llm.Message{resp.Message}))
		r.l.session.budget.RecordTurnUsage(len(r.history)+1, sent, true)
	}

	if !hasTools {
		return r.endAnswer(step, resp)
	}
	return r.runTools(step, resp, spec)
}

// endAnswer closes the turn on a reply whose tool calls do not run, unless a
// Stop hook blocks the stop and sends the model back with its feedback.
func (r *turnRun) endAnswer(step int, resp llm.ChatResponse) (finished bool, err error) {
	notice := r.l.cutShortNote(resp, r.spend)
	finalMsg := withoutCalls(resp.Message, notice)
	if notice == "" && r.l.lifecycle != nil {
		stopDec, stopErr := r.l.askStopHooks(r.ctx, r.stopHookActive, finalMsg.Content)
		if stopErr != nil {
			return false, stopErr
		}
		if stopDec.Blocked && r.stopBlocks < maxStopHookBlocksPerTurn && step < r.l.maxSteps {
			r.stopBlocks++
			r.stopHookActive = true
			feedback := stopFeedbackHeader + stopDec.Reason
			r.history = append(r.history, finalMsg, llm.Message{Role: llm.RoleUser, Content: feedback})
			r.whole = r.history
			return false, nil
		}
		if stopDec.Blocked {
			notice = "[ended although a Stop hook objects: " + stopDec.Reason + "]"
		}
	}
	if notice == "" && strings.TrimSpace(finalMsg.Content) == "" {
		notice, finalMsg.Content, finalMsg.State = emptyReplyNote, emptyReplyNote, nil
	}
	r.finish(finalMsg, notice, nil)
	return true, nil
}

// runTools runs the tool calls of one step, adds the step to the history and
// reports whether the turn ends there.
func (r *turnRun) runTools(step int, resp llm.ChatResponse, spec config.ModelSpec) (finished bool, err error) {
	assistantMsg := cloneMessage(resp.Message)
	toolMsgs, action, batchErr := r.l.executeToolBatch(r.ctx, step, directCalls(r.prefix.Tools, assistantMsg.ToolCalls), &r.subagentsLeft, r.hooks)
	toolImages := takeImages(toolMsgs)
	r.history = append(r.history, assistantMsg)
	r.history = append(r.history, toolMsgs...)
	if r.hooks.goesOn(r.ctx) {
		r.handOver()
		return true, nil
	}
	if batchErr != nil {
		return false, batchErr
	}
	if action == batchContinue { // after the appends: the provider's token count includes the reply
		note, stuck := r.spend.repeated.add(assistantMsg.ToolCalls, toolMsgs)
		r.history[len(r.history)-1].Content += note + r.spend.alone.add(assistantMsg.ToolCalls) + r.l.stepNote(step, r.spend.sent, r.l.session.budget.UsageRatio(r.prefix, r.history, r.l.window(spec)))
		action = stuck
	}
	if note := action.endNote(); note != "" {
		r.out.StoppedByUser = action == batchStopWithoutFeedback
		r.finish(llm.Message{Role: llm.RoleAssistant, Content: note}, note, nil)
		return true, nil
	}
	r.betweenSteps(toolImages, spec)
	return false, nil
}

// betweenSteps adds the user message that follows the tool results of the step,
// unless ctx is over: the step under way is then not whole and is done anew.
func (r *turnRun) betweenSteps(toolImages []llm.Image, spec config.ModelSpec) {
	if r.ctx.Err() != nil {
		return
	}
	if msg, ok := messageBetweenSteps(r.hooks.userMessages(), toolImages, spec); ok {
		r.history = append(r.history, msg)
		if len(msg.Images) > 0 {
			r.l.forgetOldImages(r.history)
		}
	}
	r.whole = r.history
}

// finish commits msg as the last message of the turn, records how the turn
// ended, and tells the lifecycle hooks of a turn that ended without err.
func (r *turnRun) finish(msg llm.Message, notice string, err error) {
	r.history = append(r.history, msg)
	r.l.session.setHistory(r.history)
	r.out.FinalMessage = msg
	r.out.Notice = notice
	r.out.Incomplete = notice != ""
	if !r.l.isSubagent && r.l.lifecycle != nil && err == nil && r.ctx.Err() == nil {
		_ = r.l.lifecycle.Notify(r.ctx, "turn_finished", turnFinishedNotificationMessage(notice, r.out.StoppedByUser))
	}
}

// fail ends the turn with err as interrupted, unless somebody goes on with it.
func (r *turnRun) fail(err error) (TurnOutcome, error) {
	if r.hooks.goesOn(r.ctx) {
		r.handOver()
		return r.out, nil
	}
	r.finish(llm.Message{Role: llm.RoleAssistant, Content: strings.TrimLeft(strings.TrimSpace(r.said)+"\n\n"+interruptedNote, "\n")}, interruptedNote, err)
	return r.out, err
}

// handOver gives the turn up after its last whole step: the step under way is
// done anew by whoever goes on with it.
func (r *turnRun) handOver() {
	r.l.session.setHistory(r.whole)
	r.out.HandedOver = true
}
