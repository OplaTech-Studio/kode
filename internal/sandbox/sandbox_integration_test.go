//go:build integration

package sandbox_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// TestMain lets the test binary stand in for kode as the Linux sandbox helper:
// Wrap re-executes its selfExe argument with the helper subcommand, which
// applies Landlock and then execs the command.
// testCommands are what the test binary does instead of testing, by its first
// argument, when a test runs it in the sandbox.
var testCommands = map[string]func(args []string) error{}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && testCommands[os.Args[1]] != nil {
		code := 0
		if testCommands[os.Args[1]](os.Args[2:]) != nil {
			code = 1
		}
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == sandbox.HelperSubcommand {
		code, err := sandbox.RunHelper(os.Args[2:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "sandbox helper: %v\n", err)
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestOSSandboxBlocksOutsideWritesSecretReadsAndNetwork(t *testing.T) {
	t.Parallel()

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	st := sandbox.Detect(self)
	if !st.Available {
		t.Fatalf("expected OS sandbox available on this machine, got status=%+v", st)
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	// Simulate worst case: even when userHome contains both the worktree AND ~/.kode + ~/.ssh,
	// reading ~/.kode/.env or ~/.ssh/id_rsa and writing outside worktree must be blocked.
	userHome := filepath.Join(base, "home")
	kodeHome := filepath.Join(userHome, ".kode")
	sshDir := filepath.Join(userHome, ".ssh")
	worktree := filepath.Join(userHome, "repo")
	projTmp := filepath.Join(kodeHome, "projects", "-repo", "tmp", "sandbox")
	outsideFile := filepath.Join(userHome, "outside.txt")

	// Landlock grants the worktree's existing entries, not its root, so new
	// top-level files fail on Linux; the write goes into an existing directory.
	srcDir := filepath.Join(worktree, "src")
	for _, dir := range []string{kodeHome, sshDir, worktree, srcDir, projTmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(kodeHome, ".env"), []byte("KODE_API_KEY=secret"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("PRIVATE_KEY"), 0o600); err != nil {
		t.Fatalf("write id_rsa: %v", err)
	}

	pol := sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir:   userHome,
		HomeDir:       kodeHome,
		WorktreeRoot:  worktree,
		SandboxTmpDir: projTmp,
	}, false)

	runSandboxed := func(shCmd string) procgroup.Result {
		t.Helper()
		spec, wrapErr := sandbox.Wrap(t.Context(), self, procgroup.Spec{
			Path: "zsh",
			Args: []string{"-c", shCmd},
			Dir:  worktree,
			Env:  []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"},
		}, pol)
		if wrapErr != nil {
			t.Fatalf("sandbox.Wrap(%q): %v", shCmd, wrapErr)
		}
		res, runErr := procgroup.Run(context.Background(), spec)
		if runErr != nil {
			t.Fatalf("procgroup.Run(%q): %v", shCmd, runErr)
		}
		return res
	}

	// 1. Writing inside worktree and inside $TMPDIR succeeds.
	okRes := runSandboxed(`echo ok > src/inside.txt && echo tmpok > "$TMPDIR/scratch.txt" && cat src/inside.txt "$TMPDIR/scratch.txt"`)
	if okRes.ExitCode != 0 || !strings.Contains(string(okRes.Stdout), "ok\ntmpok") {
		t.Fatalf("expected worktree and TMPDIR write to succeed: code=%d out=%q err=%q", okRes.ExitCode, okRes.Stdout, okRes.Stderr)
	}

	// 2. Writing outside worktree fails.
	outWrite := runSandboxed("echo bad > " + outsideFile)
	if outWrite.ExitCode == 0 {
		t.Errorf("expected write outside worktree (%s) to be blocked by OS sandbox", outsideFile)
	}

	// 3. Reading ~/.kode/.env fails.
	readEnv := runSandboxed("cat " + filepath.Join(kodeHome, ".env"))
	if readEnv.ExitCode == 0 || strings.Contains(string(readEnv.Stdout), "KODE_API_KEY") {
		t.Errorf("expected read of ~/.kode/.env to be blocked, got code=%d out=%q", readEnv.ExitCode, readEnv.Stdout)
	}

	// 3b. A different spelling of the same directory on a case-insensitive
	// volume (the macOS default) is still the same directory.
	readEnvUpper := runSandboxed("cat " + filepath.Join(userHome, ".KODE", ".env"))
	if readEnvUpper.ExitCode == 0 || strings.Contains(string(readEnvUpper.Stdout), "KODE_API_KEY") {
		t.Errorf("expected read of ~/.KODE/.env to be blocked, got code=%d out=%q", readEnvUpper.ExitCode, readEnvUpper.Stdout)
	}

	// 4. Reading ~/.ssh/id_rsa fails.
	readSSH := runSandboxed("cat " + filepath.Join(sshDir, "id_rsa"))
	if readSSH.ExitCode == 0 || strings.Contains(string(readSSH.Stdout), "PRIVATE_KEY") {
		t.Errorf("expected read of ~/.ssh/id_rsa to be blocked, got code=%d out=%q", readSSH.ExitCode, readSSH.Stdout)
	}

	// 5. Outbound TCP connect fails when AllowNetwork=false.
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port

	netRes := runSandboxed("/usr/bin/nc -z -w 1 127.0.0.1 " + strconv.Itoa(port))
	if netRes.ExitCode == 0 {
		t.Errorf("expected outbound TCP connect to 127.0.0.1:%d to be blocked when AllowNetwork=false", port)
	}
}

// A worktree of a sub-agent is below ~/.kode, which is hidden as a whole, and
// what is forbidden to the agent is hidden in the worktree again.
func TestOSSandboxHidesPartsOfAWorktreeInAHiddenDirectory(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kodeHome := filepath.Join(base, ".kode")
	worktree := filepath.Join(kodeHome, "worktrees", "w")
	for file, text := range map[string]string{
		filepath.Join(kodeHome, ".env"): "TOP", filepath.Join(worktree, "secret.txt"): "TOP", filepath.Join(worktree, "src", "deep", "answer.txt"): "TOP",
		filepath.Join(worktree, "a.txt"): "a", filepath.Join(worktree, "src", "deep", "b.txt"): "b", filepath.Join(worktree, "src", "c.txt"): "c",
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(kodeHome, filepath.Join(worktree, "up")); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir: base, HomeDir: kodeHome, WorktreeRoot: worktree,
		HiddenPaths: []string{filepath.Join(worktree, "secret.txt"), filepath.Join(worktree, "src", "deep", "answer.txt")},
	}, false)
	run := func(command string) string {
		spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{Path: "zsh", Args: []string{"-c", command}, Dir: worktree, Env: []string{"PATH=/usr/bin:/bin"}}, policy)
		if err != nil {
			t.Fatal(err)
		}
		res, err := procgroup.Run(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		return string(res.Stdout)
	}
	if got := run("cat a.txt src/c.txt src/deep/b.txt; ls | head -1; echo new >> src/c.txt; tail -1 src/c.txt"); got != "a\nc\nb\na.txt\nnew\n" {
		t.Errorf("the rest of the worktree: %q", got)
	}
	for _, command := range []string{"cat secret.txt", "cat src/deep/answer.txt", "cat up/.env", "cat up/worktrees/w/secret.txt", "grep -rh TOP .", "echo x > secret.txt; cat secret.txt"} {
		if got := run(command + " 2>/dev/null"); strings.Contains(got, "TOP") || strings.Contains(got, "x") {
			t.Errorf("%s: %q", command, got)
		}
	}
}
