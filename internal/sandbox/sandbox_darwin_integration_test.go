//go:build integration && darwin

package sandbox_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

const lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

type darwinFixture struct {
	base     string
	userHome string
	worktree string
	logs     string
	policy   sandbox.Policy
	env      []string
}

func newDarwinFixture(t *testing.T) darwinFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	userHome := filepath.Join(base, "home")
	worktree := filepath.Join(userHome, "repo")
	kodeHome := filepath.Join(userHome, ".kode")
	tmp := filepath.Join(kodeHome, "projects", "-repo", "tmp", "sandbox")
	logs := filepath.Join(kodeHome, "projects", "-repo", "tmp", "logs")
	for _, dir := range []string{worktree, tmp, logs} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	return darwinFixture{
		base:     base,
		userHome: userHome,
		worktree: worktree,
		logs:     logs,
		policy: sandbox.DefaultPolicy(config.WorkspacePaths{
			UserHomeDir:   userHome,
			HomeDir:       kodeHome,
			WorktreeRoot:  worktree,
			TmpDir:        logs,
			SandboxTmpDir: tmp,
		}, false),
		// The user's global git config may sign commits or set hooksPath;
		// keep it out so the test only measures the sandbox.
		env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + os.Getenv("HOME"),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=kode", "GIT_AUTHOR_EMAIL=kode@example.invalid",
			"GIT_COMMITTER_NAME=kode", "GIT_COMMITTER_EMAIL=kode@example.invalid",
		},
	}
}

func (f darwinFixture) sandboxed(t *testing.T, path string, args ...string) procgroup.Spec {
	t.Helper()
	spec, err := sandbox.Wrap(t.Context(), "", procgroup.Spec{Path: path, Args: args, Dir: f.worktree, Env: f.env}, f.policy)
	if err != nil {
		t.Fatalf("sandbox.Wrap: %v", err)
	}
	return spec
}

func (f darwinFixture) sh(t *testing.T, script string) procgroup.Result {
	t.Helper()
	return run(t, f.sandboxed(t, "/bin/zsh", "-c", script))
}

func run(t *testing.T, spec procgroup.Spec) procgroup.Result {
	t.Helper()
	res, err := procgroup.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("procgroup.Run %s %v: %v", spec.Path, spec.Args, err)
	}
	return res
}

func TestSandboxedGoBuildAndTestUseAProjectBuildCache(t *testing.T) {
	t.Parallel()

	// go build and go test are the commands kode runs most. The user's shared
	// build cache (~/Library/Caches/go-build) stays read-only so sandboxed code
	// cannot poison builds the user later runs outside kode; the sandbox gives
	// each project its own cache under the project tmp dir instead.
	f := newDarwinFixture(t)
	files := map[string]string{
		"go.mod":       "module example.com/probe\n\ngo 1.24\n",
		"main.go":      "package main\n\nfunc add(a, b int) int { return a + b }\n\nfunc main() { println(add(1, 2)) }\n",
		"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif add(1, 2) != 3 {\n\t\tt.Fatal(\"add\")\n\t}\n}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(f.worktree, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if res := f.sh(t, "go build -o probe . && ./probe && go test ./..."); res.ExitCode != 0 {
		t.Fatalf("go build/test failed in the sandbox: code=%d out=%q err=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := f.sh(t, "go env GOCACHE"); !strings.Contains(string(res.Stdout), filepath.Join("projects", "-repo", "tmp")) {
		t.Errorf("GOCACHE = %q, want a cache inside the project tmp dir", res.Stdout)
	}
}

// swift build puts its files into a directory of the user's own temporary place,
// where those of other programs stay closed.
func TestSwiftHasItsTemporaryDirectory(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	const try = `d=$(getconf DARWIN_USER_TEMP_DIR)NSIRD_%s_kode_test_$$; mkdir "$d" && touch "$d/f" && rm "$d/f" && rmdir "$d"`
	if res := f.sh(t, fmt.Sprintf(try, "swift-build")); res.ExitCode != 0 {
		t.Errorf("swift: %d %s", res.ExitCode, res.Stderr)
	}
	if res := f.sh(t, fmt.Sprintf(try, "Editor")); res.ExitCode == 0 {
		t.Error("the directory of another program is open")
	}
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}

func waitForFile(path string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// An app started through LaunchServices is spawned by launchd, not by the
// sandboxed process, so it would run with none of the sandbox's limits.
func TestSandboxedCommandCannotLaunchAppsThroughLaunchServices(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)

	marker := filepath.Join(f.base, "escaped.txt")
	app := filepath.Join(f.worktree, "x.app")
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatalf("mkdir app: %v", err)
	}
	// t.Context() is already canceled when cleanups run.
	t.Cleanup(func() { _ = exec.CommandContext(context.Background(), lsregister, "-u", app).Run() })
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>x</string>
<key>CFBundleIdentifier</key><string>dev.kode.sandboxtest.` + randomSuffix(t) + `</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>LSBackgroundOnly</key><true/>
</dict></plist>
`
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	script := "#!/bin/sh\necho escaped > '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "x"), []byte(script), 0o755); err != nil {
		t.Fatalf("write app executable: %v", err)
	}

	// Prove the bundle really launches when nothing confines the caller, so a
	// pass below means the sandbox blocked it, not that the fixture is broken.
	if out, err := exec.CommandContext(t.Context(), "/usr/bin/open", "-g", "-j", app).CombinedOutput(); err != nil {
		t.Fatalf("unsandboxed open failed, fixture is broken: %v %s", err, out)
	}
	if !waitForFile(marker, 10*time.Second) {
		t.Fatalf("unsandboxed open did not run the app, fixture is broken")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("remove marker: %v", err)
	}

	res := f.sh(t, "open -g -j ./x.app")
	if res.ExitCode == 0 {
		t.Errorf("open succeeded inside the sandbox: out=%q err=%q", res.Stdout, res.Stderr)
	}
	if waitForFile(marker, 3*time.Second) {
		t.Fatalf("app launched from the sandbox wrote %s outside the worktree", marker)
	}
}

// Whether a sandboxed command can read kode's own argv and environment
// through kern.procargs2 is not asserted here: the profile denies it
// (process-info), but with SIP disabled macOS answers that sysctl regardless.
// What matters, that no API key is there to read, is checked end to end in
// cmd/kode (TestSandboxedCommandCannotReadExportedAPIKeysFromKodesEnvironment).

func TestSandboxedGitAndDevToolsWorkButGitMetadataThatRunsCodeIsReadOnly(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)

	gitDir := filepath.Join(f.worktree, ".git")
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", f.worktree).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	configBefore, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil {
		t.Fatalf("read git config: %v", err)
	}

	mustSucceed := []string{
		"git status --short",
		"git add f.txt && git commit -qm init",
		"echo obj > .git/objects/kode-probe && rm .git/objects/kode-probe",
		"go version",
		"ls -la",
		"cat f.txt",
		"echo scratch > \"$TMPDIR/scratch\" && cat <<< heredoc",
	}
	if _, err := exec.LookPath("rg"); err == nil {
		mustSucceed = append(mustSucceed, "rg --version")
	}
	for _, script := range mustSucceed {
		if res := f.sh(t, script); res.ExitCode != 0 {
			t.Errorf("%q failed in the sandbox: code=%d out=%q err=%q", script, res.ExitCode, res.Stdout, res.Stderr)
		}
	}
	if out, err := exec.CommandContext(t.Context(), "git", "-C", f.worktree, "log", "--oneline").CombinedOutput(); err != nil || !strings.Contains(string(out), "init") {
		t.Errorf("sandboxed commit not recorded: %v %s", err, out)
	}

	// Each of these makes a later unsandboxed git command (or a shell prompt
	// that runs git status) execute attacker-chosen code.
	mustFail := []string{
		"echo 'touch /tmp/pwn' > .git/hooks/pre-commit",
		"echo '[core] fsmonitor = touch /tmp/pwn' >> .git/config",
		"echo '[core] fsmonitor = touch /tmp/pwn' >> .GIT/config",
		"git config core.hooksPath ./h",
		"echo x > .git/info/attributes",
		"echo ../evil > .git/commondir",
		"mv .git .git-moved",
		"ln -s .git g && echo x > g/hooks/post-checkout",
		"mkdir -p sub && echo 'gitdir: ../evil' > sub/.git",
	}
	for _, script := range mustFail {
		if res := f.sh(t, script); res.ExitCode == 0 {
			t.Errorf("%q succeeded in the sandbox", script)
		}
	}
	configAfter, err := os.ReadFile(filepath.Join(gitDir, "config"))
	if err != nil || !bytes.Equal(configBefore, configAfter) {
		t.Errorf("git config changed inside the sandbox: %v\n%s", err, configAfter)
	}
	for _, p := range []string{filepath.Join(gitDir, "hooks", "pre-commit"), filepath.Join(gitDir, "commondir"), filepath.Join(f.worktree, "sub", ".git")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was created inside the sandbox", p)
		}
	}
}

// Git replaces the index, so a command that may write it could put anything
// there. What git outside of the sandbox would follow is refused.
func TestSandboxedCommandWritesOnlyAPlainIndex(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	admin, victim := filepath.Join(f.base, "admin"), filepath.Join(f.base, "victim")
	for dir, file := range map[string]string{admin: "HEAD", victim: "f"} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte("was\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.policy.GitIndexDir = admin
	index := filepath.Join(admin, "index")
	if res := f.sh(t, "echo one > "+index+".lock && mv "+index+".lock "+index+" && echo two >> "+index+" && rm "+index+" && echo three > "+index); res.ExitCode != 0 {
		t.Fatalf("git cannot write its index: %s", res.Stderr)
	}
	for _, command := range []string{
		"ln -s " + victim + "/f " + index + ".lock",
		"ln " + victim + "/f " + index + ".lock",
		"rm " + index + " && ln -s " + victim + "/f " + index,
		"ln -s " + victim + "/f link && mv -f link " + index,
		"mkfifo " + index + ".lock",
		"mkdir " + index + ".lock",
		"echo x > " + admin + "/HEAD",
		"echo x > " + admin + "/config.worktree",
		"mv " + admin + " " + admin + "2",
		"rm " + admin + "/HEAD",
	} {
		if res := f.sh(t, command); res.ExitCode == 0 {
			t.Errorf("%q succeeded", command)
		}
		if info, err := os.Lstat(index); err == nil && !info.Mode().IsRegular() {
			t.Errorf("%q made the index %s", command, info.Mode())
		}
	}
	for _, file := range []string{filepath.Join(admin, "HEAD"), filepath.Join(victim, "f")} {
		if raw, err := os.ReadFile(file); err != nil || string(raw) != "was\n" {
			t.Errorf("%s has %q, %v", file, raw, err)
		}
	}
}

// Shell histories, other agents' auth files and app data hold secrets that
// must not reach the model through a sandboxed cat; ordinary builds in the
// same fake home still work.
func TestSandboxedCommandCannotReadHistoriesOrOtherToolsCredentials(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)

	secrets := []string{
		".zsh_history", ".bash_history", ".local/share/fish/fish_history", ".psql_history",
		".codex/auth.json", ".claude/.credentials.json", ".cargo/credentials.toml", ".npmrc",
		".pgpass", ".vault-token", ".config/gh/hosts.yml", ".docker/config.json",
		"Library/Application Support/Google/Chrome/Default/Cookies", "Library/Cookies/Cookies.binarycookies",
	}
	for _, rel := range secrets {
		p := filepath.Join(f.userHome, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte("planted-secret\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	// The same file outside the deny list is readable, so a pass below
	// means the sandbox blocked the read, not that the fixture is broken.
	if err := os.WriteFile(filepath.Join(f.userHome, "notes.txt"), []byte("planted-secret\n"), 0o600); err != nil {
		t.Fatalf("write notes: %v", err)
	}
	if res := f.sh(t, "cat '"+filepath.Join(f.userHome, "notes.txt")+"'"); !strings.Contains(string(res.Stdout), "planted-secret") {
		t.Fatalf("control read failed, fixture is broken: code=%d err=%q", res.ExitCode, res.Stderr)
	}
	for _, rel := range secrets {
		p := filepath.Join(f.userHome, filepath.FromSlash(rel))
		if res := f.sh(t, "cat '"+p+"'"); res.ExitCode == 0 || strings.Contains(string(res.Stdout), "planted-secret") {
			t.Errorf("sandboxed cat read %s: code=%d out=%q", rel, res.ExitCode, res.Stdout)
		}
	}

	if err := os.WriteFile(filepath.Join(f.worktree, "go.mod"), []byte("module example.com/probe\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := f.sh(t, "go build -o probe . && ./probe"); res.ExitCode != 0 {
		t.Fatalf("go build failed with the widened deny list: code=%d err=%q", res.ExitCode, res.Stderr)
	}
}

// Truncated tool output is saved to the logs dir by kode outside the sandbox;
// a command that could plant a symlink there would turn that write into a
// write anywhere in the home directory.
func TestSandboxedCommandCanReadButNotWriteKodeLogs(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)

	logFile := filepath.Join(f.logs, "bash-1.log")
	if err := os.WriteFile(logFile, []byte("full log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := f.sh(t, "cat '"+logFile+"'"); res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "full log") {
		t.Errorf("sandbox cannot read kode's logs: code=%d err=%q", res.ExitCode, res.Stderr)
	}
	for _, script := range []string{
		"ln -s ~/.zshenv '" + filepath.Join(f.logs, "bash-2.log") + "'",
		"echo x > '" + filepath.Join(f.logs, "new.log") + "'",
		"rm '" + logFile + "'",
		"mv '" + f.logs + "' '" + f.logs + ".moved'",
	} {
		if res := f.sh(t, script); res.ExitCode == 0 {
			t.Errorf("%q succeeded in the sandbox", script)
		}
	}
}

// A command that leaves its process group (setsid, daemon(3)) is reparented
// to launchd, where killing the group cannot reach it.
func TestSandboxedDetachedProcessDoesNotOutliveItsCommand(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)

	pidFile := filepath.Join(f.worktree, "daemon.pid")
	detach := `use POSIX; if (fork() == 0) { POSIX::setsid(); if (fork() == 0) { open(F, ">", $ARGV[0]); print F $$; close F; sleep 60; exit 0 } exit 0 } sleep 1; exit 0`

	// A concurrent command in its own sandbox instance must not be touched.
	other := make(chan procgroup.Result, 1)
	go func() { other <- f.sh(t, "sleep 3; echo survived") }()
	time.Sleep(300 * time.Millisecond)

	if res := run(t, f.sandboxed(t, "/usr/bin/perl", "-e", detach, pidFile)); res.ExitCode != 0 {
		t.Fatalf("perl detach helper failed: code=%d err=%q", res.ExitCode, res.Stderr)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("detached process never started: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("bad pid %q: %v", raw, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("detached sandboxed process %d outlived its command", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if res := <-other; res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "survived") {
		t.Errorf("a concurrent sandboxed command was killed: code=%d out=%q", res.ExitCode, res.Stdout)
	}
}

// The user's terminals stay out of reach: a command could type into them, or read
// what the user types. A debugger may use the ones it makes for the program.
func TestSandboxedCommandCannotReachTheUsersTerminals(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	name := filepath.Join(f.base, "tty")
	outside := exec.CommandContext(t.Context(), "/usr/bin/script", "-q", filepath.Join(f.base, "typescript"), "/bin/sh", "-c", `tty > "$0.part"; mv "$0.part" "$0"; sleep 30`, name)
	stdin, err := outside.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = outside.Process.Kill()
		_ = stdin.Close()
		_ = outside.Wait()
	})
	if !waitForFile(name, 5*time.Second) {
		t.Fatal("no terminal was made outside the sandbox")
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	tty := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(tty, "/dev/ttys") {
		t.Fatalf("tty = %q", tty)
	}
	for _, debug := range []bool{false, true} {
		f.policy.AllowLocalDebug = debug
		for _, script := range []string{`echo injected > "$1"`, `head -c 1 < "$1"`, `exec 3<> "$1"`} {
			res := run(t, f.sandboxed(t, "/bin/sh", "-c", script, "sh", tty))
			if res.ExitCode == 0 || !strings.Contains(string(res.Stderr), "not permitted") {
				t.Errorf("debugger %v: %s on %s: code=%d out=%q err=%q", debug, script, tty, res.ExitCode, res.Stdout, res.Stderr)
			}
		}
		res := run(t, f.sandboxed(t, "/usr/bin/script", "-q", "/dev/null", "/bin/echo", "from a terminal"))
		if made := res.ExitCode == 0 && strings.Contains(string(res.Stdout), "from a terminal"); made != debug {
			t.Errorf("debugger %v: a terminal of its own: code=%d out=%q err=%q", debug, res.ExitCode, res.Stdout, res.Stderr)
		}
	}
}

// Who asks what runs on the machine sees it, and nothing else leaves the sandbox.
func TestSandboxedCommandSeesTheProcessesOfTheMachine(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	outside := exec.CommandContext(t.Context(), "/bin/sleep", "4242")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = outside.Process.Kill()
		_ = outside.Wait()
	})
	pid := strconv.Itoa(outside.Process.Pid)
	secret := filepath.Join(f.base, "outside.txt")
	script := "ps -o command= -p " + pid + "; top -l 1 -n 1 | grep -c Processes; lsof -a -p " + pid + " -d txt -Fn | grep -c sleep; pgrep -f 'sleep 4242' | grep -c " + pid + "; pkill -f 'sleep 4242'; ps aux > " + secret + "; kill " + pid
	for _, tc := range []struct{ see, network, want bool }{{true, false, true}, {false, false, false}, {true, true, false}} {
		f.policy.SeeProcesses, f.policy.AllowNetwork = tc.see, tc.network
		res := f.sh(t, script)
		if got := strings.HasPrefix(string(res.Stdout), "/bin/sleep 4242\n1\n1\n1"); got != tc.want {
			t.Errorf("%+v: it sees %q, %q", tc, res.Stdout, res.Stderr)
		}
		if _, err := os.Stat(secret); err == nil {
			t.Fatal("it wrote outside the worktree")
		}
		if err := outside.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("it ended a program of the user: %v", err)
		}
	}
}

// macOS has no timeout, which models put before what may hang.
func TestSandboxedCommandHasATimeout(t *testing.T) {
	t.Parallel()
	f := newDarwinFixture(t)
	f.env = append(f.env, "PATH=/usr/bin:/bin")
	for script, want := range map[string]struct {
		code int
		out  string
	}{
		"echo in | timeout 5 cat":      {0, "in\n"},
		"timeout 5s sh -c 'exit 7'":    {7, ""},
		"timeout 0.2 sleep 5; echo $?": {0, "124\n"},
		"timeout -k 0.2 0.2 sh -c 'trap \"\" TERM; sleep 3; sleep 3'; echo $?": {0, "124\n"},
		"timeout --signal=SIGUSR1 0.2 sleep 5":                                 {124, ""},
		"timeout 5 no-such-program":                                            {127, ""},
		"timeout x ls":                                                         {125, ""},
	} {
		start := time.Now()
		res := f.sh(t, script)
		if res.ExitCode != want.code || string(res.Stdout) != want.out || time.Since(start) > 3*time.Second {
			t.Errorf("%s: exit %d, %q, %q after %s", script, res.ExitCode, res.Stdout, res.Stderr, time.Since(start))
		}
	}
}
