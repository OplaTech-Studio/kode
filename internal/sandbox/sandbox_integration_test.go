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
func TestMain(m *testing.M) {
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
		spec, wrapErr := sandbox.Wrap(self, procgroup.Spec{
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
