package slash_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeDebugController struct {
	status    dap.SessionStatus
	stopCalls int
}

func (f *fakeDebugController) Status() dap.SessionStatus {
	return f.status
}

func (f *fakeDebugController) Stop(_ context.Context) (bool, error) {
	f.stopCalls++
	wasActive := f.status.Active
	f.status.Active = false
	f.status.State = "idle"
	return wasActive, nil
}

func TestSlashDebugStatusStopAndSanitization(t *testing.T) {
	t.Parallel()

	ctl := &fakeDebugController{
		status: dap.SessionStatus{
			Active:       true,
			State:        "paused",
			Adapter:      "dlv",
			AdapterPath:  "/Users/alice/go/bin/dlv",
			Installed:    true,
			Mode:         "debug",
			Target:       ".",
			Args:         []string{"--port", "8080"},
			StopReason:   "breakpoint\x1b[2J",
			StopLocation: "main.go:18\u202e",
			StopFunction: "main.serve",
			Locals: []ui.DebugVar{
				{Name: "port", Type: "int", Value: "8080\x1b]52;c;ZXZpbA==\x07"},
			},
			Breakpoints: []dap.BreakpointInfo{
				{File: "main.go", Line: 18, Condition: "port > 0", Verified: true},
			},
		},
	}

	sr := slash.NewRouter(slash.Options{
		Workspace: config.WorkspacePaths{UserHomeDir: "/Users/alice"},
		Debug:     ctl,
	})

	res, err := sr.Dispatch(context.Background(), "/debug")
	if err != nil || !res.Handled {
		t.Fatalf("/debug = (%+v, %v)", res, err)
	}
	for _, want := range []string{
		"paused (breakpoint",
		"dlv (~/go/bin/dlv)",
		"debug . --port 8080",
		"main.go:18",
		"main.serve",
		"port (int) = 8080",
		"[verified] main.go:18 if port > 0",
		"use /debug stop to end the session",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/debug output missing %q:\n%s", want, res.Output)
		}
	}
	if strings.ContainsAny(res.Output, "\x1b\x07\u202e\u202c") {
		t.Fatalf("/debug leaked raw escape or bidi sequences:\n%q", res.Output)
	}

	// /debug status alias matches /debug.
	statusRes, err := sr.Dispatch(context.Background(), "/debug status")
	if err != nil || statusRes.Output != res.Output {
		t.Fatalf("/debug status = (%q, %v), want match with /debug", statusRes.Output, err)
	}

	// /debug stop terminates active session; second /debug stop reports none active.
	stopRes, err := sr.Dispatch(context.Background(), "/debug stop")
	if err != nil || stopRes.Output != "debug session stopped" || ctl.stopCalls != 1 {
		t.Fatalf("/debug stop = (%+v, %v), stopCalls=%d", stopRes, err, ctl.stopCalls)
	}
	stopAgain, err := sr.Dispatch(context.Background(), "/debug stop")
	if err != nil || stopAgain.Output != "no active debug session" {
		t.Fatalf("second /debug stop = (%+v, %v)", stopAgain, err)
	}

	// Unknown subcommand fails with usage.
	if _, err := sr.Dispatch(context.Background(), "/debug bogus"); err == nil || !strings.Contains(err.Error(), "usage: /debug") {
		t.Fatalf("expected usage error for /debug bogus, got %v", err)
	}
}
