package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// viewRig is `kode agents` over a registry that the test fills itself. No
// session process runs: what the list shows, and what its keys ask of the
// registry, is all there is.
type viewRig struct {
	t          *testing.T
	home, repo string
	s          *supervisor
	app        *app
}

func newViewRig(t *testing.T, extra string) *viewRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir()) // as kode names a directory
	if err != nil {
		t.Fatal(err)
	}
	r := &viewRig{t: t, home: filepath.Join(base, "home"), repo: filepath.Join(base, "repo")}
	if err := os.MkdirAll(r.repo, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, r.home, "http://127.0.0.1:1/v1") // nothing asks it anything
	appendConfig(t, r.home, extra)
	r.s = newSupervisor(r.home)
	// A session is marked as launched and nothing of it runs.
	r.s.launch = func(ctx context.Context, row fleet.Session) error { return r.s.store.Launched(ctx, row.ID) }
	r.s.kill = func(pid int, sig syscall.Signal) error {
		t.Errorf("signal %v to process %d", sig, pid)
		return nil
	}
	r.s.confirm = func(context.Context, string, string, ...string) (bool, error) { return true, nil }
	a, err := newApp(cliOptions{CWD: r.repo, HomeDir: r.home})
	if err != nil {
		t.Fatal(err)
	}
	r.app = a
	t.Cleanup(func() { _ = a.Close(); r.s.Close() })
	return r
}

// add puts a session in the registry, as the process of one would have.
func (r *viewRig) add(row fleet.Session) {
	r.t.Helper()
	ctx := r.t.Context()
	row.ID = cmp.Or(row.ID, "s1")
	row.Origin = cmp.Or(row.Origin, r.repo)
	row.SessionID = cmp.Or(row.SessionID, memory.NewUUIDv7())
	row.State = cmp.Or(row.State, fleet.Idle)
	row.Mode = cmp.Or(row.Mode, "default")
	if err := r.s.store.Create(ctx, row, nil); err != nil {
		r.t.Fatal(err)
	}
	// What the session waits for and says is what a process of it publishes.
	if row.Waiting != "" || row.Question != nil || row.Result != "" {
		report := fleet.Report{State: row.State, Waiting: row.Waiting,
			Summary: row.Summary, Result: row.Result, Question: row.Question, Usage: row.Usage}
		if err := r.s.store.Publish(ctx, row.ID, report); err != nil {
			r.t.Fatal(err)
		}
	}
	if row.Pinned {
		if err := r.s.store.Pin(ctx, row.ID, true); err != nil {
			r.t.Fatal(err)
		}
	}
}

// alive has the registry see a process of the session: the test holds its
// lease, as the process of a session does. Without one a session that was
// working reads as stopped, as it does after its process ended.
func (r *viewRig) alive(id string) {
	r.t.Helper()
	release, err := r.s.store.Hold(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(release)
}

func (r *viewRig) find(id string) fleet.Session {
	r.t.Helper()
	row, err := r.s.store.Find(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

// view is the agent view as `kode agents` builds it, with the keys the pickers
// it opens read, and the screen it draws into.
func (r *viewRig) view(keys string, change ...func(o *cliOptions)) (*fleetView, *bytes.Buffer) {
	r.t.Helper()
	opts := cliOptions{CWD: r.repo, HomeDir: r.home}
	for _, c := range change {
		c(&opts)
	}
	limits, err := r.s.startLimits(opts)
	if err != nil {
		r.t.Fatal(err)
	}
	styles := ui.NewStyles(true) // no terminal: what it says, without escape codes
	out := &bytes.Buffer{}
	tty := smallTTY{100, 30}
	editor := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(keys), Out: out, Styles: styles, Terminal: tty})
	return &fleetView{
		supervisor: r.s, app: r.app, opts: opts, limits: limits,
		prompter: ui.NewPrompter(ui.PrompterOptions{Editor: editor, Out: out, Styles: styles}),
		term:     newAttacher(strings.NewReader(""), out),
	}, out
}

// rowsOf is what the list shows, one entry per session.
func (r *viewRig) rowsOf(v *fleetView) []ui.SessionRow {
	r.t.Helper()
	rows, err := v.rows(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	return rows
}

// rowText is a row as the view prints it, for what it says about one session.
func rowText(row ui.SessionRow) string {
	head := []string{row.Name, row.State, row.Summary, row.Dir, row.Model, row.Usage, row.Prompt, row.Result}
	return strings.Join(append(head, row.Facts...), "\n")
}

// kode agents without a terminal says so, and points at what a script can read.
func TestAgentsWithoutATerminalPointsAtTheJSONList(t *testing.T) {
	base := t.TempDir()
	home, repo := filepath.Join(base, "home"), filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, home, "http://127.0.0.1:1/v1")
	t.Setenv("KODE_HOME", home)

	var out, errOut bytes.Buffer
	if code := runCLI([]string{"agents", "--cwd", repo}, nil, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Errorf("kode agents without a terminal ended with %d, want 1", code)
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "kode agents needs a terminal; kode agents --json prints the sessions") {
		t.Errorf("it said %q on stdout and %q on stderr", out.String(), errOut.String())
	}

	// What it points at prints the sessions, with nothing running.
	out.Reset()
	errOut.Reset()
	if code := runCLI([]string{"agents", "--json", "--cwd", repo}, nil, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("kode agents --json ended with %d: %s", code, errOut.String())
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Errorf("kode agents --json printed %q, want an empty list", out.String())
	}
}

// The list says where each session works and what it has used.
func TestTheListSaysWhereASessionWorksAndWhatItUsed(t *testing.T) {
	t.Parallel()

	t.Run("in a worktree of its own", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		wt := filepath.Join(r.home, "worktrees", "a11111")
		r.add(fleet.Session{ID: "a11111", Name: "fix the login test", State: fleet.Working, Summary: "Editing login.go",
			Origin: r.repo, CWD: wt, Worktree: wt, Branch: "worktree-session-a11111",
			Model: "test-main", Provider: "default", Effort: "high", Mode: "acceptEdits",
			Pinned: true, Prompt: "fix the login test", Result: "the test passes now",
			Usage:  fleet.Usage{Steps: 3, InputTokens: 12400, CachedInputTokens: 1000, OutputTokens: 800, CostUSD: 0.42, HasCost: true},
			Limits: fleet.Limits{Steps: 30, Time: 30 * time.Minute}})
		r.alive("a11111") // its process has it
		if err := r.s.store.Attached(r.t.Context(), "a11111", "tty1 (process 42)"); err != nil {
			t.Fatal(err)
		}

		rows := r.rowsOf(v)
		if len(rows) != 1 {
			t.Fatalf("%d rows, want the one session", len(rows))
		}
		row := rows[0]
		text := rowText(row)
		for _, want := range []string{
			"fix the login test", "working", "Editing login.go",
			"a11111 · test-main high · default · accept edits mode",
			"branch worktree-session-a11111 in " + ui.ShortenPath(wt, r.app.Workspace.UserHomeDir, 0),
			"3 requests · 12.4k in (1k cached) · 800 out · $0.42 · limits of the session: 30 steps a turn · 30m0s a turn",
			"open in tty1 (process 42)",
			"the test passes now",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the row does not say %q:\n%s", want, text)
			}
		}
		if row.Usage != "$0.42" || row.Dir != ui.ShortenPath(r.repo, r.app.Workspace.UserHomeDir, 0) || !row.Pinned || !row.Running || row.OnlyInside {
			t.Errorf("the row is %+v", row)
		}
	})

	t.Run("in the directory itself", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "b22222", Name: "run the tests", State: fleet.Completed, Summary: "Did: run the tests",
			Origin: r.repo, CWD: r.repo, Model: "test-main", Mode: "default",
			Usage: fleet.Usage{Steps: 1, InputTokens: 900, OutputTokens: 100}})

		row := r.rowsOf(v)[0]
		text := rowText(row)
		for _, want := range []string{
			"in " + row.Dir + " itself, without a copy",
			"1 request · 900 in (0 cached) · 100 out · limits of the session: none",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the row does not say %q:\n%s", want, text)
			}
		}
		if got := row.Usage; got != "1k" {
			t.Errorf("what it used is shown as %q, want the tokens it has no price for", got)
		}
	})

	t.Run("not yet, in a worktree it will get", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "c33333", Name: "docs", State: fleet.Queued, Summary: "starts", Origin: r.repo, CWD: ""})

		row := r.rowsOf(v)[0]
		if text := rowText(row); !strings.Contains(text, "gets a copy of "+row.Dir) {
			t.Errorf("the row does not say where it will work:\n%s", text)
		}
	})
}

// The list says what a session waits for, and the limit it is close to.
func TestTheListSaysWhatASessionWaitsFor(t *testing.T) {
	t.Parallel()

	t.Run("a permission, which only the session answers", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "d44444", Name: "write the docs", State: fleet.NeedsInput, Waiting: fleet.WaitPermission,
			Summary: "asks for permission: run the tests", Origin: r.repo, CWD: r.repo})
		r.alive("d44444")

		row := r.rowsOf(v)[0]
		if !row.OnlyInside || len(row.Questions) != 0 || row.QuestionID != "" {
			t.Errorf("a permission is shown as %+v", row)
		}
	})

	t.Run("a question, with what it offers", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "e55555", Name: "ask about retries", State: fleet.NeedsInput, Waiting: fleet.WaitQuestion,
			Summary: "Retry on 429?", Origin: r.repo, CWD: r.repo,
			Question: &fleet.Question{ID: "q1", Parts: []fleet.QuestionPart{{
				Header: "Retry", Text: "Retry on 429?", Multi: true,
				Options: []fleet.Option{{Label: "Yes, retry", Description: "after a second"}, {Label: "No"}},
			}}}})
		r.alive("e55555")

		row := r.rowsOf(v)[0]
		if row.OnlyInside || row.QuestionID != "q1" || len(row.Questions) != 1 {
			t.Fatalf("a question is shown as %+v", row)
		}
		want := ui.AskQuestion{Header: "Retry", Question: "Retry on 429?", MultiSelect: true,
			Options: []ui.AskOption{{Label: "Yes, retry", Description: "after a second"}, {Label: "No"}}}
		if !reflect.DeepEqual(row.Questions[0], want) {
			t.Errorf("the question is shown as %+v, want %+v", row.Questions[0], want)
		}
	})

	t.Run("the limit it is close to", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "f66666", Name: "a long turn", State: fleet.Working, Summary: "Reading",
			Usage:  fleet.Usage{InputTokens: 900, OutputTokens: 10},
			Limits: fleet.Limits{InputTokens: 1000, OutputTokens: 100_000}})
		r.add(fleet.Session{ID: "g77777", Name: "a turn that is nearly done", State: fleet.Working, Summary: "Reading",
			Usage:  fleet.Usage{CostUSD: 1.6, HasCost: true},
			Limits: fleet.Limits{CostUSD: 2}})

		byName := map[string]ui.SessionRow{}
		for _, row := range r.rowsOf(v) {
			byName[row.Name] = row
		}
		if got := byName["a long turn"].Usage; got != "90% of 1k in" {
			t.Errorf("what it used is shown as %q, want the tokens it is close to", got)
		}
		if got := byName["a turn that is nearly done"].Usage; got != "80% of $2" {
			t.Errorf("what it used is shown as %q, want the cost it is close to", got)
		}
	})
}

// The list shows the sessions of the directory kode was asked about.
func TestTheListShowsTheSessionsOfItsDirectory(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	v.under = r.repo
	other := filepath.Join(t.TempDir(), "elsewhere")
	r.add(fleet.Session{ID: "h88888", Name: "here", Origin: r.repo, CWD: r.repo})
	r.add(fleet.Session{ID: "i99999", Name: "there", Origin: other, CWD: other})

	rows := r.rowsOf(v)
	if len(rows) != 1 || rows[0].Name != "here" {
		t.Errorf("the list shows %+v, want only the sessions of this directory", rows)
	}
}

// A line in the box starts a session with what the view says it starts with.
func TestAPromptInTheBoxStartsASession(t *testing.T) {
	t.Parallel()

	t.Run("in the directory itself", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		keys := v.options("")

		image := llm.Image{MediaType: "image/png", Data: []byte("hi")}
		id, notice, err := keys.Dispatch(t.Context(), "fix the login test", []llm.Image{image})
		if err != nil {
			t.Fatal(err)
		}
		if want := "started fix the login test in the directory itself: without a copy its edits and yours can collide"; notice != want {
			t.Errorf("the notice says %q, want %q", notice, want)
		}
		row := r.find(id)
		if row.Name != "fix the login test" || row.Prompt != "fix the login test" || row.State != fleet.Queued {
			t.Errorf("the session is %+v", row)
		}
		if row.Origin != r.repo || row.CWD != r.repo || row.Model != "test-main" || row.Mode != "default" {
			t.Errorf("it was started as %+v", row)
		}
		// The words are the first message of the session, with what was pasted.
		m, ok, err := r.s.store.Take(t.Context(), id, "", 0)
		if err != nil || !ok {
			t.Fatalf("no message for the session: %v", err)
		}
		if m.Text != "fix the login test" || len(m.Images) != 1 || m.Images[0].MediaType != "image/png" {
			t.Errorf("its first message is %+v", m)
		}
	})

	t.Run("it waits when the others work", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "agents:\n  max_running: 1\n")
		v, _ := r.view("")
		keys := v.options("")
		r.add(fleet.Session{ID: "a11111", Name: "the one at work", State: fleet.Working, CWD: r.repo})
		r.alive("a11111")
		if _, notice, err := keys.Dispatch(t.Context(), "the second one", nil); err != nil ||
			!strings.HasSuffix(notice, "; it waits, as 1 work already") {
			t.Errorf("the notice says %q, %v", notice, err)
		}
	})

	t.Run("and says how many share the quota", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "agents:\n  max_running: 9\n")
		v, _ := r.view("")
		keys := v.options("")
		r.add(fleet.Session{ID: "a11111", Name: "one", State: fleet.Working, CWD: r.repo})
		r.add(fleet.Session{ID: "b22222", Name: "two", State: fleet.Working, CWD: r.repo})
		r.alive("a11111")
		r.alive("b22222")
		if _, notice, err := keys.Dispatch(t.Context(), "the third one", nil); err != nil ||
			!strings.HasSuffix(notice, " · 2 sessions share your quota") {
			t.Errorf("the notice says %q, %v", notice, err)
		}
	})
}

// What the box under the list says a new session will use.
func TestTheLineUnderTheListSaysWhatANewSessionUses(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "agents:\n  limits: {steps: 9, time: 1h}\n")
	v, _ := r.view("")
	keys := v.options("")
	if got, want := keys.Next(), "test-main · default mode · 9 steps a turn · 1h0m0s a turn"; got != want {
		t.Errorf("it says %q, want %q", got, want)
	}
	if _, _, _, err := v.command(t.Context(), "/model other"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := v.command(t.Context(), "/effort high"); err != nil {
		t.Fatal(err)
	}
	if got, want := keys.Next(), "other · high · default mode · 9 steps a turn · 1h0m0s a turn"; got != want {
		t.Errorf("after /model and /effort it says %q, want %q", got, want)
	}
	// The mode goes by the name that is on the screen.
	if notice, _, _, err := v.command(t.Context(), "/mode Accept Edits"); err != nil || notice != "new sessions start in accept edits mode" || v.opts.PermissionMode != "acceptEdits" {
		t.Errorf("/mode said %q, %v and set %q", notice, err, v.opts.PermissionMode)
	}
	// What kode was started with says it too.
	plan, _ := r.view("", func(o *cliOptions) { o.ModelOverride, o.PermissionMode = "other", "plan" })
	if got, want := plan.options("").Next(), "other · plan mode · 9 steps a turn · 1h0m0s a turn"; got != want {
		t.Errorf("kode agents --permission-mode plan says %q, want %q", got, want)
	}
}

// A reply goes to the session, or stays in its inbox until a process takes it.
func TestAReplyIsKeptForTheSession(t *testing.T) {
	t.Parallel()

	t.Run("whose process does not start", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		keys := v.options("")
		r.add(fleet.Session{ID: "a11111", Name: "bob", State: fleet.Completed, Summary: "Did: begin", CWD: r.repo})
		// The process it starts ends before it says that it began.
		r.s.launch = func(context.Context, fleet.Session) error { return nil }

		_, err := keys.Reply(t.Context(), "a11111", "and now the other thing")
		if err == nil || !strings.HasPrefix(err.Error(), "kept for the next start of the session: ") {
			t.Fatalf("the reply: %v", err)
		}
		if !strings.Contains(err.Error(), "did not start") {
			t.Errorf("it does not say why: %v", err)
		}
		if n, err := r.s.store.Waiting(t.Context(), "a11111"); err != nil || n != 1 {
			t.Errorf("%d messages wait for it, %v", n, err)
		}
	})

	t.Run("that another terminal has open", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		keys := v.options("")
		r.add(fleet.Session{ID: "a11111", Name: "bob", State: fleet.Completed, Summary: "Did: begin", CWD: r.repo})
		release, err := r.s.store.Hold(t.Context(), "a11111") // as kode --resume has it
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if err := r.s.store.Up(t.Context(), "a11111", fleet.Process{}); err != nil { // no process of its own
			t.Fatal(err)
		}
		if _, err := keys.Reply(t.Context(), "a11111", "hello"); err == nil || !strings.Contains(err.Error(), "open in another terminal") {
			t.Errorf("the reply: %v", err)
		}
	})

	t.Run("/stop stops it", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		keys := v.options("")
		r.add(fleet.Session{ID: "a11111", Name: "bob", State: fleet.Idle, CWD: r.repo})

		said, err := keys.Reply(t.Context(), "a11111", "/stop")
		if err != nil || said != "bob does not run; it is idle" {
			t.Errorf("/stop said %q, %v", said, err)
		}
		if row := r.find("a11111"); row.InTurn {
			t.Errorf("the session is %+v", row)
		}
	})

	t.Run("to a session that is gone", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		if _, err := v.options("").Reply(t.Context(), "nope", "hello"); !errors.Is(err, fleet.ErrNotFound) {
			t.Errorf("the reply: %v", err)
		}
	})
}

// An answer the view sends is the answer to the question that is open, and it
// stays for the session when no process takes it.
func TestAnAnswerFromTheListIsKeptForTheQuestion(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	keys := v.options("")
	r.add(fleet.Session{ID: "a11111", Name: "bob", State: fleet.NeedsInput, Waiting: fleet.WaitQuestion, Summary: "Retry on 429?",
		CWD: r.repo, Question: &fleet.Question{ID: "q1", Parts: []fleet.QuestionPart{{Text: "Retry on 429?"}}}})
	// The process of the session ends before it says that it began.
	r.s.launch = func(context.Context, fleet.Session) error { return nil }

	answer := []ui.AskAnswer{{Header: "Retry", Question: "Retry on 429?", Selected: []string{"No"}}}
	if _, err := keys.Answer(t.Context(), "a11111", "another question", answer); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("an answer to another question: %v", err)
	}
	_, err := keys.Answer(t.Context(), "a11111", "q1", answer)
	if err == nil || !strings.HasPrefix(err.Error(), "kept for the next start of the session: ") {
		t.Errorf("the answer: %v", err)
	}
	m, ok, err := r.s.store.Take(t.Context(), "a11111", "q1", 0)
	if err != nil || !ok {
		t.Fatalf("no answer waits for the session: %v", err)
	}
	if m.QuestionID != "q1" || !strings.Contains(m.Text, `"No"`) {
		t.Errorf("what the session reads is %+v", m)
	}
	if _, err := keys.Answer(t.Context(), "nope", "q1", answer); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("an answer to a session that is gone: %v", err)
	}
}

// Renaming, stopping and removing act on the session as it is now.
func TestTheKeysActOnTheSessionAsItIsNow(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	keys := v.options("")
	r.add(fleet.Session{ID: "a11111", Name: "first name", State: fleet.Completed, Summary: "Did: begin", CWD: r.repo})
	if err := r.s.store.Rename(t.Context(), "a11111", "the name it has now"); err != nil {
		t.Fatal(err)
	}

	// The view was made before the rename and still stops the session by the
	// name it has now.
	if said, err := keys.Stop(t.Context(), "a11111"); err != nil || said != "the name it has now does not run; it is completed" {
		t.Errorf("stopping it said %q, %v", said, err)
	}

	if err := keys.Rename(t.Context(), "a11111", "42"); err == nil || !strings.Contains(err.Error(), "cannot be a number") {
		t.Errorf("a number as a name: %v", err)
	}
	if err := keys.Rename(t.Context(), "a11111", "  "); err == nil || !strings.Contains(err.Error(), "cannot be empty") {
		t.Errorf("an empty name: %v", err)
	}
	if row := r.find("a11111"); row.Name != "the name it has now" {
		t.Errorf("a refused name changed it to %q", row.Name)
	}
	if err := keys.Rename(t.Context(), "a11111", "  the   next name "); err != nil {
		t.Fatal(err)
	}
	if row := r.find("a11111"); row.Name != "the next name" {
		t.Errorf("it is called %q", row.Name)
	}

	// Opening it needs a terminal of its own.
	if _, err := keys.Open(t.Context(), "a11111"); err == nil || !strings.Contains(err.Error(), "kode attach needs a terminal") {
		t.Errorf("opening it: %v", err)
	}

	said, err := keys.Remove(t.Context(), "a11111")
	if err != nil || !strings.HasPrefix(said, "took the next name off the list · kode --cwd "+r.repo+" --resume ") {
		t.Errorf("removing it said %q, %v", said, err)
	}
	if rows := r.rowsOf(v); len(rows) != 0 {
		t.Errorf("it is still on the list: %+v", rows)
	}
}

// Grouping the list by directory is the user's choice and outlives the view.
func TestGroupingByDirectoryIsRemembered(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	if cfg, err := config.UserAgents(r.home); err != nil || cfg.GroupBy != config.GroupByState {
		t.Fatalf("the list is grouped by %q before anybody said so, %v", cfg.GroupBy, err)
	}
	if v.options("").ByDir {
		t.Error("the view groups by directory before anybody said so")
	}
	if err := v.options("").SetByDir(true); err != nil {
		t.Fatal(err)
	}
	// The next `kode agents` reads the choice from the config.
	cfg, err := config.UserAgents(r.home)
	if err != nil || cfg.GroupBy != config.GroupByDirectory {
		t.Errorf("the config says %q, %v", cfg.GroupBy, err)
	}
	if err := v.options("").SetByDir(false); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.UserAgents(r.home); err != nil || cfg.GroupBy != config.GroupByState {
		t.Errorf("turned off, the config says %q, %v", cfg.GroupBy, err)
	}
}

// A line that is no command of the list starts a session; /exit and /quit
// leave the list.
func TestALineThatIsNoCommandStartsASession(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	for _, line := range []string{"fix the login test", "/review the diff"} {
		if notice, handled, quit, err := v.command(t.Context(), line); handled || quit || notice != "" || err != nil {
			t.Errorf("%q was taken as a command: %q, %v, %v, %v", line, notice, handled, quit, err)
		}
	}
	for _, line := range []string{"/exit", "/quit"} {
		if notice, handled, quit, err := v.command(t.Context(), line); !handled || !quit || notice != "" || err != nil {
			t.Errorf("%q: %q, %v, %v, %v", line, notice, handled, quit, err)
		}
	}
}

// /model names the model of the sessions started here, or offers the choices.
func TestModelCommandOfTheList(t *testing.T) {
	t.Parallel()

	t.Run("names the model", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		notice, handled, quit, err := v.command(t.Context(), "/model other")
		if err != nil || !handled || quit || notice != "new sessions use other" || v.opts.ModelOverride != "other" {
			t.Errorf("/model other: %q, %v, %v, %v; the override is %q", notice, handled, quit, err, v.opts.ModelOverride)
		}
	})

	t.Run("has nothing to offer", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		_, handled, _, err := v.command(t.Context(), "/model")
		if err == nil || !handled || !strings.Contains(err.Error(), "models.choices in ~/.kode/config.yaml lists none to pick from") {
			t.Errorf("/model with no choices: %v", err)
		}
	})

	t.Run("offers the choices it has", func(t *testing.T) {
		t.Parallel()
		const choices = "  choices:\n    - {provider: default, model: other, context_window: 64000, efforts: [low, high]}\n    - {provider: default, model: spare, context_window: 32000}\n"
		r := newViewRig(t, choices)
		v, out := r.view("\x1b[B\r") // down, then enter
		notice, _, _, err := v.command(t.Context(), "/model")
		if err != nil || notice != "new sessions use spare" {
			t.Fatalf("/model said %q, %v (the picker drew %q)", notice, err, out.String())
		}
		if v.opts.ModelOverride != "spare" || v.opts.EffortOverride != "" {
			t.Errorf("new sessions use %q at effort %q", v.opts.ModelOverride, v.opts.EffortOverride)
		}
		if !strings.Contains(out.String(), "other") || !strings.Contains(out.String(), "spare") {
			t.Errorf("the picker does not list the choices:\n%s", out.String())
		}
	})
}

// /effort and /mode say how the sessions started here work.
func TestEffortAndModeOfTheList(t *testing.T) {
	t.Parallel()

	t.Run("/effort needs a level", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		for _, line := range []string{"/effort", "/effort bogus"} {
			if _, handled, _, err := v.command(t.Context(), line); !handled || err == nil || !strings.HasPrefix(err.Error(), "usage: /effort <level>, one of ") {
				t.Errorf("%s: %v", line, err)
			}
		}
		if notice, _, _, err := v.command(t.Context(), "/effort high"); err != nil || notice != "new sessions use effort high" || v.opts.EffortOverride != "high" {
			t.Errorf("/effort high said %q, %v", notice, err)
		}
	})

	t.Run("a command of the screen is no task", func(t *testing.T) {
		t.Parallel()
		v, _ := newViewRig(t, "").view("")
		for line, taken := range map[string]bool{"/config": true, "/Help": true, "/goal make it green": false, "/challenge": false, "/my-skill x": false} {
			if _, handled, _, err := v.command(t.Context(), line); handled != taken || (err != nil) != taken {
				t.Errorf("%s: handled %v, %v", line, handled, err)
			}
		}
	})

	t.Run("/mode takes the four modes", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		if _, handled, _, err := v.command(t.Context(), "/mode god"); !handled || err == nil || !strings.HasPrefix(err.Error(), "usage: /mode <default|accept edits|") {
			t.Errorf("/mode god: %v", err)
		}
		if notice, _, _, err := v.command(t.Context(), "/mode acceptEdits"); err != nil || notice != "new sessions start in accept edits mode" || v.opts.PermissionMode != "acceptEdits" {
			t.Errorf("/mode acceptEdits said %q, %v", notice, err)
		}
	})
}

// /limits sets what a session started here may use, and refuses what it cannot.
func TestLimitsCommandOfTheList(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("")
	notice, handled, _, err := v.command(t.Context(), "/limits steps=5 cost=$2 time=30m")
	if err != nil || !handled || notice != "limits of new sessions: 5 steps a turn · 30m0s a turn · $2" {
		t.Fatalf("/limits said %q, %v", notice, err)
	}
	for arg, want := range map[string]string{
		"steps=x": "steps=x: want a whole number, or 0 for no limit",
		"wat=1":   `"wat" is no limit; there are steps, input, output, cost and time`,
	} {
		if _, _, _, err := v.command(t.Context(), "/limits "+arg); err == nil || err.Error() != want {
			t.Errorf("/limits %s: %v, want %q", arg, err, want)
		}
	}
	// What it refused to set is not set.
	if got := v.options("").Next(); !strings.Contains(got, "5 steps a turn · 30m0s a turn · $2") {
		t.Errorf("a refused limit changed the limits: %q", got)
	}
}

// /resume brings an earlier conversation of the directory onto the list, where
// it can be opened and replied to.
func TestResumeBringsAnEarlierConversationBack(t *testing.T) {
	t.Parallel()

	t.Run("with nothing saved", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		notice, handled, _, err := v.command(t.Context(), "/resume")
		if err != nil || !handled || notice != "no other conversation was saved in this directory" {
			t.Errorf("/resume said %q, %v", notice, err)
		}
	})

	t.Run("an earlier conversation of this directory", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, out := r.view("\r") // enter takes the first of them
		saved, err := r.app.Sessions.Save(t.Context(), memory.SaveSessionInput{
			ID: memory.NewUUIDv7(), CWD: r.repo, Name: "the login bug",
			History: []llm.Message{{Role: llm.RoleUser, Content: "remember 7"}, {Role: llm.RoleAssistant, Content: "Did: remember 7"}},
			Usage:   memory.SessionUsage{InputTokens: 120, CachedInputTokens: 20, OutputTokens: 30},
		})
		if err != nil {
			t.Fatal(err)
		}
		// A conversation of another directory is not offered here.
		other := filepath.Join(t.TempDir(), "elsewhere")
		if _, err := r.app.Sessions.Save(t.Context(), memory.SaveSessionInput{
			ID: memory.NewUUIDv7(), CWD: other, Name: "not this one",
			History: []llm.Message{{Role: llm.RoleUser, Content: "elsewhere"}},
		}); err != nil {
			t.Fatal(err)
		}

		notice, handled, _, err := v.command(t.Context(), "/resume")
		if err != nil || !handled || notice != "the login bug is on the list now" {
			t.Fatalf("/resume said %q, %v; the picker drew:\n%s", notice, err, out.String())
		}
		rows := r.rowsOf(v)
		if len(rows) != 1 {
			t.Fatalf("%d sessions on the list, want the one brought back", len(rows))
		}
		row := rows[0]
		if row.Name != "the login bug" || row.Prompt != "the login bug" || row.State != string(fleet.Idle) {
			t.Errorf("the session on the list is %+v", row)
		}
		if row.Summary != "an earlier conversation; reply to go on with it" {
			t.Errorf("it says %q", row.Summary)
		}
		kept := r.find(row.ID)
		if kept.SessionID != saved.ID || kept.CWD != r.repo || kept.Usage.InputTokens != 120 || kept.Usage.OutputTokens != 30 {
			t.Errorf("it goes on with the conversation %+v", kept)
		}
		if !strings.Contains(out.String(), "the login bug") || strings.Contains(out.String(), "not this one") {
			t.Errorf("the picker draws:\n%s", out.String())
		}

		// It is on the list, so it is no longer offered.
		if notice, _, _, err := v.command(t.Context(), "/resume"); err != nil || notice != "no other conversation was saved in this directory" {
			t.Errorf("/resume again said %q, %v", notice, err)
		}
	})
}

// A conversation left in the picker puts nothing on the list.
func TestResumeLeftWithESCPutsNothingOnTheList(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	v, _ := r.view("\x1b") // esc
	if _, err := r.app.Sessions.Save(t.Context(), memory.SaveSessionInput{
		ID: memory.NewUUIDv7(), CWD: r.repo, Name: "the login bug",
		History: []llm.Message{{Role: llm.RoleUser, Content: "remember 7"}},
	}); err != nil {
		t.Fatal(err)
	}
	notice, handled, _, err := v.command(t.Context(), "/resume")
	if err != nil || !handled || notice != "" {
		t.Errorf("/resume cancelled said %q, %v", notice, err)
	}
	if rows := r.rowsOf(v); len(rows) != 0 {
		t.Errorf("%d sessions on the list, want none", len(rows))
	}
}

// Auto mode in the background is agreed to by sending the line a second time,
// for that one start.
func TestTheListAgreesToAutoModeWithASecondLine(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "permissions:\n  default_mode: auto\n")
	v, _ := r.view("")
	r.s.confirm = v.confirmByEnter(errConfirmAuto) // as `view` has it once the folder is trusted
	keys := v.options("")

	if _, _, err := keys.Dispatch(t.Context(), "fix the login test", nil); !errors.Is(err, errConfirmAuto) {
		t.Errorf("the first line started a session: %v", err)
	}
	if rows := r.rowsOf(v); len(rows) != 0 {
		t.Fatalf("a session was started without the second line: %+v", rows)
	}
	// Enter again starts that line, and no other that is typed in its place.
	for _, line := range []string{"delete the old logs", "fix the login test"} {
		if _, _, err := keys.Dispatch(t.Context(), line, nil); !errors.Is(err, errConfirmAuto) {
			t.Errorf("%q was never agreed to and started: %v", line, err)
		}
	}
	id, notice, err := keys.Dispatch(t.Context(), "fix the login test", nil)
	if err != nil || !strings.HasPrefix(notice, "started fix the login test") {
		t.Fatalf("the second line said %q, %v", notice, err)
	}
	if row := r.find(id); row.Mode != "auto" || !row.Unwatched {
		t.Errorf("the session runs as %+v, want auto mode that the user agreed to", row)
	}

	// The agreement is for that one start.
	if _, _, err := keys.Dispatch(t.Context(), "another one", nil); !errors.Is(err, errConfirmAuto) {
		t.Errorf("a session started without asking again: %v", err)
	}

	if _, _, _, err := v.command(t.Context(), "/mode"); err == nil || !strings.Contains(err.Error(), "usage: /mode <default|") {
		t.Errorf("/mode alone says %v", err)
	}
	// Naming another mode needs no agreement at all.
	if notice, _, _, err := v.command(t.Context(), "/mode default"); err != nil || notice != "new sessions start in default mode" {
		t.Fatalf("/mode default said %q, %v", notice, err)
	}
	other, _, err := keys.Dispatch(t.Context(), "the other thing", nil)
	if err != nil {
		t.Fatal(err)
	}
	if row := r.find(other); row.Mode != "default" || row.Unwatched {
		t.Errorf("the session named default runs as %+v", row)
	}
}

// What kode agents cannot do it says, instead of showing a list it made up.
func TestTheViewSaysWhatItCannotDo(t *testing.T) {
	t.Parallel()

	t.Run("a registry it cannot read", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		r.add(fleet.Session{ID: "a11111", Name: "bob", CWD: r.repo})
		if _, err := r.app.Sessions.Save(r.t.Context(), memory.SaveSessionInput{
			ID: memory.NewUUIDv7(), CWD: r.repo, Name: "an earlier one",
			History: []llm.Message{{Role: llm.RoleUser, Content: "remember 7"}},
		}); err != nil {
			t.Fatal(err)
		}
		r.s.Close()
		if _, err := v.rows(r.t.Context()); err == nil {
			t.Error("an unreadable registry showed an empty list")
		}
		if _, err := v.options("").Stop(r.t.Context(), "a11111"); err == nil {
			t.Error("it stopped a session it could not read")
		}
		if _, _, _, err := v.command(r.t.Context(), "/resume"); err == nil {
			t.Error("/resume offered a conversation it could not tell was on the list")
		}
	})

	t.Run("a state database it cannot read", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		if err := r.app.Close(); err != nil {
			t.Fatalf("closing the app: %v", err)
		}
		if _, _, _, err := v.command(r.t.Context(), "/resume"); err == nil {
			t.Error("/resume said there was no conversation to bring back when it could not look")
		}
	})

	t.Run("a session that is not there", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "")
		v, _ := r.view("")
		keys := v.options("")
		for _, do := range []func() (string, error){
			func() (string, error) { return keys.Stop(r.t.Context(), "nope") },
			func() (string, error) { return keys.Remove(r.t.Context(), "nope") },
			func() (string, error) { return keys.Reply(r.t.Context(), "nope", "hello") },
		} {
			if _, err := do(); !errors.Is(err, fleet.ErrNotFound) {
				t.Errorf("a session that is not there: %v", err)
			}
		}
	})
}

// /model can be left without choosing, and /resume that would start in auto
// mode is refused when nobody can say yes.
func TestTheViewRefusesWhatNobodyAgreedTo(t *testing.T) {
	t.Parallel()

	t.Run("/model left with esc", func(t *testing.T) {
		t.Parallel()
		const choices = "  choices:\n    - {provider: default, model: other, context_window: 64000}\n"
		r := newViewRig(t, choices)
		v, _ := r.view("\x1b")
		notice, handled, _, err := v.command(t.Context(), "/model")
		if err != nil || !handled || notice != "" || v.opts.ModelOverride != "" {
			t.Errorf("/model cancelled said %q, %v, %v; the override is %q", notice, handled, err, v.opts.ModelOverride)
		}
	})

	t.Run("/resume under an auto default", func(t *testing.T) {
		t.Parallel()
		r := newViewRig(t, "permissions:\n  default_mode: auto\n")
		v, _ := r.view("\r")
		r.s.confirm = nil // nobody at a terminal can answer
		if _, err := r.app.Sessions.Save(r.t.Context(), memory.SaveSessionInput{
			ID: memory.NewUUIDv7(), CWD: r.repo, Name: "the login bug",
			History: []llm.Message{{Role: llm.RoleUser, Content: "remember 7"}},
		}); err != nil {
			t.Fatal(err)
		}
		notice, _, _, err := v.command(r.t.Context(), "/resume")
		if err == nil || !strings.Contains(err.Error(), "auto mode runs commands without asking") {
			t.Fatalf("/resume said %q, %v", notice, err)
		}
		if rows := r.rowsOf(v); len(rows) != 0 {
			t.Errorf("it came back without an answer: %+v", rows)
		}
	})
}

// A config the view cannot read is said, not shown as a list of nothing.
func TestAgentsSaysWhatIsWrongWithTheConfig(t *testing.T) {
	base := t.TempDir()
	home, repo := filepath.Join(base, "home"), filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, home, "http://127.0.0.1:1/v1")
	appendConfig(t, home, "nonsense: 1\n")
	t.Setenv("KODE_HOME", home)

	var out, errOut bytes.Buffer
	if code := runCLI([]string{"agents", "--cwd", repo}, nil, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Errorf("kode agents with a broken config ended with %d", code)
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "nonsense") {
		t.Errorf("it said %q on stdout and %q on stderr, want what is wrong with the config", out.String(), errOut.String())
	}
}

// The view of the sessions shows no menu of a session, so a command that opens one is refused.
func TestTheReplyOfTheViewTakesNoMenus(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	r.add(fleet.Session{ID: "s1", Name: "one"})
	v, _ := r.view("")
	for _, text := range []string{"/model", "/permission", "/config"} {
		if _, err := v.reply(t.Context(), "s1", text); err == nil || !strings.Contains(err.Error(), "works only in the open session: enter opens it. Here you can use /") {
			t.Errorf("%q: %v", text, err)
		}
	}
	if waiting, err := r.s.store.Pending(t.Context(), "s1"); err != nil || len(waiting) != 0 {
		t.Errorf("the session gets %q, %v", waiting, err)
	}
}
