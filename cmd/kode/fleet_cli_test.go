package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

// shellRig is the agent view's rig seen as the commands of a script see it:
// the same files, under the real paths kode names them by.
type shellRig struct {
	*viewRig
	home, repo string
}

// newShellRig puts kode and its home in front of the commands a script runs.
func newShellRig(t *testing.T, extra string) *shellRig {
	t.Helper()
	r := newViewRig(t, extra)
	home, err := filepath.EvalSymlinks(r.home)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.EvalSymlinks(r.repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KODE_HOME", home)
	t.Setenv("KODE_API_KEY", "sk-shell-0123456789abcdef")
	return &shellRig{viewRig: r, home: home, repo: repo}
}

// run is kode as a script or a terminal starts it.
func (r *shellRig) run(args ...string) (code int, stdout, stderr string) {
	r.t.Helper()
	var out, errOut bytes.Buffer
	code = runCLI(args, nil, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

// add puts a session in the directory the rig works in.
func (r *shellRig) add(row fleet.Session) fleet.Session {
	r.t.Helper()
	row.Origin = cmp.Or(row.Origin, r.repo)
	r.viewRig.add(row)
	return row
}

// kode without a prompt, and without a terminal to ask on, starts an ordinary
// session; the list of background sessions is what the user asks for.
func TestKodeWithoutAPromptStartsAnOrdinarySession(t *testing.T) {
	r := newShellRig(t, "")
	code, out, errOut := r.run()
	if code != 0 || errOut != "" {
		t.Fatalf("kode ended with %d: %q, %q", code, out, errOut)
	}
	if !strings.Contains(out, " · cwd: ") {
		t.Errorf("kode said %q, want the session it started", out)
	}
	if !r.s.store.Empty() {
		t.Error("kode without arguments opened the registry of background sessions")
	}
}

// What the commands about background sessions cannot do, they say, and nothing
// is started or printed beside it.
func TestFleetCommandsSayWhatIsWrong(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T)
		args       []string
		wantCode   int
		wantStderr string
	}{
		{
			name:       "a flag the list does not have",
			args:       []string{"agents", "--nope"},
			wantCode:   2,
			wantStderr: "there is no option --nope; kode agents --help lists them",
		},
		{
			name:       "a directory that is not there",
			args:       []string{"agents", "--json", "--cwd", filepath.Join(string(os.PathSeparator), "kode-no-such-dir")},
			wantCode:   1,
			wantStderr: "there is no directory ",
		},
		{
			name:       "a session that is not there",
			args:       []string{"attach", "zz"},
			wantCode:   1,
			wantStderr: "no such background session",
		},
		{
			name:       "no user home to keep the registry in",
			setup:      func(t *testing.T) { t.Setenv("KODE_HOME", ""); t.Setenv("HOME", "") },
			args:       []string{"agents", "--json"},
			wantCode:   1,
			wantStderr: "resolve user home dir",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newShellRig(t, "")
			if tc.setup != nil {
				tc.setup(t)
			}
			code, out, errOut := r.run(tc.args...)
			if code != tc.wantCode || out != "" || !strings.Contains(errOut, tc.wantStderr) {
				t.Errorf("kode %q ended with %d, said %q and %q; want %d and %q",
					tc.args, code, out, errOut, tc.wantCode, tc.wantStderr)
			}
		})
	}
}

// kode --bg starts a session in the directory it is given, with the limits of
// the user's config and those of the flags over them, and says how to go on
// with it. Nothing starts in a workspace the user has not trusted, and a config
// kode cannot read stops it before a session is made.
func TestStartingASessionFromTheShell(t *testing.T) {
	r := newShellRig(t, "agents:\n  limits:\n    steps: 5\n    input_tokens: 1000\n    output_tokens: 200\n")

	code, out, errOut := r.run("--bg", "--cwd", r.repo, "fix the login test")
	if code != 1 || out != "" || !strings.Contains(errOut, "Workspace not trusted: run kode agents in it on a terminal and say yes") {
		t.Fatalf("kode --bg in a workspace nobody trusted: %d, %q, %q", code, out, errOut)
	}
	if !r.s.store.Empty() {
		t.Fatal("a session was started in a workspace nobody trusted")
	}

	ws, err := config.ResolveWorkspace(r.repo, r.home)
	if err == nil {
		err = config.SaveWorkspaceTrust(ws)
	}
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut = r.run("--bg", "--cwd", r.repo, "--max-steps", "7", "--max-input-tokens", "4000", "--max-output-tokens", "900", "--max-time", "30m", "fix the login test")
	if code != 0 || errOut != "" {
		t.Fatalf("kode --bg ended with %d: %q, %q", code, out, errOut)
	}
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d sessions, %v", len(rows), err)
	}
	row := rows[0]
	for _, line := range []string{
		"started " + row.ID + " in the background: fix the login test",
		"it works in " + r.repo + " itself, without a copy: its edits and yours can collide",
		"  kode attach " + row.ID + "   open it",
		"  kode logs " + row.ID + "     what it said",
		"  kode stop " + row.ID + "     end it",
		"  kode agents          all of them",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("kode --bg did not say %q:\n%s", line, out)
		}
	}
	if row.Name != "fix the login test" || row.Prompt != "fix the login test" || row.State != fleet.Queued || row.Mode != "default" {
		t.Errorf("it started as %+v", row)
	}
	if row.Origin != r.repo || row.CWD != r.repo {
		t.Errorf("it works in %q, started for %q", row.CWD, row.Origin)
	}
	want := fleet.Limits{Steps: 7, InputTokens: 4000, OutputTokens: 900, Time: 30 * time.Minute}
	if row.Limits != want {
		t.Errorf("its limits are %+v, want %+v", row.Limits, want)
	}
	// The process it started is this test binary, which is no session and says so.
	log := filepath.Join(r.home, "fleet", row.ID, "log")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "the test binary is not kode") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the process of the session said nothing of itself in %s", log)
		}
	}

	// A config kode cannot read stops it before anything is made.
	if err := os.WriteFile(filepath.Join(r.home, "config.yaml"), []byte("agents:\n  limits:\n    steps: -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = r.run("--bg", "--cwd", r.repo, "another one")
	if code != 1 || out != "" || !strings.Contains(errOut, "agents.limits") {
		t.Errorf("kode --bg with a config it cannot read: %d, %q, %q", code, out, errOut)
	}
	if rows, err := r.s.store.List(t.Context()); err != nil || len(rows) != 1 {
		t.Errorf("%d sessions after it, %v", len(rows), err)
	}
}

// A session that gets a worktree of its own is told apart from one that works in
// the checkout the user has open.
func TestWhereABackgroundSessionSaysItWorks(t *testing.T) {
	// A session that is given a worktree is one of a repository with a commit,
	// which a unit test does not run git for.
	if got, want := placeNote(fleet.Session{}), "  it works in a copy of this folder, made from the last commit\n"; got != want {
		t.Errorf("a session of its own worktree says %q, want %q", got, want)
	}
	// A path that carries escape codes is shown as it is, not acted on.
	if got := placeNote(fleet.Session{CWD: "work\x1b[2Jrepo"}); strings.Contains(got, "\x1b") ||
		!strings.Contains(got, "without a copy: its edits and yours can collide") {
		t.Errorf("a session in place says %q", got)
	}
}

// kode logs says what the session did, what happened to it, and what its
// process said about itself, without the secrets in any of it.
func TestWhatKodeLogsShowsOfASession(t *testing.T) {
	r := newShellRig(t, "")
	// The conversation it had, kept in the directory it worked in.
	convo, err := r.app.Sessions.Save(t.Context(), memory.SaveSessionInput{
		ID: memory.NewUUIDv7(), CWD: r.repo, Name: "the login bug",
		History: []llm.Message{
			{Role: llm.RoleUser, Content: "fix the login test with sk-0123456789abcdef0123"},
			{Role: llm.RoleAssistant, Content: "Did: fix the login test"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	talked := r.add(fleet.Session{ID: "l1", Name: "the login bug", CWD: r.repo, SessionID: convo.ID,
		State: fleet.Completed, Summary: "Did: fix the login test"})
	// What its process said about itself, with a secret in it, and more of it
	// than kode prints.
	said := "LOGSTART\n" + strings.Repeat("x", maxLoggedBytes+50) + "\nhttps://user:pw@example.com/x sk-0123456789abcdef0123\nLOGEND\n"
	if err := os.MkdirAll(filepath.Join(r.home, "fleet", talked.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.home, "fleet", talked.ID, "log"), []byte(said), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := r.run("logs", talked.ID)
	if code != 0 || errOut != "" {
		t.Fatalf("kode logs ended with %d: %q, %q", code, out, errOut)
	}
	for _, want := range []string{
		"fix the login test", "Did: fix the login test",
		"the login bug · done · Did: fix the login test",
		"created", "mode default",
		"its process said:", "LOGEND", "[redacted]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("kode logs does not say %q:\n%s", want, tail(out, 2000))
		}
	}
	for _, secret := range []string{"sk-0123456789abcdef0123", "pw@example.com", "LOGSTART"} {
		if strings.Contains(out, secret) {
			t.Errorf("kode logs printed %q:\n%s", secret, tail(out, 2000))
		}
	}

	// A session whose process said nothing has nothing to add.
	quiet := r.add(fleet.Session{ID: "l2", Name: "a quiet one", CWD: r.repo, State: fleet.Completed, Summary: "Did: it"})
	code, out, errOut = r.run("logs", quiet.ID)
	if code != 0 || errOut != "" || !strings.Contains(out, "a quiet one · done · Did: it") || strings.Contains(out, "its process said") {
		t.Errorf("kode logs of a quiet session: %d, %q, %q", code, out, errOut)
	}

	// The directory it worked in is gone: kode says so instead of guessing.
	gone := filepath.Join(r.repo, "gone")
	lost := r.add(fleet.Session{ID: "l3", Name: "of a directory that is gone", Origin: gone, State: fleet.Completed})
	if code, out, errOut = r.run("logs", lost.ID); code != 1 || out != "" || !strings.Contains(errOut, "there is no directory ") {
		t.Errorf("kode logs of a directory that is gone: %d, %q, %q", code, out, errOut)
	}
}

// What kode stops, starts again, removes or opens from the shell it says, and
// what it cannot do it refuses.
func TestTheCommandsOnASessionFromTheShell(t *testing.T) {
	r := newShellRig(t, "")
	bob := r.add(fleet.Session{ID: "b1", Name: "bob", CWD: r.repo, State: fleet.Idle, Summary: "waiting for its next message"})

	// There is no terminal here to show a session on.
	if code, out, errOut := r.run("attach", bob.ID); code != 1 || out != "" || !strings.Contains(errOut, "kode attach needs a terminal") {
		t.Errorf("kode attach without a terminal: %d, %q, %q", code, out, errOut)
	}
	// A session with no process is told its turn is over, and that is all.
	if code, out, errOut := r.run("stop", bob.ID); code != 0 || errOut != "" || out != "bob does not run; it has stopped\n" {
		t.Errorf("kode stop of a session that does not run: %d, %q, %q", code, out, errOut)
	}
	if row := r.find(bob.ID); row.State != fleet.Idle || row.Summary != "waiting for its next message" {
		t.Errorf("kode stop changed a session that was in no turn: %+v", row)
	}

	// The directory of a session in a kode home that was damaged is in the way of
	// the process that would start it.
	carol := r.add(fleet.Session{ID: "b2", Name: "carol", CWD: r.repo, State: fleet.Idle})
	if err := os.MkdirAll(filepath.Join(r.home, "fleet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.home, "fleet", carol.ID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := r.run("respawn", carol.ID); code != 1 || out != "" || !strings.Contains(errOut, "create directory of session "+carol.ID) {
		t.Errorf("kode respawn of a session that cannot start: %d, %q, %q", code, out, errOut)
	}

	// A session with a process of its own is not taken off the list under it.
	dave := r.add(fleet.Session{ID: "b3", Name: "dave", CWD: r.repo, State: fleet.Working, Summary: "reading a.txt"})
	r.alive(dave.ID)
	if code, out, errOut := r.run("rm", dave.ID); code != 1 || out != "" || !strings.Contains(errOut, "dave still runs; stop it first") {
		t.Errorf("kode rm of a session that runs: %d, %q, %q", code, out, errOut)
	}

	// Off the list, and the conversation stays where it can be resumed.
	code, out, errOut := r.run("rm", bob.ID)
	if code != 0 || errOut != "" {
		t.Fatalf("kode rm ended with %d: %q, %q", code, out, errOut)
	}
	for _, want := range []string{"took bob off the list", "kode --cwd " + r.repo + " --resume " + memory.ShortSessionID(bob.SessionID), "still opens its conversation"} {
		if !strings.Contains(out, want) {
			t.Errorf("kode rm did not say %q: %q", want, out)
		}
	}
	if _, err := r.s.store.Find(t.Context(), bob.ID); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("kode rm left the session on the list: %v", err)
	}
}

// Who leaves a session with /quit is told what it is at, and not that one goes on which is done.
func TestWhatIsSaidOfASessionThatIsLeft(t *testing.T) {
	t.Parallel()
	for state, want := range map[fleet.State]string{
		fleet.Working: "bob goes on working in the background", fleet.Queued: "bob is queued, and waits in the background", fleet.NeedsInput: "bob needs you, and waits in the background",
		fleet.Completed: "bob is done, and stays on the list of kode agents", fleet.Idle: "bob has stopped, and stays on the list of kode agents",
	} {
		if got := leftBehindAs(fleet.Session{Name: "bob"}, state); got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
	}
}

// kode attach without a name opens the one session that can be meant, and the list when there are
// several.
func TestAttachWithoutANameFindsTheSession(t *testing.T) {
	r := newShellRig(t, "")
	t.Chdir(r.repo)
	meant := func(want string) {
		t.Helper()
		row, ok, err := r.s.onlyOne(t.Context())
		if err != nil || ok != (want != "") || row.ID != want {
			t.Errorf("it is %q, %v, %v; want %q", row.ID, ok, err, want)
		}
	}
	if code, _, errOut := r.run("attach"); code != 1 || !strings.Contains(errOut, "there is no session in the background") {
		t.Errorf("without a session: %d, %q", code, errOut)
	}
	elsewhere := t.TempDir()
	r.add(fleet.Session{ID: "a1", Name: "far away", Origin: elsewhere, CWD: elsewhere})
	meant("a1")
	r.add(fleet.Session{ID: "a2", Name: "one", CWD: r.repo})
	meant("a2")
	if code, _, errOut := r.run("attach"); code != 1 || !strings.Contains(errOut, "kode attach needs a terminal") {
		t.Errorf("with one session: %d, %q", code, errOut)
	}
	r.add(fleet.Session{ID: "a3", Name: "two", CWD: r.repo})
	meant("")
	if code, _, errOut := r.run("attach"); code != 1 || !strings.Contains(errOut, "kode agents needs a terminal") {
		t.Errorf("with two sessions: %d, %q", code, errOut)
	}
	if err := r.s.store.Launched(t.Context(), "a3"); err != nil { // it starts, so it goes on
		t.Fatal(err)
	}
	meant("a3")
	if code, _, errOut := r.run("stop"); code != 2 || !strings.Contains(errOut, "usage: kode stop <id or name>") {
		t.Errorf("kode stop alone: %d, %q", code, errOut)
	}
}

// What kode agents --json prints is what a script reads: the sessions that work
// or wait, or with --all every one, each saying whether its process is there.
func TestTheSessionsAScriptReads(t *testing.T) {
	r := newShellRig(t, "")
	done := r.add(fleet.Session{ID: "j1", Name: "done one", CWD: r.repo, State: fleet.Completed, Summary: "Did: it"})
	waiting := r.add(fleet.Session{ID: "j2", Name: "waiting one", CWD: r.repo, State: fleet.NeedsInput,
		Waiting: fleet.WaitQuestion, Summary: "Retry on 429?", Result: "",
		Question: &fleet.Question{ID: "q1", Parts: []fleet.QuestionPart{{Text: "Retry on 429?"}}}})
	r.alive(waiting.ID)

	list := func(args ...string) []map[string]any {
		t.Helper()
		code, out, errOut := r.run(args...)
		if code != 0 || errOut != "" {
			t.Fatalf("kode %q ended with %d: %q, %q", args, code, out, errOut)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		return rows
	}
	if open := list("agents", "--json"); len(open) != 1 || open[0]["id"] != waiting.ID {
		t.Errorf("without --all it prints %v, want the session that waits", open)
	}
	all := list("agents", "--json", "--all")
	if len(all) != 2 {
		t.Fatalf("with --all it prints %v", all)
	}
	byID := map[string]map[string]any{}
	for _, row := range all {
		byID[row["id"].(string)] = row
	}
	if row := byID[done.ID]; row["state"] != "completed" || row["process"] != "exited" || row["waitingFor"] != nil {
		t.Errorf("the session that is done is %v", row)
	}
	if row := byID[waiting.ID]; row["state"] != "needs_input" || row["waitingFor"] != "question" || row["summary"] != "Retry on 429?" {
		t.Errorf("the session that waits is %v", row)
	}

	// Of a directory, only the sessions that were started in it or below it.
	elsewhere := filepath.Join(r.repo, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	below := r.add(fleet.Session{ID: "j3", Name: "below it", CWD: elsewhere, State: fleet.NeedsInput, Waiting: fleet.WaitQuestion, Summary: "Which one?"})
	r.alive(below.ID)
	if rows := list("agents", "--json", "--cwd", elsewhere); len(rows) != 1 || rows[0]["id"] != below.ID {
		t.Errorf("in %s it prints %v, want the one started there", elsewhere, rows)
	}
}

// A session moved to the background from a terminal opens the list of every
// session afterwards, and without a terminal kode says what it cannot do.
func TestTheListOpensAfterASessionMovesToTheBackground(t *testing.T) {
	r := newShellRig(t, "")
	after := &afterwards{view: true, session: "s1"}
	var out bytes.Buffer
	err := viewAfterwards(t.Context(), cliOptions{HomeDir: r.home, CWD: r.repo, after: after}, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(err.Error(), "kode agents needs a terminal") || out.Len() != 0 {
		t.Errorf("the list after a move without a terminal: %v, %q", err, out.String())
	}
	t.Setenv("KODE_HOME", "")
	t.Setenv("HOME", "")
	if err := viewAfterwards(t.Context(), cliOptions{HomeDir: r.home, CWD: r.repo, after: after}, strings.NewReader(""), &out); err == nil ||
		!strings.Contains(err.Error(), "resolve user home dir") {
		t.Errorf("the list after a move without a user home: %v", err)
	}
}

// An attached screen hears that the terminal has another size, and nothing
// after it has stopped watching.
func TestAResizedTerminalIsPassedOn(t *testing.T) {
	resized, stop := watchResizes()
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	select {
	case <-resized:
	case <-time.After(30 * time.Second):
		t.Fatal("a resize of the terminal did not arrive")
	}
	// A resize that nobody has taken yet is not queued up behind another one.
	for range 4 {
		if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-resized:
	case <-time.After(30 * time.Second):
		t.Error("a resize of the terminal was dropped although none was waiting")
	}
	stop()
	// Nor is one that came right before the end, or after it.
	for range 200 {
		resized, stop := watchResizes()
		if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
			t.Fatal(err)
		}
		stop()
		if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
			t.Fatal(err)
		}
		select {
		case <-resized:
			t.Fatal("a resize was passed on after the watch had stopped")
		case <-time.After(time.Millisecond):
		}
	}
}

// tail is the end of a long output, for a failure message.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}
