package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func newIdleSessionForTest(t *testing.T, report fleet.Report) (*bgSession, *fleet.Store, *app) {
	t.Helper()
	base := t.TempDir()
	home, repo := filepath.Join(base, "home"), filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	store := fleet.Open(home)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Create(t.Context(), fleet.Session{ID: "aa11", SessionID: "x", State: report.State, Waiting: report.Waiting, Summary: report.Summary, Launch: json.RawMessage(`{}`)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Up(t.Context(), "aa11", fleet.Process{PID: os.Getpid(), Socket: "/tmp/s", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	writePricedProviderConfig(t, home, "http://127.0.0.1:1")
	inst, err := newApp(cliOptions{CWD: repo, HomeDir: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	b := &bgSession{
		store: store, id: "aa11", ctx: t.Context(), errs: io.Discard, open: true,
		now: report, ended: report, restedAt: time.Now().Add(-time.Hour),
		repl: &repl{app: inst, active: newActiveSession()},
	}
	return b, store, inst
}

// Startup can take longer than idle_exit on a loaded machine. The idle clock
// starts once the session has opened, not before prepare finishes.
func TestTheRestOfASessionBeginsOnceItOpens(t *testing.T) {
	t.Parallel()
	b, _, inst := newIdleSessionForTest(t, fleet.Report{State: fleet.Completed, Summary: "done"})
	if err := inst.attachTools(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	sess, loop, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	r := &repl{app: inst, session: sess, loop: loop, active: newActiveSession(), renderer: ui.NewRenderer(io.Discard, ui.NewStyles(true))}
	b.open, b.repl, b.host = false, r, &fleet.Host{Feed: fleet.NewFeed()}
	b.opened(r)
	if b.hasRested(t.Context(), time.Minute) {
		t.Error("the session rested immediately after opening")
	}
}

// Once hasRested closes a session for idle exit, a racing turn publication must
// not mark it InTurn in the registry, which would make it look cut off mid-turn.
func TestASessionThatHasRestedPublishesNoTurn(t *testing.T) {
	t.Parallel()
	b, store, _ := newIdleSessionForTest(t, fleet.Report{State: fleet.Completed, Summary: "done"})
	if !b.hasRested(t.Context(), time.Minute) {
		t.Fatal("expected the idle session to rest")
	}
	b.works(fleet.Working, "", "Thinking")
	if row, err := store.Find(t.Context(), "aa11"); err != nil || row.InTurn || row.State != fleet.Completed {
		t.Errorf("registry after late works = %+v, %v; want Completed and not InTurn", row, err)
	}
}

// Idle exit must not end a process while the registry still holds a state that
// Session.honest treats as cut off (such as WaitBlocked before follow ticks).
func TestASessionDoesNotRestWhileMarkedAtWork(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		report    fleet.Report
		wantRests bool
	}{
		{"blocked with other work", fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitBlocked, Summary: "blocked: Look one"}, false},
		{"working beside turn", fleet.Report{State: fleet.Working, Summary: "team works"}, false},
		{"queued before turn", fleet.Report{State: fleet.Queued, Summary: "queued"}, false},
		{"waiting for user only", fleet.Report{State: fleet.NeedsInput, Waiting: fleet.WaitLimit, Summary: "blocked: Look one"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, _, _ := newIdleSessionForTest(t, tc.report)
			if got := b.hasRested(t.Context(), time.Minute); got != tc.wantRests {
				t.Errorf("hasRested = %v, want %v", got, tc.wantRests)
			}
		})
	}
}
