package slash_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeBgController struct {
	items  []slash.BackgroundProcessInfo
	killed []string
}

func (f *fakeBgController) ListBackground() []slash.BackgroundProcessInfo {
	return slices.Clone(f.items)
}

func (f *fakeBgController) GetBackground(id string) (slash.BackgroundProcessInfo, bool) {
	for _, it := range f.items {
		if it.ID == id {
			return it, true
		}
	}
	return slash.BackgroundProcessInfo{}, false
}

func (f *fakeBgController) KillBackground(_ context.Context, id string) (slash.BackgroundProcessInfo, error) {
	for i := range f.items {
		if f.items[i].ID == id {
			f.killed = append(f.killed, id)
			f.items[i].Running = false
			f.items[i].Killed = true
			f.items[i].ExitCode = -1
			return f.items[i], nil
		}
	}
	return slash.BackgroundProcessInfo{}, errors.New("unknown background process " + id)
}

type fakeBashesPicker struct {
	canAnswer bool
	pickIdx   int
	pickKey   rune
	pickOK    bool
	seenItems []ui.PickItem
}

func (f *fakeBashesPicker) CanAnswer() bool { return f.canAnswer }
func (f *fakeBashesPicker) Pick(_ context.Context, _ string, items []ui.PickItem) (int, bool, error) {
	f.seenItems = slices.Clone(items)
	return f.pickIdx, f.pickOK, nil
}
func (f *fakeBashesPicker) PickKey(_ context.Context, _ string, items []ui.PickItem) (int, rune, bool, error) {
	f.seenItems = slices.Clone(items)
	return f.pickIdx, f.pickKey, f.pickOK, nil
}
func (*fakeBashesPicker) Confirm(context.Context, string) (bool, error) { return true, nil }
func (*fakeBashesPicker) AskLine(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}
func (*fakeBashesPicker) AskSecret(context.Context, string) (config.Secret, bool, error) {
	return config.Secret{}, false, nil
}

func TestBashesCommandTextViewInspectKillAndTermSafe(t *testing.T) {
	t.Parallel()

	now := time.Now()
	ctrl := &fakeBgController{
		items: []slash.BackgroundProcessInfo{
			{
				ID:        "bg_1",
				Command:   "./server --name \x1b]52;c;evil\x07\u202e",
				Running:   true,
				StartedAt: now.Add(-15 * time.Second),
				Tail:      "listening on :8080\n\x1b[31mREADY\x1b[0m\n",
			},
			{
				ID:        "bg_2",
				Command:   "go test ./...",
				Running:   false,
				ExitCode:  0,
				StartedAt: now.Add(-30 * time.Second),
				EndedAt:   now.Add(-20 * time.Second),
				Tail:      "PASS\nok  pkg 0.2s\n",
			},
		},
	}

	sr := slash.NewRouter(slash.Options{
		Background: ctrl,
	})
	ctx := context.Background()

	// 1. Non-interactive /bashes lists running and exited processes with sanitized command and tail.
	res, err := sr.Dispatch(ctx, "/bashes")
	if err != nil || !res.Handled {
		t.Fatalf("/bashes failed: res=%+v err=%v", res, err)
	}
	for _, want := range []string{"bg_1", "running", "listening on :8080", "bg_2", "PASS"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/bashes output missing %q:\n%s", want, res.Output)
		}
	}
	if strings.ContainsRune(res.Output, '\x1b') || strings.ContainsRune(res.Output, '\x07') || strings.ContainsRune(res.Output, '\u202e') {
		t.Fatalf("/bashes leaked raw escape or bidi control:\n%q", res.Output)
	}

	// A long command is cut, and never through the escape of a control character.
	long := slash.NewRouter(slash.Options{Background: &fakeBgController{items: []slash.BackgroundProcessInfo{
		{ID: "bg_3", Command: strings.Repeat("x", 97) + "\x1b[31m", Running: true, StartedAt: now},
	}}})
	if res, err := long.Dispatch(ctx, "/bashes"); err != nil || !strings.Contains(res.Output, strings.Repeat("x", 97)+"…") {
		t.Errorf("/bashes with a long command: %q, %v", res.Output, err)
	}

	// 2. /bashes bg_1 inspects one process in detail.
	inspectRes, err := sr.Dispatch(ctx, "/bashes bg_1")
	if err != nil || !strings.Contains(inspectRes.Output, "READY") || !strings.Contains(inspectRes.Output, "/bashes kill bg_1") {
		t.Fatalf("/bashes bg_1 unexpected output: %q err=%v", inspectRes.Output, err)
	}

	// 3. /bashes kill bg_1 terminates the process.
	killRes, err := sr.Dispatch(ctx, "/bashes kill bg_1")
	if err != nil || !strings.Contains(killRes.Output, "killed bg_1") {
		t.Fatalf("/bashes kill bg_1 = (%q, %v)", killRes.Output, err)
	}
	if !slices.Equal(ctrl.killed, []string{"bg_1"}) {
		t.Errorf("killed = %v, want [bg_1]", ctrl.killed)
	}

	// 4. Unknown process id returns a clear error.
	if _, err := sr.Dispatch(ctx, "/bashes kill bg_99"); err == nil {
		t.Error("expected error for unknown process id in /bashes kill")
	}
}

// /tasks is the task list, with what still runs in the background under it.
func TestTasksCommand(t *testing.T) {
	t.Parallel()
	ctrl := &fakeBgController{items: []slash.BackgroundProcessInfo{
		{ID: "bg_1", Command: "npm run dev", Running: true, StartedAt: time.Now()},
		{ID: "bg_2", Command: "go test ./...", EndedAt: time.Now()},
	}}
	sr := slash.NewRouter(slash.Options{Background: ctrl, Tasks: func() string { return "Todos (1/9)" }})
	res, err := sr.Dispatch(t.Context(), "/tasks")
	if err != nil || !strings.HasPrefix(res.Output, "Todos (1/9)\n\nbackground processes (1 running)") || !strings.Contains(res.Output, "npm run dev") || strings.Contains(res.Output, "go test") {
		t.Errorf("/tasks = %q %v", res.Output, err)
	}
	ctrl.items = ctrl.items[1:]
	if res, err = sr.Dispatch(t.Context(), "/tasks"); err != nil || res.Output != "Todos (1/9)\nnothing runs in the background" {
		t.Errorf("with nothing in the background: %q %v", res.Output, err)
	}
	if _, err := sr.Dispatch(t.Context(), "/tasks bg_1"); err == nil || !strings.Contains(err.Error(), "/bashes <id>") {
		t.Errorf("/tasks bg_1: %v", err)
	}
	if _, err := slash.NewRouter(slash.Options{}).Dispatch(t.Context(), "/tasks"); err == nil {
		t.Error("/tasks without a session gives no error")
	}
}

// The commands that answer while a turn runs, and those that wait for its end.
func TestCommandsThatNeedNotWait(t *testing.T) {
	t.Parallel()
	r := slash.NewRouter(slash.Options{})
	for _, tc := range []struct {
		now   bool
		lines []string
	}{
		{true, []string{
			"/cost", "/tasks", "/HELP", "/help cost", "/bashes kill bg_1", "/btw why?", "/context", "/doctor", "/cwd copy", "/model", "/effort high",
			"/permissions", "/permission", "/permissions cycle", "/rename", "/rename Stop it", "/export", "/export a.md", "/goal",
			"/mcp", "/mcp tools x", "/mcp trust x", "/mcp network x", "/mcp login x", "/lsp restart", "/debug stop",
			"/memory", "/memory facts the key", "/memory SYNC", "/memory graph", "/agents", "/agent", "/agents show x", "/limits",
			"/swarm", "/swarm status", "/swarm stop ann", "/teamwork", "/teamwork status tw-1", "/teamwork pause", "/teamwork raise usd=3", "/teamwork cancel tw-1",
			"/diff", "/diff session", "/artifacts", "/artifact plan.md", "/config", "/config ui.bell=off", "/limits steps=3", "/loop", "/loop stop",
			"/", "/no-such-command", "/modl",
		}},
		{false, []string{
			"/clear", "/compact", "/resume", "/fork", "/rewind 2", "/worktrees", "/init", "/challenge", "/goal all tests pass", "/goal resume",
			"/loop 5m go on", "/swarm review it", "/swarm status of the port", "/swarm pause", "/swarm resume", "/teamwork a shop", "/teamwork pause the billing job", "/teamwork resume", "/teamwork accept", "/teamwork revise",
			"/provider", "/setup", "/tui classic", "/memory connect", "/memory disconnect", "/memory add x", "/memory clear", "/agents create x", "/agents edit x", "/agents trust", "/agents untrust",
			"/quit", "/exit", "/bg", "/stop", "what about /cost", "/tmp/x", "",
		}},
	} {
		for _, line := range tc.lines {
			if got := r.NeedNotWait(line, false); got != tc.now {
				t.Errorf("%q answers during a turn: %v, want %v", line, got, tc.now)
			}
		}
	}
	for line, now := range map[string]bool{"/quit": true, "/exit": true, "/bg": true, "/background": true, "/stop": true, "/bg and then this": false, "/clear": false} {
		if got := r.NeedNotWait(line, true); got != now {
			t.Errorf("in the background %q does at once: %v, want %v", line, got, now)
		}
	}
}

// Beside a turn a list shows as text, since one to choose from takes the keys from what the user
// types to the model. Who types /permissions or /model wants to choose.
func TestAListBesideATurnIsText(t *testing.T) {
	t.Parallel()
	picker := &fakeBashesPicker{pickOK: true}
	ctrl := &fakeBgController{items: []slash.BackgroundProcessInfo{{ID: "bg_1", Command: "npm run dev", Running: true, StartedAt: time.Now()}}}
	sr := slash.NewRouter(slash.Options{Background: ctrl, Picker: picker})
	res, err := sr.DispatchBeside(t.Context(), "/bashes")
	if err != nil || !strings.Contains(res.Output, "npm run dev") || picker.seenItems != nil {
		t.Errorf("/bashes beside a turn = %q %v, and asked with %v", res.Output, err, picker.seenItems)
	}
}

func TestBashesCommandInteractivePickerSupportsKillKeyAndInspect(t *testing.T) {
	t.Parallel()

	ctrl := &fakeBgController{
		items: []slash.BackgroundProcessInfo{
			{
				ID:        "bg_1",
				Command:   "npm run dev",
				Running:   true,
				StartedAt: time.Now().Add(-5 * time.Second),
				Tail:      "ready on http://localhost:3000\n",
			},
		},
	}
	picker := &fakeBashesPicker{
		canAnswer: true,
		pickIdx:   0,
		pickKey:   'k',
		pickOK:    true,
	}
	sr := slash.NewRouter(slash.Options{
		Background: ctrl,
		Picker:     picker,
	})

	res, err := sr.Dispatch(context.Background(), "/bashes")
	if err != nil {
		t.Fatalf("interactive /bashes kill key: %v", err)
	}
	if len(picker.seenItems) != 1 || len(picker.seenItems[0].Keys) == 0 {
		t.Fatalf("expected running process picker item to offer kill key, got %+v", picker.seenItems)
	}
	if !strings.Contains(res.Output, "killed bg_1") || !slices.Equal(ctrl.killed, []string{"bg_1"}) {
		t.Errorf("expected k key to kill bg_1, got out=%q killed=%v", res.Output, ctrl.killed)
	}
}
