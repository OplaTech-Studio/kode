package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// trustThenRevoke grants and withdraws trust through the picker, checking the
// two rows the list offers in each state.
func trustThenRevoke(t *testing.T, router *slash.Router, picker *scriptedAgentsPicker) {
	t.Helper()

	picker.picks = append(picker.picks, 2)
	wantAgentsOutput(t, router, "/agents", "trusted 1 project sub-agent(s)")
	if picker.seen[2].Label != "Trust project sub-agents (.kode/agents)..." || picker.seen[2].Note != "untrusted" {
		t.Fatalf("trust row = %q, want the untrusted trust row", picker.seen[2].Label+" | "+picker.seen[2].Note)
	}
	if picker.seen[3].Label != "+ Create a custom sub-agent..." {
		t.Errorf("last row = %q, want the create row", picker.seen[3].Label)
	}

	picker.picks = append(picker.picks, 2)
	wantAgentsOutput(t, router, "/agents", "revoked trust")
	if picker.seen[2].Label != "Revoke project sub-agents trust" || picker.seen[2].Note != ".kode/agents" {
		t.Fatalf("row 2 when trusted = %q, want the revoke row", picker.seen[2].Label+" | "+picker.seen[2].Note)
	}
}

func TestSlashAgentsPickerRowsAndTrustActions(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	approve := func(context.Context, ui.ProjectAgentsPrompt) (bool, error) { return true, nil }
	ws, _, router := newAgentsSlashFixture(t, picker, approve, nil)
	userDir, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", ""))
	writeAgentFile(t, filepath.Join(projectDir, "proj-one.md"), agentDoc("proj-one", "read_only: true\n"))

	trustThenRevoke(t, router, picker)
	if len(picker.seen) != 4 {
		t.Fatalf("picker showed %d rows, want 4: %q", len(picker.seen), pickLabels(picker.seen))
	}
	if picker.seen[0].Label != "mine" || picker.seen[1].Label != "proj-one" {
		t.Errorf("agent rows = %q, want mine then proj-one", pickLabels(picker.seen))
	}
	if !strings.Contains(picker.seen[0].Note, "read-write") || !strings.Contains(picker.seen[1].Note, "read-only") {
		t.Errorf("agent rows do not name their mode: %q", pickLabels(picker.seen))
	}
	if !strings.Contains(picker.titles[0], "Custom sub-agents (enter to preview)") {
		t.Errorf("picker title = %q", picker.titles[0])
	}
}

func TestSlashAgentsPickerFlagsProjectAgentsChangedSinceTrust(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	var asked ui.ProjectAgentsPrompt
	approve := func(_ context.Context, req ui.ProjectAgentsPrompt) (bool, error) {
		asked = req
		return true, nil
	}
	ws, _, router := newAgentsSlashFixture(t, picker, approve, nil)
	_, projectDir := agentHome(ws)
	writeAgentFile(t, filepath.Join(projectDir, "proj-one.md"), agentDoc("proj-one", ""))

	picker.picks = append(picker.picks, 1)
	wantAgentsOutput(t, router, "/agents", "trusted 1 project sub-agent(s)")
	if asked.Modified {
		t.Error("the first approval said the project agents were modified")
	}

	writeAgentFile(t, filepath.Join(projectDir, "proj-one.md"), agentDoc("proj-one", "max_steps: 3\n"))
	picker.picks = append(picker.picks, 1)
	wantAgentsOutput(t, router, "/agents", "trusted 1 project sub-agent(s)")
	if picker.seen[1].Note != "modified since prior approval" {
		t.Fatalf("trust row note = %q, want modified since prior approval", picker.seen[1].Note)
	}
	if !asked.Modified {
		t.Error("the approval dialog did not say the project agents changed since the last approval")
	}
}

func TestSlashAgentsPickerPreviewsOrEditsTheChosenAgent(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	ws, _, router := newAgentsSlashFixture(t, picker, nil, nil)
	userDir, _ := agentHome(ws)
	writeAgentFile(t, filepath.Join(userDir, "mine.md"), agentDoc("mine", "max_steps: 4\n"))

	picker.picks = []int{0}
	wantAgentsOutput(t, router, "/agents", "agent mine:", "max_steps:   4")

	// The row's e key edits the file instead of previewing it.
	picker.picks = append(picker.picks, 0)
	picker.keys = []rune{0, 'e'}
	wantAgentsOutput(t, router, "/agents", "edited ~/.kode/agents/mine.md")
}

func TestSlashAgentsPickerCancelledOrFailing(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true}
	_, _, router := newAgentsSlashFixture(t, picker, nil, nil)
	// No scripted pick left: the dialog closes without a choice.
	wantAgentsOutput(t, router, "/agents", "cancelled")

	failing := &scriptedAgentsPicker{interactive: true, pickErr: errors.New("tty gone")}
	_, _, router = newAgentsSlashFixture(t, failing, nil, nil)
	wantAgentsError(t, router, "/agents", "tty gone")
}

func TestSlashAgentsCreateDialogOutcomes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		picker  *scriptedAgentsPicker
		wantOut string
		wantErr string
	}{
		{
			name:    "name dialog interrupted",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}, lineErr: ui.ErrInputInterrupted},
			wantOut: "cancelled",
		},
		{
			name:    "name dialog failed",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}, lineErr: errors.New("tty gone")},
			wantErr: "tty gone",
		},
		{
			name:    "name dialog closed",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}},
			wantOut: "cancelled",
		},
		{
			name:    "invalid name",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}, lines: []string{"Not A Slug"}},
			wantErr: "invalid agent name",
		},
		{
			name:    "scope dialog failed",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}, lines: []string{"new-bot"}, pickErr: errors.New("tty gone"), failPickAt: 2},
			wantErr: "tty gone",
		},
		{
			name:    "scope dialog closed",
			picker:  &scriptedAgentsPicker{interactive: true, picks: []int{0}, lines: []string{"new-bot"}},
			wantOut: "cancelled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws, _, router := newAgentsSlashFixture(t, tc.picker, nil, nil)
			if tc.wantErr != "" {
				wantAgentsError(t, router, "/agents", tc.wantErr)
			} else {
				wantAgentsOutput(t, router, "/agents", tc.wantOut)
			}
			userDir, _ := agentHome(ws)
			if entries, err := os.ReadDir(userDir); err == nil && len(entries) != 0 {
				t.Errorf("a file was created although the dialog was abandoned: %v", entries)
			}
		})
	}
}

func TestSlashAgentsCreateDialogFromThePicker(t *testing.T) {
	t.Parallel()

	picker := &scriptedAgentsPicker{interactive: true, picks: []int{0, 0}, lines: []string{"new-bot"}}
	ws, cat, router := newAgentsSlashFixture(t, picker, nil, nil)

	wantAgentsOutput(t, router, "/agents", "created ~/.kode/agents/new-bot.md")
	if len(picker.titles) != 2 || !strings.Contains(picker.titles[1], "Where should new-bot live?") {
		t.Fatalf("dialog titles = %q, want the scope question second", picker.titles)
	}
	if got := picker.seen[0].Label; !strings.Contains(got, "User sub-agent (~/.kode/agents/new-bot.md)") {
		t.Errorf("first scope row = %q, want the user sub-agent", got)
	}
	userDir, _ := agentHome(ws)
	if _, err := os.Stat(filepath.Join(userDir, "new-bot.md")); err != nil {
		t.Fatalf("created file: %v", err)
	}
	if _, ok := cat.Lookup("new-bot"); !ok {
		t.Error("the catalog did not pick up the agent created through the dialog")
	}
}
