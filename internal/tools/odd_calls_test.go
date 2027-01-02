package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A call without content is a mistake of the model and must not empty the file.
func TestWriteFileWithoutContentChangesNothing(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "notes.md", "keep these words\n")
	execToolOK(t, reg, "read_file", map[string]any{"path": "notes.md"})
	for _, args := range []map[string]any{{"path": "notes.md"}, {"path": "notes.md", "content": nil}, {"path": "notes.md", "contents": "x"}} {
		out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, args))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "content is required") {
			t.Errorf("%v: %+v, %v", args, out, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "notes.md")); err != nil || string(got) != "keep these words\n" {
		t.Errorf("the file holds %q, %v", got, err)
	}
	execToolOK(t, reg, "write_file", map[string]any{"path": "notes.md", "content": ""})
}

// Other agents call the arguments otherwise, and models send those names by habit. A hook
// sees the names of kode.
func TestFileToolsTakeTheNamesOfOtherAgents(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "guard", Command: []string{"guard"}}}
	var judged []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			judged = append(judged, string(spec.Stdin))
			return procgroup.Result{}, nil
		}
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "f", numbered())
	for _, tc := range []struct {
		args              map[string]any
		label, has, hasNo string
	}{
		{map[string]any{"file_path": "f", "offset": 30, "limit": 2}, "read_file f:30-31", "31\tline 31\n... [69 more", "line 29"},
		{map[string]any{"file_path": "f", "offset": "99"}, "read_file f:99-", "100\tline 100", "line 98"},
		{map[string]any{"path": "f", "limit": 3}, "read_file f:1-3", "3\tline 3\n... [97 more", "line 4\n"},
		{map[string]any{"path": "f", "start_line": 7, "end_line": 7, "offset": 30}, "read_file f:7-7", "7\tline 7\n", "line 30"},
	} {
		if _, label := reg.Risk("read_file", mustJSON(t, tc.args)); label != tc.label {
			t.Errorf("%v is shown as %q", tc.args, label)
		}
		if out := execToolOK(t, reg, "read_file", tc.args); !strings.Contains(out.Content, tc.has) || strings.Contains(out.Content, tc.hasNo) {
			t.Errorf("%v reads\n%s", tc.args, out.Content)
		}
	}
	execToolOK(t, reg, "write_file", map[string]any{"file_path": "g", "content": "x"})
	for _, call := range judged {
		if !strings.Contains(call, `"path":"`) || strings.Contains(call, "file_path") {
			t.Errorf("the hook was asked about %s", call)
		}
	}
	if len(judged) != 5 {
		t.Errorf("the hook was asked %d times", len(judged))
	}
}

// Of a file too big to read a mention shows the start, and does not say of lines
// further down that they do not exist.
func TestAMentionOfLinesDeepInAHugeFileSaysHowToReadThem(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "huge.log", strings.Repeat(strings.Repeat("x", 100)+"\n", 105_000))
	exp := reg.ExpandMentions(t.Context(), "explain @huge.log#L50000-50002 please")
	if len(exp.Notices) != 1 || exp.Notices[0].Refused || strings.Contains(exp.Notices[0].Detail, "0 lines") {
		t.Errorf("notices = %+v", exp.Notices)
	}
	if strings.Contains(exp.Prompt, "past EOF") || !strings.Contains(exp.Prompt, "sed -n reads them") {
		t.Errorf("the model is told\n%s", exp.Prompt)
	}
}

func TestACutLineSaysHowMuchOfItIsShown(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	// The third byte of the letter is the first one over the limit.
	writeWorktreeFile(t, env.ws.WorktreeRoot, "wide.txt", strings.Repeat("a", 1998)+"\u1ebf"+strings.Repeat("b", 50)+"\n")
	if out := execToolOK(t, reg, "read_file", map[string]any{"path": "wide.txt"}); !strings.Contains(out.Content, "[line truncated: 1998 of 2051 bytes shown]") {
		t.Errorf("read_file says %q", out.Content[len(out.Content)-80:])
	}
}

// Numbers far over a limit mean the limit.
func TestHugeWaitsAreTheLongestOnes(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	var left time.Duration
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(ctx context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			end, _ := ctx.Deadline()
			left = time.Until(end)
			return procgroup.Result{Stdout: []byte("ok\n")}, ctx.Err()
		}
	})
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "go test ./...", "timeout_ms": 10_000_000_000_000}))
	if err != nil || out.IsError || left < 9*time.Minute {
		t.Errorf("the command had %s: %+v, %v", left, out, err)
	}

	_, bg, ctx := newBackgroundTestRegistry(t, "auto", 0, nil, &fakeApprover{interactive: true})
	if out, err := bg.Execute(ctx, "bash", mustJSON(t, map[string]any{"command": "go test ./...", "run_in_background": true})); err != nil || out.IsError {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err = bg.Execute(ctx, "bash_output", mustJSON(t, map[string]any{"id": "bg_1", "filter": "^WARN", "wait_seconds": 10_000_000_000}))
	if err != nil || !strings.Contains(out.Content, "WARN slow query") {
		t.Errorf("it did not wait for the line: %+v, %v", out, err)
	}
}

// A check that may use the network keeps it when a rule of the user allows its
// command, so that nobody is asked.
func TestACheckKeepsTheNetworkItMayUse(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits") // its rules allow "go test"
	var got *sandbox.Policy
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
			got = policy
			return procgroup.Result{}, nil
		}
	})
	for _, network := range []bool{true, false} {
		check := tools.CheckCommand{Command: "go test ./...", Workspace: env.ws, Network: network, Timeout: time.Minute, Asker: &tools.AgentContext{Name: "checks", IsSubagent: true, Authorizer: env.authorizer}}
		if _, _, err := reg.RunCheck(t.Context(), check); err != nil || got == nil || got.AllowNetwork != network {
			t.Errorf("network %v: %+v, %v", network, got, err)
		}
	}

	// One that has to ask for it needs somebody who can say yes.
	check := tools.CheckCommand{Command: "go test ./...", Workspace: env.ws, AsksNetwork: "it opens a port", Timeout: time.Minute, Asker: &tools.AgentContext{Name: "main", Authorizer: env.authorizer}}
	got = nil
	if _, _, err := reg.RunCheck(t.Context(), check); err == nil || got != nil {
		t.Errorf("it ran without an answer: %+v, %v", got, err)
	}
}

func TestWhichFailuresAskForTheNetwork(t *testing.T) {
	t.Parallel()
	for output, want := range map[string]bool{
		"httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: operation not permitted":                 true,
		"--- FAIL: TestSum (0.00s)\n    sum_test.go:9: got 3, want 4\nFAIL":                                        false,
		"dial tcp 127.0.0.1:9: connect: operation not permitted\n" + strings.Repeat("ok  shop/orders 0.1s\n", 400): true,
	} {
		if got := tools.OfflineFailure(output); (got != "") != want {
			t.Errorf("%.200q: %q", output, got)
		}
	}
}

// deniedKeyEnv is a session whose workspace has key.pem, which deny_paths forbids, and
// that may write in the added directory lib.
func deniedKeyEnv(t *testing.T, hooks config.HooksConfig) (env *testSuiteEnv, key, lib string) {
	t.Helper()
	env = setupTestSuiteEnv(t, "auto")
	lib = filepath.Join(filepath.Dir(env.ws.WorktreeRoot), "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	env.ws.AddedDirs, env.cfg.Permissions.DenyPaths, env.cfg.ProjectHooks = []string{lib}, []string{"*.pem"}, hooks
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: env.cfg.Permissions, WorktreeRoot: env.ws.WorktreeRoot, AddedDirs: env.ws.AddedDirs, HomeKodeDir: env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath, SandboxAvailable: true,
		SandboxTmpDir: env.ws.SandboxTmpDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.authorizer = auth
	writeWorktreeFile(t, env.ws.WorktreeRoot, "key.pem", "SECRET\n")
	return env, filepath.Join(env.ws.WorktreeRoot, "key.pem"), lib
}

// Hooks of a repository are trusted once, and nobody sees what they read. Checks and
// hooks work where the session does.
func TestHooksAndChecksSeeWhatCommandsSee(t *testing.T) {
	t.Parallel()
	env, key, lib := deniedKeyEnv(t, config.HooksConfig{
		PostEdit:   []config.PostEditHook{{Name: "format", Glob: "*.go", Command: []string{"format", "{file}"}}},
		PreToolUse: []config.LifecycleHook{{Name: "guard", Matcher: "write_file", Command: []string{"guard"}}},
	})
	seen := map[string]*sandbox.Policy{}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			seen[filepath.Base(spec.Path)] = p
			return procgroup.Result{}, nil
		}
		o.Approver = &fakeApprover{interactive: true, onHooks: func(ui.ProjectHooksPrompt) (bool, error) { return true, nil }}
	})
	execToolOK(t, reg, "write_file", map[string]any{"path": "a.go", "content": "package a\n"})
	for name, writes := range map[string][]string{"format": {lib}, "guard": nil} {
		if p := seen[name]; p == nil || !slices.Contains(p.DenyReadPaths, key) || !slices.Equal(p.AddedDirs, writes) {
			t.Errorf("the hook %s runs with %+v", name, p)
		}
	}
	clear(seen)
	if _, _, err := reg.RunCheck(t.Context(), tools.CheckCommand{Command: "make", Workspace: env.ws, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	for _, p := range seen {
		if p == nil || !slices.Equal(p.AddedDirs, []string{lib}) {
			t.Errorf("the check runs with %+v", p)
		}
	}
}

// A second name of a file of ~/.kode in the workspace is still a file of ~/.kode.
func TestGrepReadsNoFileOfKodesUnderAnotherName(t *testing.T) {
	t.Parallel()
	env, reg := newEdgeRegistry(t)
	secret := filepath.Join(env.ws.HomeDir, "MEMORY.md")
	if err := os.WriteFile(secret, []byte("a secret word\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(env.ws.WorktreeRoot, "leak.md")); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFile(t, env.ws.WorktreeRoot, "own.md", "no secret here\n")
	if err := os.Link(filepath.Join(env.ws.WorktreeRoot, "own.md"), filepath.Join(env.ws.WorktreeRoot, "own-too.md")); err != nil {
		t.Fatal(err)
	}
	out := execToolOK(t, reg, "grep", map[string]any{"pattern": "secret"})
	if strings.Contains(out.Content, "a secret word") || strings.Count(out.Content, "no secret here") != 2 {
		t.Errorf("grep shows\n%s", out.Content)
	}
}

// Only a command that does nothing but view processes sees them.
func TestWhoSeesTheProcessesOfTheMachine(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	var got *sandbox.Policy
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			got = p
			return procgroup.Result{}, nil
		}
	})
	for command, want := range map[string]bool{
		"ps aux": true, "ps aux | sort -nrk 3 | head": true, "echo x; ps -A": true, "top -l 1 | head": true, "lsof -nP -iTCP -sTCP:LISTEN": true, "(ps)": true, "pgrep -fl node": true,
		"ps aux; ls -l | sed -n 1p x": false, "ls": false, "cat maps top.txt": false, "echo tops": false, "go test ./...": false,
	} {
		got = nil
		if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command})); err != nil || got == nil || got.SeeProcesses != want {
			t.Errorf("%q: %+v, %v, policy %+v", command, out, err, got)
		}
	}
}

// What the sandbox closes to a program is told, as the program itself says
// nothing, or that there is nothing.
func TestAnEmptyAnswerOfABlindCommandIsExplained(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte("0\n")}, nil
		}
	})
	for command, want := range map[string]string{
		"diskutil list": "answering diskutil,", "date; mdfind -count x": "answering mdfind,",
		"ifconfig en0": `"network": true`, "arp -a | head": `"network": true`,
		"grep route x.txt": "", "echo diskutil list": "",
	} {
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
		if err != nil || out.IsError || strings.Contains(out.Content, "[") != (want != "") || !strings.Contains(out.Content, want) {
			t.Errorf("%q: %+v, %v; want %q", command, out, err, want)
		}
	}
}

// ps beside another program stays in the sandbox, which macOS words as if ps were forbidden.
func TestWhyPsDoesNotRunIsExplained(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{ExitCode: 126, Stderr: []byte("zsh:1: operation not permitted: ps\n")}, nil
		}
	})
	for command, want := range map[string]bool{"f() { ps aux; }; f": true, "ls -l; ps aux": false, "ps aux": false} {
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
		if err != nil || strings.Contains(out.Content, "in a command that does nothing else") != want {
			t.Errorf("%q: %+v, %v; want it explained: %v", command, out, err, want)
		}
	}
}

// A test may open a port in a command without network. A server that goes on in the
// background has to be reached by later commands, and so has no network of its own.
func TestWhichCommandsHaveALoopbackOfTheirOwn(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	var got *sandbox.Policy
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			got = p
			return procgroup.Result{ExitCode: 1, Stderr: []byte("dial tcp 127.0.0.1:5432: connect: connection refused")}, nil
		}
	})
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "go test ./..."}))
	if err != nil || got == nil || !got.PrivateLoopback || got.AllowNetwork {
		t.Errorf("a test runs with %+v: %v", got, err)
	}
	if !strings.Contains(out.Content, `"network": true`) {
		t.Errorf("nothing says why the server of this machine does not answer: %s", out.Content)
	}
}

// Models write to /tmp by habit, which is closed: such a command runs with the
// temporary directory of the project in its place, and says so.
func TestACommandForTmpRunsInTheTmpDirOfTheProject(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	if err := os.MkdirAll(env.ws.SandboxTmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var ran string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			ran = strings.Join(append([]string{spec.Path}, spec.Args...), " ")
			return procgroup.Result{}, nil
		}
	})
	inside := env.ws.SandboxTmpDir + "/kode-none-"
	there, err := os.MkdirTemp("/tmp", "kode-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(there) })
	if err := os.WriteFile(inside+"r.txt", []byte("left by a command\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command, wants string
		moved          bool
	}{
		{"cat > /tmp/kode-none-a.py <<'EOF'\nopen('/tmp/kode-none-b')\nEOF\ncat /tmp/kode-none-a.py", inside + "a.py <<'EOF'\nopen('" + inside + "b')\nEOF\ncat " + inside + "a.py", true},
		{"go build -o=/private/tmp/kode-none-c .", "-o=" + inside + "c .", true},
		{"grep -rn '/tmp/kode-none-a' .", " /tmp/kode-none-a", false},
		{"echo x > " + there + "/y", "", false}, // it is somebody's
		{"ls && cat /tmp/kode-none-r.txt", inside + "r.txt", true},
		{"cat </tmp/kode-none-r.txt", "<" + inside + "r.txt", true},
		// Text stays what it is, also when there is such a file.
		{"echo see /tmp/kode-none-r.txt", "see /tmp/kode-none-r.txt", false},
		{"grep -rn /tmp/kode-none-r.txt .", "-rn /tmp/kode-none-r.txt .", false},
		{"git commit -m 'read /tmp/kode-none-r.txt'", "'read /tmp/kode-none-r.txt'", false},
		{"cat > notes.md <<'EOF'\nsee /tmp/kode-none-r.txt\nEOF", "\nsee /tmp/kode-none-r.txt\n", false},
		{"cat > notes.md <<'EOF' && cat /tmp/kode-none-r.txt\nsee /tmp/kode-none-r.txt\nEOF", "cat " + inside + "r.txt\nsee /tmp/kode-none-r.txt\n", true},
		{"echo \"$(cat /tmp/kode-none-r.txt)\"", "$(cat " + inside + "r.txt)", true},
	} {
		ran = ""
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": tc.command}))
		if err != nil || !strings.Contains(ran, tc.wants) || (tc.wants == "") != (ran == "") || strings.Contains(out.Content, "/tmp is closed") != tc.moved {
			t.Errorf("%q ran as %q: %+v, %v", tc.command, ran, out, err)
		}
	}
	// Nobody is there to say yes, so it did not run.
	if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "python3 /tmp/kode-none-r.txt"})); err != nil || !out.IsError || strings.Contains(out.Content, "This one ran") {
		t.Errorf("without a yes: %+v, %v", out, err)
	}
	if out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "/tmp/kode-none-r.txt"})); err != nil || !strings.Contains(out.Content, "left by a command") {
		t.Errorf("read_file: %+v, %v", out, err)
	}
}
