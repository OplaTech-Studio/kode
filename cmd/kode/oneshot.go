package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// errTurnIncomplete makes -p exit non-zero when the turn has no normal answer.
var errTurnIncomplete = errors.New("turn ended without a final answer")

// openPrintSession starts the session of a -p run, or resumes the one
// resumeSelector names.
func openPrintSession(ctx context.Context, instance *app, approver tools.Approver, activity *ui.Activity, active *activeSession, resumeSelector string) (*agent.Session, *agent.Loop, error) {
	sess, loop, err := instance.newAgentLoop(approver, activityHooks(activity, nil))
	if err != nil {
		return nil, nil, err
	}
	instance.Artifacts.SetSession(active.currentID)
	instance.Tools.SetSession(active.currentID)
	instance.sessionID = active.currentID
	startSource := "startup"
	if strings.TrimSpace(resumeSelector) != "" {
		resumer := &appSessionResumer{app: instance, session: sess, active: active}
		notice, err := resumer.Resume(ctx, resumeSelector)
		if err != nil {
			return nil, nil, err
		}
		activity.Info(notice)
		if news := instance.fileNews(ctx, sess, ""); news != "" {
			sess.AddUserContext(news)
		}
		startSource = "resume"
	}
	return sess, loop, instance.fireSessionStart(ctx, sess, startSource)
}

// oneShotRun is what a -p run works with: the app, what approves its tools,
// the renderer its status goes to, its activity line, the session it resumes
// and what the command line gave it to work on.
type oneShotRun struct {
	instance *app
	approver tools.Approver
	status   *ui.Renderer
	activity *ui.Activity
	resume   string // the session to resume, "" for a new one
	in       printInput
}

func runOneShotPrint(ctx context.Context, run oneShotRun, renderer *ui.Renderer) error {
	activeSess := newActiveSession()
	sess, loop, err := openPrintSession(ctx, run.instance, run.approver, run.activity, activeSess, run.resume)
	if err != nil {
		return err
	}

	hooks := activityHooks(run.activity, nil)
	// The text of a step is printed once it is whole: what stands on stdout
	// cannot be taken back when an answer breaks off and is asked for again.
	var step strings.Builder
	var told sync.Once
	ctx = llm.WithQuotaWait(ctx, run.instance.autoMode)
	ctx = llm.WithRetryNotice(ctx, func(next llm.Retry) {
		step.Reset()
		if next.Attempt == 0 {
			told.Do(func() { run.status.Warn(retryReason(next.Err) + "; waiting until it is back") })
		}
	})
	startStep := hooks.OnStepStart
	hooks.OnStepStart = func(n int) {
		step.Reset() // of a model that stopped in the middle, whose place another one takes
		if startStep != nil {
			startStep(n)
		}
	}
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if run.in.schema == nil {
			step.WriteString(ev.TextDelta)
		}
		return nil
	}
	writeStep := func() error {
		text := step.String()
		step.Reset()
		stream := renderer.BeginStream()
		return errors.Join(stream.WriteText(text), stream.Finish())
	}
	hooks.OnStepComplete = func(int, bool) error { return writeStep() }
	hooks.BeforeStep = activeSess.whileWorking(ctx, run.instance, sess)
	resolvedPrompt, err := run.in.expand(ctx, run.instance, run.status, run.activity)
	if err != nil {
		return err
	}
	run.instance.turnsRunning.Add(1)
	run.instance.startStayingAwake(ctx)
	endTurn := activeSess.beginTurn(run.instance, sess, false)
	outcome, err := run.in.run(ctx, loop, resolvedPrompt, hooks)
	endTurn()
	run.activity.Finish()
	activeSess.saveBestEffort(ctx, run.instance, sess)
	run.instance.sendMemory(ctx, run.status)
	if err := errors.Join(err, writeStep()); err != nil { // what a failed step had said
		return err
	}
	notice, err := oneShotResult(outcome)
	if notice != "" {
		run.activity.Info(notice)
	}
	if err == nil && run.in.schema != nil { // nothing else may stand on stdout
		_, err = io.WriteString(renderer.Out(), outcome.FinalMessage.Content+"\n")
	}
	return err
}

// oneShotResult maps a -p turn to what the process reports: an error, so a
// non-zero exit, when the turn has no normal answer, otherwise the loop's
// notice (if any) for stderr.
func oneShotResult(outcome agent.TurnOutcome) (string, error) {
	notice := strings.TrimSpace(outcome.Notice)
	if !outcome.Incomplete && !outcome.StoppedByUser {
		return notice, nil
	}
	if notice != "" {
		return "", fmt.Errorf("%w: %s", errTurnIncomplete, notice)
	}
	return "", errTurnIncomplete
}

func expandOneShotPrompt(
	ctx context.Context,
	instance *app,
	status *ui.Renderer,
	activity *ui.Activity,
	prompt string,
) (string, error) {
	resolvedPrompt, initNotice, slashMatched, err := expandLeadingSlash(ctx, instance.Skills, instance.Tools, instance.Workspace.WorktreeRoot, prompt)
	if err != nil {
		return "", err
	}
	if initNotice != "" && activity != nil {
		activity.Info(initNotice)
	}
	if instance.Tools == nil {
		return resolvedPrompt, nil
	}
	if slashMatched {
		if _, slashArgs, ok := slash.ParseSlash(prompt); ok && strings.ContainsRune(slashArgs, '@') {
			exp := instance.Tools.ExpandMentions(ctx, slashArgs)
			renderMentionNotices(status, exp.Notices)
			if idx := strings.Index(exp.Prompt, "\n\n<attached_files"); idx >= 0 {
				resolvedPrompt += exp.Prompt[idx:]
			}
		}
		return resolvedPrompt, nil
	}
	exp := instance.Tools.ExpandMentions(ctx, resolvedPrompt)
	renderMentionNotices(status, exp.Notices)
	return exp.Prompt, nil
}
