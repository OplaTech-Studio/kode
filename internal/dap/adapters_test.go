package dap_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
)

func (e *dapEnv) install(t *testing.T, binaries ...string) {
	t.Helper()
	for _, name := range binaries {
		if err := os.WriteFile(filepath.Join(e.safeBin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *dapEnv) write(t *testing.T, rel, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(e.repoDir, rel)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(content), mode)); err != nil {
		t.Fatal(err)
	}
}

const elf = "\x7fELF\x02\x01\x01"

// Which adapter debugs a target follows from the target, and each is told to
// launch it in its own words.
func TestTheTargetChoosesTheAdapter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, args string
		installed  []string
		binary     string // the adapter that is started, or
		refusal    string // why none is
		launch     map[string]any
	}{
		{"a Go package", `{"program":"."}`, nil, "dlv", "", map[string]any{"mode": "debug", "program": "."}},
		{"a directory without sources", `{"program":"empty"}`, nil, "dlv", "", map[string]any{"program": "./empty"}},
		{"a Python script", `{"program":"py/app.py","args":["-x","1"]}`, []string{"debugpy-adapter", "python3"}, "debugpy-adapter", "",
			map[string]any{"program": "REPO/py/app.py", "cwd": "REPO", "args": []any{"-x", "1"}, "python": []any{"python3"}}},
		{"a Python script without the console script", `{"program":"py/app.py"}`, []string{"python3"}, "python3", "", nil},
		{"Python tests", `{"test":"py","args":["-k","one"]}`, []string{"debugpy-adapter"}, "debugpy-adapter", "",
			map[string]any{"module": "pytest", "args": []any{"py", "-k", "one"}, "program": nil}},
		{"Python without an adapter", `{"program":"py/app.py"}`, nil, "", "debugpy-adapter not found in PATH; python3 not found in PATH", nil},
		{"a native executable", `{"program":"out/tool","args":["a"]}`, []string{"lldb-dap"}, "lldb-dap", "",
			map[string]any{"program": "REPO/out/tool", "args": []any{"a"}}},
		{"C source", `{"program":"out/tool.c"}`, []string{"lldb-dap"}, "", "out/tool.c is not an executable: compile it", nil},
		{"a binary without the executable bit", `{"program":"out/data"}`, []string{"lldb-dap"}, "", "no debug adapter for out/data", nil},
		{"a script without an extension", `{"program":"out/script"}`, []string{"lldb-dap"}, "", "no debug adapter for out/script", nil},
		{"text", `{"program":"notes.md"}`, []string{"lldb-dap"}, "", "no debug adapter for notes.md", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.write(t, "empty/README", "", 0o600)
			env.write(t, "py/app.py", "x = 1\n", 0o600)
			env.write(t, "notes.md", "# notes\n", 0o600)
			env.write(t, "out/tool", elf, 0o700)
			env.write(t, "out/tool.c", "int main(void) { return 0; }\n", 0o600)
			env.write(t, "out/data", elf, 0o600)
			env.write(t, "out/script", "#!/bin/sh\n", 0o700)
			env.install(t, tc.installed...)
			launched := make(chan map[string]any, 1)
			env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
				if cmd == "launch" {
					var launch map[string]any
					_ = json.Unmarshal(args, &launch)
					launched <- launch
				}
				peer.defaultHandle(cmd)
			}
			reg := env.newRegistry(t, env.newManager(t, ""))
			tool := json.RawMessage(tc.args)
			out, err := reg.Execute(context.Background(), "debug_start", tool)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refusal != "" {
				if !out.IsError || !strings.Contains(out.Content, tc.refusal) || env.spawned.Load() != 0 {
					t.Fatalf("output: %+v, adapters started: %d", out, env.spawned.Load())
				}
				return
			}
			if out.IsError {
				t.Fatal(out.Content)
			}
			if got := filepath.Base(env.lastBin.Load().(string)); got != tc.binary {
				t.Errorf("started %s, want %s", got, tc.binary)
			}
			launch := <-launched
			for key, want := range tc.launch {
				got, _ := json.Marshal(launch[key])
				wanted, _ := json.Marshal(want)
				if string(got) != strings.ReplaceAll(string(wanted), "REPO", env.ws.WorktreeRoot) {
					t.Errorf("launch %s = %s, want %s", key, got, wanted)
				}
			}
		})
	}
}

// A rule about running a script holds for running it under the debugger.
func TestRulesForTheCommandHoldForTheDebugger(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ rule, args string }{
		{"python3 app.py", `{"program":"app.py"}`},
		{"go", `{"program":"."}`},
		{"go run", `{"program":"."}`},
		{"go build", `{"program":"main.go"}`},
		{"pytest", `{"test":"app.py"}`},
		{"node", `{"program":"app.js"}`},
		{"./tool", `{"program":"tool","args":["--now"]}`},
		{"debugpy", `{"program":"app.py"}`},
		{"go test calc/calc_test.go", `{"test":"calc/calc_test.go"}`}, // the package is tested, and the rule names the file
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.write(t, "app.py", "x = 1\n", 0o600)
			env.write(t, "app.js", "let x\n", 0o600)
			env.write(t, "tool", elf, 0o700)
			env.write(t, "calc/calc_test.go", "package calc\n", 0o600)
			env.install(t, "debugpy-adapter", "js-debug-adapter", "lldb-dap")
			perms := config.DefaultConfig().Permissions
			perms.DefaultMode, perms.DenyCommands = string(agent.ModeAuto), []string{tc.rule}
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: perms, WorktreeRoot: env.ws.WorktreeRoot, HomeKodeDir: env.ws.HomeDir, SandboxAvailable: true})
			if err != nil {
				t.Fatal(err)
			}
			env.auth = auth
			out, err := env.newRegistry(t, env.newManager(t, "")).Execute(context.Background(), "debug_start", json.RawMessage(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			if !out.IsError || !strings.Contains(out.Content, "denied by policy") || env.spawned.Load() != 0 {
				t.Fatalf("output: %+v, adapters started: %d", out, env.spawned.Load())
			}
		})
	}
}

// parentTransport is an adapter's first connection; each further one is served
// by the handler of the target's session.
type parentTransport struct {
	net.Conn
	dial func() (io.ReadWriteCloser, error)
}

func (p parentTransport) DialChild(context.Context) (io.ReadWriteCloser, error) { return p.dial() }

type childAdapter struct {
	env          *dapEnv
	root, target func(cmd string, args json.RawMessage, peer *fakeDAPPeer)
	mu           sync.Mutex
	cmds         []string
	rootPeer     *fakeDAPPeer
}

func (a *childAdapter) serve(name string, handle func(string, json.RawMessage, *fakeDAPPeer)) (net.Conn, *fakeDAPPeer) {
	client, server := net.Pipe()
	peer := &fakeDAPPeer{conn: server, reader: bufio.NewReader(server)}
	go peer.serve(func(cmd string, args json.RawMessage) {
		a.mu.Lock()
		a.cmds = append(a.cmds, name+" "+cmd)
		a.mu.Unlock()
		if handle == nil {
			peer.defaultHandle(cmd)
			return
		}
		handle(cmd, args, peer)
	})
	return client, peer
}

func (a *childAdapter) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.cmds)
}

func (a *childAdapter) registry(t *testing.T) *breakEnv {
	t.Helper()
	a.env.write(t, "app.js", "let x = 1\nx++\n", 0o600)
	a.env.install(t, "js-debug-adapter")
	mgr, err := dap.NewManager(dap.ManagerOptions{
		Config: config.DefaultConfig(), Workspace: a.env.ws, WorkspaceRoot: a.env.wsRoot, Authorizer: a.env.auth,
		Approver: a.env.approver, SearchPath: a.env.safeBin, CallWait: 400 * time.Millisecond, LaunchWait: 800 * time.Millisecond,
		Starter: func(context.Context, context.Context, dap.ResolvedAdapter, config.WorkspacePaths, []string) (io.ReadWriteCloser, error) {
			conn, peer := a.serve("root", a.root)
			a.rootPeer = peer
			return parentTransport{conn, func() (io.ReadWriteCloser, error) {
				child, _ := a.serve("target", a.target)
				return child, nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return &breakEnv{dapEnv: a.env, reg: a.env.newRegistry(t, mgr)}
}

func (p *fakeDAPPeer) request(command string, args any) {
	p.sendJSON(map[string]any{"seq": p.seq.Add(1), "type": "request", "command": command, "arguments": args})
}

// asksForChild answers launch as js-debug does: the target's session is asked for
// once the first is configured.
func asksForChild(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
	if cmd != "configurationDone" {
		peer.defaultHandle(cmd)
		return
	}
	peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
	peer.event("output", map[string]any{"category": "stdout", "output": "from the root\n"})
	peer.request("startDebugging", map[string]any{"request": "launch", "configuration": map[string]any{"__pendingTargetId": "t1"}})
}

func TestTheTargetsOwnSessionIsTheOneDebugged(t *testing.T) {
	t.Parallel()
	a := &childAdapter{env: newDAPEnv(t, agent.ModeAuto, true), root: asksForChild}
	configured := make(chan string, 1)
	a.target = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "launch":
			configured <- string(args)
		case "setBreakpoints":
			// Not placed until the file is loaded.
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"breakpoints": []map[string]any{{"id": 7, "verified": false}}})
			return
		case "continue":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("terminated", map[string]any{})
			a.rootPeer.event("output", map[string]any{"category": "stdout", "output": "last words\n"})
			a.rootPeer.event("terminated", map[string]any{})
			return
		}
		peer.defaultHandle(cmd)
	}
	env := a.registry(t)
	env.ok(t, "debug_break", `{"file":"app.js","line":2}`, "queued")
	env.ok(t, "debug_start", `{"program":"app.js"}`, "from the root")
	if got := <-configured; got != `{"__pendingTargetId":"t1"}` {
		t.Errorf("the target's session was launched with %s", got)
	}
	env.ok(t, "debug_break", `{"action":"list"}`, "app.js:2 (not verified by the adapter)")
	env.ok(t, "debug_eval", `{"expr":"x"}`, "42")
	env.ok(t, "debug_continue", `{}`, "last words")
	seen := a.seen()
	for _, want := range []string{"target setBreakpoints", "target evaluate", "target continue", "target disconnect"} {
		if !slices.Contains(seen, want) {
			t.Errorf("no %q in %q", want, seen)
		}
	}
	if slices.Contains(seen, "root evaluate") || slices.Contains(seen, "root continue") {
		t.Errorf("the first session was debugged: %q", seen)
	}
	env.refused(t, "debug_continue", `{}`, "no active debug session")
}

func TestABreakpointIsVerifiedWhenItsFileIsLoaded(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "setBreakpoints" {
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"breakpoints": []map[string]any{{"id": 7, "verified": false}}})
			return
		}
		if cmd == "configurationDone" {
			peer.event("breakpoint", map[string]any{"reason": "changed", "breakpoint": map[string]any{"id": 7, "verified": true}})
		}
		peer.defaultHandle(cmd)
	}
	mgr := env.newManager(t, "")
	b := &breakEnv{dapEnv: env, reg: env.newRegistry(t, mgr)}
	b.ok(t, "debug_break", `{"file":"main.go","line":4}`, "queued")
	b.ok(t, "debug_start", `{"program":"."}`, "paused")
	if out := b.call(t, "debug_break", `{"action":"list"}`); strings.Contains(out.Content, "not verified") {
		t.Errorf("list: %s", out.Content)
	}
	if bps := mgr.Status().Breakpoints; len(bps) != 1 || !bps[0].Verified {
		t.Errorf("status: %+v", bps)
	}
}

func TestATargetSessionThatNeverBegins(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		root func(string, json.RawMessage, *fakeDAPPeer)
		want string
	}{
		"the program ends first": {func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			peer.defaultHandle(cmd)
			if cmd == "configurationDone" {
				peer.event("output", map[string]any{"category": "stderr", "output": "no such module\n"})
				peer.event("terminated", map[string]any{})
			}
		}, "ended before it could be debugged"},
		"the adapter never asks": {nil, "did not start"},
		"it asks for something else": {func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
			peer.defaultHandle(cmd)
			if cmd == "configurationDone" {
				peer.request("startDebugging", map[string]any{"request": "exec", "configuration": map[string]any{}})
				peer.request("runInTerminal", map[string]any{"args": []string{"touch", "x"}})
			}
		}, "did not start"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := &childAdapter{env: newDAPEnv(t, agent.ModeAuto, true), root: tc.root}
			env := a.registry(t)
			env.refused(t, "debug_start", `{"program":"app.js"}`, tc.want)
			env.refused(t, "debug_stack", `{}`, "no active debug session")
			if slices.ContainsFunc(a.seen(), func(s string) bool { return strings.HasPrefix(s, "target ") }) {
				t.Errorf("a second session was opened: %q", a.seen())
			}
		})
	}
}

// An adapter for one session gets no second one, whatever it asks for.
func TestOnlyAdaptersWithChildSessionsGetOne(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = asksForChild
	b := &breakEnv{dapEnv: env, reg: env.newRegistry(t, env.newManager(t, ""))}
	b.ok(t, "debug_start", `{"program":"."}`, "still running")
	if n := env.spawned.Load(); n != 1 {
		t.Errorf("%d connections", n)
	}
}

// The main session and its task worktrees share one scratch directory: a
// program compiled to the same place would be the one another session debugs.
func TestEveryGoLaunchCompilesToItsOwnFile(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, allCaps)
	next := env.handler
	seen := map[string]bool{}
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "launch" {
			var launch struct{ Output string }
			_ = json.Unmarshal(args, &launch)
			seen[launch.Output] = true
			if err := os.WriteFile(launch.Output, nil, 0o600); err != nil {
				t.Error(err)
			}
		}
		next(cmd, args, peer)
	}
	if err := os.MkdirAll(env.ws.SandboxTmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		env.ok(t, "debug_start", `{"program":"."}`, "paused")
	}
	if err := env.mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Errorf("two launches compiled to %v", seen)
	}
	for path := range seen {
		if filepath.Dir(path) != env.ws.SandboxTmpDir {
			t.Errorf("compiled to %s", path)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s is left", path)
		}
	}
}

// A test is named as for go test: by its file, and with -run. Delve would build the file alone,
// without the code under test, and the test binary knows its flags by other names.
func TestAGoTestIsStartedAsGoTestWould(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, allCaps)
	env.write(t, "calc/calc_test.go", "package calc\n", 0o600)
	next := env.handler
	type launched struct {
		Program string
		Args    []string
	}
	starts := make(chan launched, 1)
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "launch" {
			var l launched
			_ = json.Unmarshal(args, &l)
			starts <- l
		}
		next(cmd, args, peer)
	}
	for args, want := range map[string]string{
		`{"test":"calc/calc_test.go","args":["-run","TestA/b","--v","-count=1","-update","-test.short","-args","-run","x"]}`: "./calc -test.run TestA/b -test.v -test.count=1 -update -test.short -run x",
		`{"program":"main.go","args":["-run","-v"]}`:                                       "./main.go -run -v",
		`{"test":"calc","args":["-run","-v","-mode","fast","-v","--","-v","-timeout=5s"]}`: "./calc -test.run -v -mode fast -test.v -- -v -timeout=5s",
		`{"test":"calc","args":["-short","x","-v"]}`:                                       "./calc -test.short x -v",
	} {
		env.ok(t, "debug_start", args, "paused")
		l := <-starts
		if got := strings.Join(append([]string{l.Program}, l.Args...), " "); got != want {
			t.Errorf("%s started %q, want %q", args, got, want)
		}
	}
}

// Agents write to added directories, and the repository to the checkout that a
// task worktree belongs to, so no adapter is taken from either.
func TestNoAdapterIsTakenFromTheOtherDirectoriesOfAProject(t *testing.T) {
	t.Parallel()
	for name, use := range map[string]func(e *dapEnv, dir string){
		"main checkout": func(e *dapEnv, dir string) { e.trustRoot = dir },
		"added":         func(e *dapEnv, dir string) { e.ws.AddedDirs = []string{dir} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			use(env, filepath.Dir(env.safeBin))
			b := &breakEnv{dapEnv: env, reg: env.newRegistry(t, env.newManager(t, ""))}
			b.refused(t, "debug_start", `{"program":"."}`, "inside workspace")
			if n := env.spawned.Load(); n != 0 {
				t.Errorf("%d adapters started", n)
			}
		})
	}
}

func TestADirectoryWithGlobCharactersIsReadAsNamed(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.write(t, "app[1]/main.py", "x = 1\n", 0o600)
	env.install(t, "debugpy-adapter")
	b := &breakEnv{dapEnv: env, reg: env.newRegistry(t, env.newManager(t, ""))}
	b.ok(t, "debug_start", `{"program":"app[1]"}`, "")
	if got, _ := env.lastBin.Load().(string); filepath.Base(got) != "debugpy-adapter" {
		t.Errorf("debugged with %s", got)
	}
}
