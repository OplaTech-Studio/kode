package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTheFlagOfClaudeCodeStartsBypassMode(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--dangerously-skip-permissions"}, {"--permission-mode", "bypassPermissions"}} {
		if opts, err := parseFlags(args); err != nil || opts.PermissionMode != string(agent.ModeBypass) {
			t.Errorf("%q: %q, %v", args, opts.PermissionMode, err)
		}
	}
	if _, err := parseFlags([]string{"--permission-mode", "yolo"}); err == nil || !strings.Contains(err.Error(), "bypassPermissions") {
		t.Errorf("a mode that is none: %v", err)
	}
}

// The first start in this mode asks whether the user means it, and enter alone does not say
// so. A yes is remembered.
func TestBypassModeIsAgreedToOnce(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1/v1", "")
	const asks = "Let kode run everything without asking?"
	saved := func() bool {
		raw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(raw), "skip_bypass_warning: true")
	}
	start := func() (func(string), *lockedTestBuf, func()) {
		return openSession(t, cliOptions{HomeDir: home, CWD: repo, PermissionMode: string(agent.ModeBypass)})
	}

	send, screen, end := start()
	waitForOutput(t, screen, asks)
	answerQuestion(t, send, screen, "\r", "default: asks before edits and commands")
	for _, mode := range []string{"accept edits: ", "auto: ", "plan: "} { // shift+tab
		send("\x1b[Z")
		waitForOutput(t, screen, mode)
	}
	send("\x1b[Z")
	end()
	if strings.Contains(screen.String(), "bypass permissions: ") {
		t.Error("after a no shift+tab leads there")
	}
	if saved() {
		t.Fatal("a no is saved as a yes")
	}

	send, screen, end = start()
	waitForOutput(t, screen, asks)
	answerQuestion(t, send, screen, "1", "bypass permissions: runs everything without asking anybody")
	end()
	if !saved() {
		t.Fatal("the yes is not saved")
	}

	_, screen, end = start()
	waitForOutput(t, screen, "bypass permissions: runs everything without asking anybody")
	end()
	if strings.Contains(screen.String(), asks) {
		t.Error("it asks again")
	}
}

// Nobody judges in this mode: what still asks is the user's own rule.
func TestNoModelJudgesInBypassMode(t *testing.T) {
	t.Parallel()
	inst := newJudgedApp(t, "http://127.0.0.1:1")
	if err := inst.Authorizer.SetMode(agent.ModeBypass); err != nil {
		t.Fatal(err)
	}
	if res, ok := newAutoJudge(inst).decide(t.Context(), ui.ShellPrompt{Command: "make", Reason: "x"}.Request()); ok || res.Feedback != "" {
		t.Errorf("it decides: %+v", res)
	}
}

// The list of sessions starts one in this mode only after it has said which one it is.
func TestTheListOfSessionsNamesTheModeThatItStarts(t *testing.T) {
	t.Parallel()
	v := &fleetView{prompt: "fix it"}
	ask := v.confirmByEnter(errConfirmBypass)
	if ok, err := ask(t.Context(), "", ""); ok || err == nil || !strings.Contains(err.Error(), "bypass permissions") {
		t.Errorf("the first enter: %v, %v", ok, err)
	}
	if ok, err := ask(t.Context(), "", ""); !ok || err != nil {
		t.Errorf("the second: %v, %v", ok, err)
	}
}
