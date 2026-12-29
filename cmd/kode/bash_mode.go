package main

import (
	"context"
	"errors"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// interruptedExitCode is what a shell reports for a command stopped by Ctrl+C.
const interruptedExitCode = 130

// endedWithCommand stands under a command that started something with &: nothing of
// it stays, and an empty output alone would read as if it did.
const endedWithCommand = "[what you started with & has ended with this command; ask kode to run it in the background]"

// runBashMode runs a command typed in bash mode ("!" on an empty input). Its
// "! command" line is already on screen; what it printed follows under it.
// The user wrote the command, so nothing asks; Ctrl+C stops it without
// ending the session. No model turn starts: the command and its output
// join the next user message, and the session is saved so /resume shows
// them and the model still gets them after a resume.
func runBashMode(ctx context.Context, r *repl, command string) {
	command = strings.TrimSpace(command)
	if command == "" {
		return
	}
	if r.app.Tools == nil {
		r.renderer.Error("bash mode is unavailable: the workspace tools are not set up")
		return
	}
	interruptCh := r.opts.InterruptCh
	drainSignals(interruptCh)
	runCtx, stop := withInterruptCancel(ctx, interruptCh)
	defer stop()
	r.activity.Start(ui.ToolCall{Label: ui.BashPrefix + " " + oneLine(command), Step: 1, Count: 1})
	res, err := r.app.Tools.RunUserCommand(runCtx, command)
	r.activity.Finish()
	if ctx.Err() != nil {
		return
	}
	run := ui.BashRun{Command: command, Stdout: res.Stdout, Stderr: res.Stderr, ExitCode: res.ExitCode}
	switch {
	case errors.Is(err, context.Canceled):
		run.Stderr = strings.TrimLeft(run.Stderr+"\n[interrupted]", "\n")
		run.ExitCode = interruptedExitCode
	case err != nil:
		r.renderer.Error(err.Error())
		return
	case agent.LeavesRunning(command):
		run.Stderr = strings.TrimLeft(run.Stderr+"\n"+endedWithCommand, "\n")
	}
	r.renderer.BashOutput(run)
	r.session.AddUserContext(run.ContextBlock())
	r.active.saveBestEffort(ctx, r.app, r.session)
}
