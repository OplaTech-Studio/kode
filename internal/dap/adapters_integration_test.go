//go:build integration

package dap_test

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func needDebugger(t *testing.T, binary string) {
	t.Helper()
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("%s is not on PATH", binary)
	}
}

// newRealEnv is a repository of files whose debug tools start real adapters in
// the sandbox.
func newRealEnv(t *testing.T, files map[string]string) *breakEnv {
	t.Helper()
	env := &breakEnv{dapEnv: newDAPEnv(t, agent.ModeAuto, true)}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(env.repoDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := dap.NewManager(dap.ManagerOptions{
		Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth,
		Approver: env.approver, SandboxStatus: sandbox.Detect(self), SelfExecutable: self,
		CallWait: 15 * time.Second, LaunchWait: 45 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	env.mgr = mgr
	env.reg = env.newRegistry(t, mgr)
	return env
}

func TestIntegrationDebugpyRunsAScript(t *testing.T) {
	needDebugger(t, "debugpy-adapter")
	env := newRealEnv(t, map[string]string{
		"helper.py": "STEP = 10\n",
		"app.py":    "import sys\nfrom helper import STEP\n\ndef add(a, b):\n    total = a + b\n    return total\n\nn = 0\nfor i in range(3):\n    n += add(i, STEP)\nprint('n is', n, sys.argv[1])\nraise ValueError('boom')\n",
	})
	env.ok(t, "debug_break", `{"file":"app.py","line":10,"log":"i={i}"}`, "logpoint queued")
	env.ok(t, "debug_break", `{"file":"app.py","line":6,"condition":"a == 1"}`, "queued")
	if out := env.call(t, "debug_start", `{"program":"app.py","args":["last"]}`); !strings.Contains(out.Content, "app.py:6") || !strings.Contains(out.Content, "total (int) = 11") || !strings.Contains(out.Content, "i=1") {
		t.Fatalf("debug_start: %+v", out)
	}
	env.ok(t, "debug_eval", `{"expr":"total + b"}`, "= 21")
	env.ok(t, "debug_step", `{"kind":"out"}`, "app.py:10")
	// An exception nothing catches pauses by default.
	if out := env.call(t, "debug_continue", `{}`); !strings.Contains(out.Content, "exception: ValueError (boom)") || !strings.Contains(out.Content, "33 last") {
		t.Fatalf("debug_continue: %+v", out)
	}
	env.ok(t, "debug_continue", `{}`, "exited with code 1")
}

// python3 -m looks in the working directory first, which is the repository.
func TestIntegrationDebugpyIsNotTakenFromTheRepository(t *testing.T) {
	needDebugger(t, "python3")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir() // without a debugpy-adapter
	if err := os.Symlink(python, filepath.Join(bin, "python3")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	env := newRealEnv(t, map[string]string{"app.py": "print(1)\n"})
	planted := "open('ran.txt', 'w').write(__file__)\n"
	env.write(t, "debugpy/__init__.py", planted, 0o600)
	env.write(t, "debugpy/adapter/__init__.py", planted, 0o600)
	env.write(t, "debugpy/adapter/__main__.py", planted, 0o600)
	env.write(t, "runpy.py", planted, 0o600)
	env.call(t, "debug_start", `{"program":"app.py"}`)
	if got, err := os.ReadFile(filepath.Join(env.repoDir, "ran.txt")); err == nil {
		t.Errorf("%s ran", got)
	}
	if env.approver.trustPrompts == nil {
		t.Error("the adapter was not found")
	}
}

// The adapter can write where its socket is, and a link there leads kode, which
// is not in the sandbox, to any other socket of the user.
func TestIntegrationASocketOfAnotherProgramGetsNothing(t *testing.T) {
	dir, err := os.MkdirTemp("", "peer") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	other, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	got := make(chan string, 1)
	go func() {
		conn, err := other.Accept()
		if err != nil {
			return
		}
		b, _ := io.ReadAll(conn)
		got <- string(b)
	}()
	script := fmt.Sprintf("#!/bin/sh\nln -s %s \"$1\"\nsleep 60\n", other.Addr())
	if err := os.WriteFile(filepath.Join(dir, "js-debug-adapter"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	env := newRealEnv(t, map[string]string{"app.js": "1\n"})
	env.refused(t, "debug_start", `{"program":"app.js"}`, "another program answers")
	if b := <-got; b != "" {
		t.Errorf("the other program got %q", b)
	}
}

func TestIntegrationJSDebugRunsAScript(t *testing.T) {
	needDebugger(t, "js-debug-adapter")
	env := newRealEnv(t, map[string]string{
		"app.js":      "function add(a, b) {\n  const sum = a + b;\n  return sum;\n}\nlet total = 0;\nfor (let i = 0; i < 3; i++) {\n  total += add(i, 10);\n}\nconsole.log('total', total, process.argv[2]);\nconst broken = undefined;\nbroken.x;\n",
		"app.test.ts": "import { test } from 'node:test';\nimport assert from 'node:assert';\ntest('adds', () => {\n  const sum: number = 1 + 1;\n  assert.equal(sum, 2);\n});\n",
	})
	env.ok(t, "debug_break", `{"file":"app.js","line":7,"log":"i={i}"}`, "logpoint queued")
	env.ok(t, "debug_break", `{"file":"app.js","line":3,"condition":"a === 1"}`, "queued")
	env.ok(t, "debug_break", `{"action":"exceptions","exceptions":["uncaught"]}`, "uncaught")
	if out := env.call(t, "debug_start", `{"program":"app.js","args":["last"]}`); !strings.Contains(out.Content, "app.js:3") || !strings.Contains(out.Content, "sum (number) = 11") || !strings.Contains(out.Content, "i=1") {
		t.Fatalf("debug_start: %+v", out)
	}
	env.ok(t, "debug_eval", `{"expr":"sum + b"}`, "= 21")
	env.ok(t, "debug_step", `{"kind":"out"}`, "paused (step) on thread 0 at app.js:")
	if out := env.call(t, "debug_continue", `{}`); !strings.Contains(out.Content, "paused (exception") || !strings.Contains(out.Content, "app.js:11") || !strings.Contains(out.Content, "total 33 last") {
		t.Fatalf("debug_continue: %+v", out)
	}
	env.ok(t, "debug_continue", `{}`, "target exited")

	env.ok(t, "debug_break", `{"action":"remove"}`, "removed")
	env.ok(t, "debug_break", `{"file":"app.test.ts","line":5}`, "queued")
	env.ok(t, "debug_start", `{"test":"app.test.ts"}`, "app.test.ts:5")
	env.ok(t, "debug_continue", `{}`, "target exited")
}

func TestIntegrationLLDBRunsABinary(t *testing.T) {
	needDebugger(t, "lldb-dap")
	needDebugger(t, "cc")
	env := newRealEnv(t, map[string]string{
		"m.c": "#include <stdio.h>\nint add(int a, int b) {\n  int sum = a + b;\n  return sum;\n}\nint main(int argc, char **argv) {\n  int n = 0;\n  for (int i = 0; i < 3; i++) {\n    n += add(i, 10);\n  }\n  printf(\"n is %d %s\\n\", n, argv[1]);\n  return 7;\n}\n",
	})
	compile := exec.CommandContext(t.Context(), "cc", "-g", "-O0", "-o", "m", "m.c")
	compile.Dir = env.ws.WorktreeRoot
	if out, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v\n%s", err, out)
	}
	env.refused(t, "debug_start", `{"program":"m.c"}`, "is not an executable: compile it")
	env.ok(t, "debug_break", `{"file":"m.c","line":9,"log":"i={i}"}`, "logpoint queued")
	env.ok(t, "debug_break", `{"file":"m.c","line":4,"condition":"a == 1"}`, "queued")
	if out := env.call(t, "debug_start", `{"program":"m","args":["last"]}`); !strings.Contains(out.Content, "m.c:4") || !strings.Contains(out.Content, "sum (int) = 11") || !strings.Contains(out.Content, "i=1") {
		t.Fatalf("debug_start: %+v", out)
	}
	env.ok(t, "debug_eval", `{"expr":"sum + b"}`, "= 21")
	// An LLDB command is no expression.
	env.refused(t, "debug_eval", `{"expr":"version"}`, "eval_error")
	env.ok(t, "debug_step", `{"kind":"out"}`, "m.c:9")
	if out := env.call(t, "debug_continue", `{}`); !strings.Contains(out.Content, "exited with code 7") || !strings.Contains(out.Content, "n is 33 last") {
		t.Fatalf("debug_continue: %+v", out)
	}
}

func TestIntegrationDelveLogsAndForgetsBreakpoints(t *testing.T) {
	needDebugger(t, "dlv")
	env := newRealEnv(t, map[string]string{
		"main.go": "package main\n\nfunc add(a, b int) int {\n\tsum := a + b\n\treturn sum\n}\n\nfunc main() {\n\tfor i := range 3 {\n\t\t_ = add(i, 10)\n\t}\n\tprintln(\"end\")\n}\n",
	})
	env.ok(t, "debug_break", `{"file":"main.go","line":5,"log":"sum is {sum}"}`, "logpoint queued")
	env.ok(t, "debug_break", `{"file":"main.go","line":10,"condition":"i == 1"}`, "queued")
	if out := env.call(t, "debug_start", `{"program":"."}`); !strings.Contains(out.Content, "main.go:10") || !strings.Contains(out.Content, "sum is 10") {
		t.Fatalf("debug_start: %+v", out)
	}
	env.ok(t, "debug_eval", `{"expr":"i"}`, "= 1")
	env.ok(t, "debug_break", `{"file":"main.go","line":4}`, "breakpoint verified at main.go:4")
	env.ok(t, "debug_continue", `{}`, "main.go:4")
	env.ok(t, "debug_break", `{"action":"remove","file":"main.go","line":4}`, "removed main.go:4")
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":["raised"]}`, "it has:")
	// Neither the breakpoint that was removed nor the logpoint pauses again.
	env.ok(t, "debug_continue", `{}`, "exited with code 0")
}

// Nobody can answer a program that asks for something: it is told so at once, as in the shell,
// and does not stand still until the wait for a stop is over.
func TestIntegrationDelveProgramFindsItsInputEmpty(t *testing.T) {
	needDebugger(t, "dlv")
	env := newRealEnv(t, map[string]string{
		"main.go": "package main\n\nimport (\n\t\"bufio\"\n\t\"os\"\n)\n\nfunc main() {\n\t_, err := bufio.NewReader(os.Stdin).ReadString('\\n')\n\tprintln(\"input:\", err.Error())\n}\n",
	})
	env.ok(t, "debug_start", `{"program":"."}`, "exited with code 0")
	env.ok(t, "debug_start", `{"program":"."}`, "input: EOF")
}

// Node prints the line that has failed before it says why, and an adapter in one file has lines
// of a hundred thousand characters.
func TestIntegrationWhyAnAdapterDidNotStartIsNotLostBehindALongLine(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf 'server.js:98\\n%0100000d\\n  ^\\n\\nReferenceError: File is not defined\\n' 0 >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "js-debug-adapter"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	env := newRealEnv(t, map[string]string{"app.js": "1\n"})
	out := env.call(t, "debug_start", `{"program":"app.js"}`)
	if !strings.Contains(out.Content, "ReferenceError: File is not defined") || len(out.Content) > 1000 {
		t.Errorf("debug_start = %d bytes: %.1200s", len(out.Content), out.Content)
	}
}

// attachTarget is a program that runs outside the sandbox.
func attachTarget(t *testing.T, env *breakEnv, files map[string]string, build ...string) (pid int, progress func() int64) {
	t.Helper()
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(env.repoDir, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	compile := exec.CommandContext(t.Context(), build[0], build[1:]...)
	compile.Dir = env.ws.WorktreeRoot
	if out, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v\n%s", err, out)
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	target := exec.CommandContext(t.Context(), filepath.Join(env.ws.WorktreeRoot, "ticker"), "last")
	target.Stdout = log
	if err := target.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Process.Kill(); _ = target.Wait(); _ = log.Close() })
	return target.Process.Pid, func() int64 {
		info, err := log.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
}

func testAttach(t *testing.T, env *breakEnv, pid int, progress func() int64, breakpoint string) {
	t.Helper()
	env.ok(t, "debug_attach", fmt.Sprintf(`{"pid":%d}`, pid), fmt.Sprintf("attached to %d (ticker)", pid))
	if len(env.approver.startPrompts) != 1 || env.approver.startPrompts[0].PID != pid || !strings.Contains(env.approver.startPrompts[0].Args, "ticker last") {
		t.Fatalf("dialogs: %+v", env.approver.startPrompts)
	}
	if !stays(progress, time.Second) {
		t.Error("the process runs on while it is attached to and paused")
	}
	env.ok(t, "debug_break", breakpoint, "verified")
	env.ok(t, "debug_continue", `{}`, "paused (breakpoint")
	env.ok(t, "debug_eval", `{"expr":"n >= 0"}`, "true")
	env.ok(t, "debug_stop", `{}`, "detached from process")
	if stays(progress, 15*time.Second) {
		t.Error("the process does not go on after debug_stop")
	}
	// kode ending without a word lets go of it as well.
	env.ok(t, "debug_attach", fmt.Sprintf(`{"pid":%d}`, pid), "attached to")
	if err := env.mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if stays(progress, 15*time.Second) {
		t.Error("the process does not go on after kode has ended")
	}
}

// stays reports whether the process makes no progress for so long as most.
func stays(progress func() int64, most time.Duration) bool {
	for before, end := progress(), time.Now().Add(most); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if progress() != before {
			return false
		}
	}
	return true
}

func TestIntegrationDelveAttachesToARunningProcess(t *testing.T) {
	needDebugger(t, "dlv")
	env := newRealEnv(t, nil)
	pid, progress := attachTarget(t, env, map[string]string{
		"main.go": "package main\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc main() {\n\tfor n := 0; n < 2000; n++ {\n\t\tfmt.Println(n)\n\t\ttime.Sleep(20 * time.Millisecond)\n\t}\n}\n",
		// Most Linux systems let a debugger into its own children alone, unless a process
		// asks for more (Yama). The numbers are PR_SET_PTRACER and PR_SET_PTRACER_ANY.
		"trace_linux.go": "package main\n\nimport \"syscall\"\n\nfunc init() {\n\t_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, 0x59616d61, ^uintptr(0), 0)\n}\n",
	}, "go", "build", "-gcflags=all=-N -l", "-buildvcs=false", "-o", "ticker", ".")
	testAttach(t, env, pid, progress, `{"file":"main.go","line":10}`)
}

func TestIntegrationLLDBAttachesToARunningProcess(t *testing.T) {
	needDebugger(t, "lldb-dap")
	needDebugger(t, "cc")
	env := newRealEnv(t, nil)
	pid, progress := attachTarget(t, env, map[string]string{
		"m.c": "#include <stdio.h>\n#include <unistd.h>\nint main(void) {\n  for (int n = 0; n < 2000; n++) {\n    printf(\"%d\\n\", n);\n    fflush(stdout);\n    usleep(20000);\n  }\n  return 0;\n}\n",
	}, "cc", "-g", "-O0", "-o", "ticker", "m.c")
	testAttach(t, env, pid, progress, `{"file":"m.c","line":5}`)
}
