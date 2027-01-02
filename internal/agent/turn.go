package agent

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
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
	sentOn         int    // how often in a row the model was sent on after a reply that led nowhere
	begun          string // the text of replies that the next one goes on with

	spokeAt  int    // the step after which the user said something, 0 once the model was sent back
	sentBack bool   // the reply under way may be nothingMore, see sendBack
	held     string // what of that reply nobody has seen yet, as it may become that

	did        int             // tool calls, see minWork
	ran        map[string]bool // what bash has started, see shellCalls
	handedOver string          // the answer that named a command nobody had tried
	sentToTry  bool
}

// listen keeps what the model says, for a turn that is stopped in the middle of it. What came
// of an answer is lost when it is asked for again, of the same model or another one.
func (r *turnRun) listen() {
	show := r.hooks.OnStreamDelta
	if show == nil {
		return
	}
	r.hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		r.said += ev.TextDelta
		if r.sentBack {
			ev.TextDelta = r.hold(ev.TextDelta)
		}
		return show(ev)
	}
	if notice := llm.RetryNoticeFromContext(r.ctx); notice != nil {
		r.ctx = llm.WithRetryNotice(r.ctx, func(next llm.Retry) {
			r.said, r.held = "", ""
			notice(next)
		})
	}
	start := r.hooks.OnStepStart
	r.hooks.OnStepStart = func(step int) {
		r.said, r.held = "", ""
		if start != nil {
			start(step)
		}
	}
}

// hold keeps back what may become nothingMore, and returns what can be shown.
func (r *turnRun) hold(text string) (shown string) {
	r.held += text
	if said := bare(r.said); len(said) <= len(nothingMore) && strings.EqualFold(said, nothingMore[:len(said)]) {
		return ""
	}
	shown, r.held = r.held, ""
	return shown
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

	if resp.HasUsage && !resp.Usage.Estimated { // what the provider counted before says more than a guess
		sent := resp.Usage // most providers do not get the thoughts back
		sent.OutputTokens = min(sent.OutputTokens, llm.EstimateMessagesTokens([]llm.Message{resp.Message}))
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
	if finalMsg, err = r.added(finalMsg); err != nil {
		return false, err
	}
	if r.sendOn(step, finalMsg, notice) || notice == "" && (r.sendBack(step, finalMsg) || r.tries(step, finalMsg)) {
		return false, nil
	}
	if notice == "" && r.l.lifecycle != nil {
		stopDec, stopErr := r.l.askStopHooks(r.ctx, r.stopHookActive, r.handedOver+r.begun+finalMsg.Content)
		if stopErr != nil {
			return false, stopErr
		}
		if stopDec.Blocked && r.stopBlocks < maxStopHookBlocksPerTurn && step < r.l.stepLimit() {
			r.stopBlocks++
			r.stopHookActive = true
			r.begun, r.handedOver = "", ""
			feedback := ui.StopFeedbackHeader + stopDec.Reason
			r.history = append(r.history, finalMsg, llm.Message{Role: llm.RoleUser, Content: feedback})
			r.whole = r.history
			return false, nil
		}
		if stopDec.Blocked {
			objection := cmp.Or(stopDec.Summary, stopDec.Reason)
			if r.l.isSubagent { // the agent that started it reads the notice, and who says so has to stand there
				objection = stopDec.Reason
			}
			notice = "[ended although a Stop hook objects: " + objection + "]"
		}
	}
	if notice == "" && strings.TrimSpace(finalMsg.Content) == "" {
		notice, finalMsg.Content, finalMsg.State = emptyReplyNote, emptyReplyNote, nil
	}
	r.finish(finalMsg, notice, nil)
	return true, nil
}

// usersLanguage ends what kode itself tells the model in the place of the user: a reply
// to English lines is English, whatever the user has written before.
const usersLanguage = " Keep to the language that the user writes in."

// maxSentOn is how often in a row the model is sent on.
const maxSentOn = 2

// sendOn asks the model to go on after a reply that was empty, cut off or going round in
// circles, and reports whether it did. Such a reply says nothing about the task, which
// may have run for hours with nobody there to say "go on".
func (r *turnRun) sendOn(step int, reply llm.Message, notice string) bool {
	text := strings.TrimSpace(reply.Content)
	blank := text == "" || text == emptyReplyNote || text == cutOffNote // it has repeated what stands for one
	var say string
	switch {
	case notice == cutOffNote && blank:
		say = "was cut off at the output token limit before it said anything] Think less at once: take the next step with a tool, or give the answer."
	case notice == cutOffNote:
		say = "was cut off at the output token limit] Go on exactly where it stopped and repeat nothing. Write a long file in several parts."
	case notice == repeatedNote:
		say = "repeated itself and was stopped] Take the next step of the task another way, or give the answer in a few sentences."
	case notice == "" && blank:
		say = "was empty] Go on with the task: take the next step with a tool, or, when everything that was asked for is done, say so."
	}
	if say == "" || r.sentOn == maxSentOn || step >= r.l.stepLimit() || r.spend.stopNote() != "" {
		return false
	}
	r.sentOn++
	switch {
	case blank:
		reply.Content, reply.State = cmp.Or(notice, emptyReplyNote), nil
	case notice == repeatedNote:
		r.begun = ""
		reply.Content, reply.State = textutil.Cut(reply.Content, 500, "..."), nil
	default:
		r.begun += reply.Content
	}
	r.history = append(r.history, reply, llm.Message{Role: llm.RoleUser, Content: ui.SentOnHeader + say + usersLanguage})
	r.whole = r.history
	return true
}

// answerSteps is how many steps the answer to a question in between can take. A turn that
// ends later than that ends for its own reasons, unless its task list says otherwise.
const answerSteps = 8

// sendBack has the model go on with its work after a reply to what the user said in the
// middle of it, and reports whether it did. Such a reply calls no tool and would end the
// turn, and the user would have to say "go on" after every question.
func (r *turnRun) sendBack(step int, reply llm.Message) bool {
	since := r.spokeAt
	r.spokeAt = 0
	if since == 0 || strings.TrimSpace(reply.Content) == "" || step >= r.l.stepLimit() || r.spend.stopNote() != "" {
		return false
	}
	todos, found := LastTodos(r.history)
	open := found && slices.ContainsFunc(todos, func(it ui.TodoItem) bool { return it.Status != ui.TodoCompleted })
	if !open && step-since > answerSteps {
		return false
	}
	const say = "answered what the user said while you worked] When work is left that the user wants now, take its next step, and do not repeat the answer. " +
		"When all of it is done and you have not said so yet, say that in one short sentence." + usersLanguage +
		" When you have nothing to add to your answer, as when the user speaks next, or told you to stop or to wait, reply with " + nothingMore + " alone, in English: nobody sees that."
	r.begun += reply.Content + "\n\n" // when nothing is left to do, this is the answer of the turn
	r.history = append(r.history, reply, llm.Message{Role: llm.RoleUser, Content: ui.SentOnHeader + say})
	r.sentBack = true
	r.whole = r.history
	return true
}

// nothingMore is what the model replies after sendBack when its answer was all.
const nothingMore = "NOTHING MORE"

// bare is a reply without what a model likes to put around a word.
func bare(text string) string { return strings.Trim(text, " \t\r\n.!*`\"'") }

// added is reply, or the one before it when this one says that there is nothing to add: the user has
// that already, and neither sees nor keeps that kode asked.
func (r *turnRun) added(reply llm.Message) (llm.Message, error) {
	back, held := r.sentBack, r.held
	r.sentBack, r.held = false, ""
	switch {
	case !back:
		return reply, nil
	case !strings.EqualFold(bare(reply.Content), nothingMore):
		if held != "" && r.hooks.OnStreamDelta != nil { // it only began like that
			return reply, r.hooks.OnStreamDelta(llm.StreamEvent{TextDelta: held})
		}
		return reply, nil
	}
	if n := len(r.history); n > 1 && strings.HasPrefix(r.history[n-1].Content, ui.SentOnHeader) {
		reply, r.history = r.history[n-2], r.history[:n-2]
		r.whole, r.begun = r.history, strings.TrimSuffix(r.begun, reply.Content+"\n\n")
		return reply, nil
	}
	reply.Content, reply.State, r.begun = strings.TrimSpace(r.begun), nil, "" // it was summarized in between
	return reply, nil
}

// runTools runs the tool calls of one step, adds the step to the history and
// reports whether the turn ends there.
func (r *turnRun) runTools(step int, resp llm.ChatResponse, spec config.ModelSpec) (finished bool, err error) {
	r.sentOn, r.begun, r.sentBack, r.held = 0, "", false, ""
	assistantMsg := cloneMessage(resp.Message)
	calls := directCalls(r.prefix.Tools, assistantMsg.ToolCalls)
	toolMsgs, action, batchErr := r.l.executeToolBatch(r.ctx, step, calls, &r.subagentsLeft, r.hooks)
	r.noteWork(calls, toolMsgs)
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
	wait := time.Duration(0)
	if action == batchContinue { // after the appends: the provider's token count includes the reply
		var note string
		var stuck batchContinuation
		note, stuck, wait = r.spend.repeated.add(calls, toolMsgs)
		r.history[len(r.history)-1].Content += note + r.spend.alone.add(assistantMsg.ToolCalls) + r.l.stepNote(step, r.spend.sent, r.l.session.budget.UsageRatio(r.prefix, r.history, r.l.window(spec)))
		action = stuck
	}
	if note := action.endNote(); note != "" {
		r.out.StoppedByUser = action == batchStopWithoutFeedback
		r.finish(llm.Message{Role: llm.RoleAssistant, Content: note}, note, nil)
		return true, nil
	}
	r.betweenSteps(toolImages, spec, wait)
	return false, nil
}

// betweenSteps adds the user message that follows the tool results of the step,
// unless ctx is over: the step under way is then not whole and is done anew. When
// nobody says anything it waits for that, at most for wait.
func (r *turnRun) betweenSteps(toolImages []llm.Image, spec config.ModelSpec, wait time.Duration) {
	if r.ctx.Err() != nil {
		return
	}
	mail, fromUser := r.hooks.messages()
	if wait > 0 && len(mail)+len(fromUser) == 0 {
		mail, fromUser = r.pause(wait)
	}
	if len(mail)+len(fromUser) > 0 {
		r.spend.repeated = repeatedSteps{} // what it does again now, it does for another reason
	}
	if len(fromUser) > 0 {
		r.spokeAt = r.out.Steps
	}
	if msg, ok := messageBetweenSteps(append(mail, fromUser...), toolImages, spec); ok {
		r.history = append(r.history, msg)
		if len(msg.Images) > 0 {
			r.l.forgetOldImages(r.history)
		}
	}
	r.whole = r.history
}

// lookForMessages is how often a turn that waits looks whether somebody has said something.
const lookForMessages = 500 * time.Millisecond

// pause waits before the next step of a turn that gets nowhere but may be waiting for
// something, so that it does not pay for a request a second all night. It ends with the
// turn, and with the first messages, which it returns.
func (r *turnRun) pause(wait time.Duration) (mail, fromUser []string) {
	if r.hooks.OnPause != nil {
		r.hooks.OnPause(wait, r.spend.repeated.idle)
	}
	over, look := time.NewTimer(wait), time.NewTicker(lookForMessages)
	defer over.Stop()
	defer look.Stop()
	for len(mail)+len(fromUser) == 0 {
		select {
		case <-r.ctx.Done():
			return nil, nil
		case <-over.C:
			return nil, nil
		case <-look.C:
			mail, fromUser = r.hooks.messages()
		}
	}
	return mail, fromUser
}

// finish commits msg as the last message of the turn, records how the turn
// ended, and tells the lifecycle hooks of a turn that ended without err.
func (r *turnRun) finish(msg llm.Message, notice string, err error) {
	r.history = append(r.history, msg)
	r.l.session.setHistory(r.history)
	r.out.FinalMessage = msg
	r.out.FinalMessage.Content = r.handedOver + r.begun + msg.Content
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
	r.finish(llm.Message{Role: llm.RoleAssistant, Content: strings.TrimLeft(strings.TrimSpace(r.said)+"\n\n"+InterruptedNote, "\n")}, InterruptedNote, err)
	return r.out, err
}

// handOver gives the turn up after its last whole step: the step under way is
// done anew by whoever goes on with it.
func (r *turnRun) handOver() {
	r.l.session.setHistory(r.whole)
	r.out.HandedOver = true
}
