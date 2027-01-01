//go:build darwin

package main

import (
	"context"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A command that works in the apps of the user goes past the tool for that, which asks a
// person for each app.
func TestACommandThatWorksInAppsIsForAPerson(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1", "")
	inst, err := newApp(cliOptions{CWD: repo, HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	inst.activity = ui.NewActivity(ui.NewRenderer(&lockedTestBuf{}, ui.NewStyles(false)), false, nil)
	if err := inst.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	j := &autoJudge{app: inst, auth: func(context.Context) *agent.Authorizer { return inst.Authorizer }, ask: func(context.Context, string) (string, error) {
		return `{"allow": true, "reason": "fine"}`, nil
	}}
	for command, person := range map[string]bool{
		`osascript -e 'tell application "Mail" to send theMessage'`:                                       true,
		"cd /tmp && osascript <<'X'\ntell app \"System Events\" to keystroke \"v\" using command down\nX": true,
		`osascript -l JavaScript -e 'Application("Notes").quit()'`:                                        true,
		"osascript -e 'beep\ntell application \"Mail\" to send theMessage'":                               true,
		`osascript -e 'say (get name of every note)'`:                                                     true,
		`osascript -e 'display notification (do shell script "id")'`:                                      true,
		"osascript<<E\ntell app \"Mail\" to quit\nE":                                                      true,
		`"osascript" x.scpt`:                         true,
		`\osascript x.scpt`:                          true,
		"`osascript x.scpt`":                         true,
		`"open" mailto:a@example.com`:                true,
		`\open mailto:a@example.com`:                 true,
		"echo `open mailto:a@b.example`":             true,
		`shortcuts "run" x`:                          true,
		`osa""script x.scpt`:                         true,
		`osascript send.scpt`:                        true,
		`osascript -e 'quit app "Notes"'`:            true,
		`shortcuts run "Send the report"`:            true,
		`open "mailto:a@example.com?body=hello"`:     true,
		`open -a Notes`:                              false,
		`open https://example.com/a:b`:               false,
		`grep -rn osascript_path .`:                  false,
		`osascript -e 'display notification "done"'`: false,
		`go test ./...`:                              false,
	} {
		res, judged := j.decide(t.Context(), ui.Request{Kind: ui.ShellCommandKind, Action: command, Reason: "critical in auto mode"})
		if judged == person || judged && !res.Approved {
			t.Errorf("%s: left to a person = %v, want %v", command, !judged, person)
		}
	}
}
