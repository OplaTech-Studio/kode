package main

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// interruptedExitCode is what a shell reports for a command stopped by Ctrl+C.
const interruptedExitCode = 130

// runBashMode runs a command typed in bash mode ("!" on an empty input). Its
// "! command" line is already on screen; what it printed follows under it.
// The user wrote the command, so nothing asks; Ctrl+C stops it without
// ending the session. No model turn starts: the command and its output
// join the next user message, and the session is saved so /resume shows
// them and the model still gets them after a resume.
func runBashMode(
	ctx context.Context,
	instance *app,
	session *agent.Session,
	activeSess *activeSession,
	renderer *ui.Renderer,
	activity *ui.Activity,
	command string,
	interruptCh <-chan os.Signal,
) {
	command = strings.TrimSpace(command)
	if command == "" {
		return
	}
	if instance.Tools == nil {
		renderer.Error("bash mode is unavailable: the workspace tools are not set up")
		return
	}
	drainSignals(interruptCh)
	runCtx, stop := withInterruptCancel(ctx, interruptCh)
	defer stop()
	activity.Start(ui.ToolCall{Label: ui.BashPrefix + " " + oneLine(command), Step: 1, Count: 1})
	res, err := instance.Tools.RunUserCommand(runCtx, command)
	activity.Finish()
	if ctx.Err() != nil {
		return
	}
	run := ui.BashRun{Command: command, Stdout: res.Stdout, Stderr: res.Stderr, ExitCode: res.ExitCode}
	switch {
	case errors.Is(err, context.Canceled):
		run.Stderr = strings.TrimLeft(run.Stderr+"\n[interrupted]", "\n")
		run.ExitCode = interruptedExitCode
	case err != nil:
		renderer.Error(err.Error())
		return
	}
	renderer.BashOutput(run)
	session.AddUserContext(run.ContextBlock())
	activeSess.saveBestEffort(ctx, instance, session)
}
