package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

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
	sess, loop, err := instance.newAgentLoop(approver, activityHooks(activity, "[sub-agent] "))
	if err != nil {
		return nil, nil, err
	}
	instance.Artifacts.SetSession(active.currentID)
	instance.Tools.SetSession(active.currentID)
	startSource := "startup"
	if strings.TrimSpace(resumeSelector) != "" {
		resumer := &appSessionResumer{app: instance, session: sess, active: active}
		notice, err := resumer.Resume(ctx, resumeSelector)
		if err != nil {
			return nil, nil, err
		}
		activity.Info(notice)
		startSource = "resume"
	}
	return sess, loop, instance.fireSessionStart(ctx, sess, startSource)
}

func runOneShotPrint(ctx context.Context, instance *app, approver tools.Approver, renderer, status *ui.Renderer, activity *ui.Activity, resumeSelector string, in printInput) error {
	activeSess := newActiveSession()
	sess, loop, err := openPrintSession(ctx, instance, approver, activity, activeSess, resumeSelector)
	if err != nil {
		return err
	}

	var activeStream *ui.StreamSession
	ensureStream := func() *ui.StreamSession {
		if activeStream == nil {
			activeStream = renderer.BeginStream()
		}
		return activeStream
	}
	flushStream := func() error {
		if activeStream == nil {
			return nil
		}
		s := activeStream
		activeStream = nil
		return s.Finish()
	}

	hooks := activityHooks(activity, "")
	hooks.OnStreamDelta = func(ev llm.StreamEvent) error {
		if ev.TextDelta == "" || in.schema != nil {
			return nil
		}
		return ensureStream().WriteText(ev.TextDelta)
	}
	hooks.OnStepComplete = func(_ int, _ bool) error {
		return flushStream()
	}
	resolvedPrompt, err := in.expand(ctx, instance, status, activity)
	if err != nil {
		return err
	}
	endTurn := activeSess.beginTurn(instance, sess)
	outcome, err := in.run(ctx, loop, resolvedPrompt, hooks)
	endTurn()
	activity.Finish()
	activeSess.saveBestEffort(ctx, instance, sess)
	if err != nil {
		return err
	}
	if err := flushStream(); err != nil {
		return err
	}
	notice, err := oneShotResult(outcome)
	if notice != "" {
		activity.Info(notice)
	}
	if err == nil && in.schema != nil { // nothing else may stand on stdout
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
