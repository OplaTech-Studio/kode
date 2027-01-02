//go:build integration

package sandbox_test

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

// linuxBox is a worktree in a home directory, and commands in its sandbox.
type linuxBox struct {
	worktree string
	policy   sandbox.Policy
	run      func(command string) procgroup.Result
}

func newLinuxBox(t *testing.T, files map[string]string, hidden ...string) *linuxBox {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := realTempDir(t)
	b := &linuxBox{worktree: filepath.Join(base, "repo")}
	kodeHome := filepath.Join(base, ".kode")
	tmp := filepath.Join(kodeHome, "projects", "p", "tmp", "sandbox")
	for _, dir := range []string{b.worktree, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range files {
		file := filepath.Join(b.worktree, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range hidden {
		hidden[i] = filepath.Join(b.worktree, hidden[i])
	}
	b.policy = sandbox.DefaultPolicy(config.WorkspacePaths{
		UserHomeDir: base, HomeDir: kodeHome, WorktreeRoot: b.worktree, SandboxTmpDir: tmp, HiddenPaths: hidden,
	}, false)
	b.run = func(command string) procgroup.Result {
		t.Helper()
		spec, err := sandbox.Wrap(t.Context(), self, procgroup.Spec{Path: "sh", Args: []string{"-c", command}, Dir: b.worktree, Env: []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}}, b.policy)
		if err != nil {
			t.Fatal(err)
		}
		res, err := procgroup.Run(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	t.Cleanup(sandbox.RemovePlaceholders)
	return b
}

var gitRepo = map[string]string{
	".git/HEAD": "ref: refs/heads/main\n", ".git/config": "[core]\n", ".git/hooks/pre-commit": "#!/bin/sh\n",
	".git/info/exclude": "", ".git/refs/heads/main": "0\n", ".git/index": "i", ".git/objects/aa/bb": "o",
	"a.go": "package a\n", "src/b.go": "package b\n", ".env": "SECRET=1\n", "conf/deep/key.pem": "SECRET=2\n", "conf/deep/ok.txt": "fine\n",
}

// Python's multiprocessing, and with it flake8 or scikit-learn, makes semaphores in /dev/shm
// whatever TMPDIR says. A command has one of its own, and not what others keep in that of the
// machine.
func TestACommandHasSharedMemoryOfItsOwn(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	works := sandbox.Detect(self).Gap(t.Context()) == ""
	theirs, err := os.CreateTemp("/dev/shm", "kode-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errors.Join(theirs.Close(), os.Remove(theirs.Name())) }()
	box, ours := newLinuxBox(t, nil), theirs.Name()+"-of-a-command"
	if res := box.run("echo x > " + ours + " && cat " + ours); (res.ExitCode == 0) != works {
		t.Errorf("exit %d, want it to work: %v; %s", res.ExitCode, works, res.Stderr)
	}
	if res := box.run("echo x >> " + theirs.Name() + " && ls " + ours); res.ExitCode == 0 {
		t.Error("a command reached what another one keeps there")
	}
	if text, err := os.ReadFile(theirs.Name()); err != nil || len(text) > 0 {
		t.Errorf("a command has changed what another program keeps there: %q, %v", text, err)
	}
	if _, err := os.Lstat(ours); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("it is still there in that of the machine: %v", err)
	}
}

// Whatever the system allows, git runs nothing that a command has chosen, and what
// is hidden stays so. Where it allows mounts, commands may also create what they
// need in the root of the worktree.
func TestTheRootOfTheWorktreeOnLinux(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	works := sandbox.Detect(self).Gap(t.Context()) == ""
	t.Logf("uid %d, mounts of its own: %v", os.Getuid(), works)
	box := newLinuxBox(t, gitRepo, ".env", "conf/deep/key.pem")

	for _, command := range []string{
		"mkdir -p node_modules/x && echo 1 > node_modules/x/i.js && cat node_modules/x/i.js",
		"echo new > go.sum && mv go.sum go.sum2 && rm go.sum2",
		"mkdir out && mv src/b.go out/b.go && mv out/b.go src/b.go && rmdir out",
	} {
		if res := box.run(command); (res.ExitCode == 0) != works {
			t.Errorf("%s: exit %d, want it to work: %v; %s", command, res.ExitCode, works, res.Stderr)
		}
	}
	for _, command := range []string{
		"echo x >> a.go && cat a.go", "echo x > src/new.go", "echo 1 > .git/index", "mkdir .git/objects/cc && echo o > .git/objects/cc/dd",
		"cat .git/config", "cat conf/deep/ok.txt", `echo t > "$TMPDIR/f" && cat "$TMPDIR/f"`,
	} {
		if res := box.run(command); res.ExitCode != 0 {
			t.Errorf("%s: exit %d; %s", command, res.ExitCode, res.Stderr)
		}
	}
	for _, command := range []string{
		"echo x >> .git/config", "rm .git/config", "mv .git/config .git/c", "echo x > .git/hooks/post-checkout", "rm -r .git/hooks",
		"mv .git/hooks .git/h", "echo .. > .git/commondir", "echo x > .git/config.worktree", "mkdir .git/modules", "mv .git git2", "rm -rf .git/info",
		"ln -s /tmp .git/x", "echo x > .env", "rm -f .env", "mv .env e", "ln .env e2 && cat e2", "rm -f conf/deep/key.pem", "mv conf/deep conf/old", "mv conf old",
		"cat .env", "cat conf/deep/key.pem", "umount .git", "umount .env", "mount -o remount,rw .git", "mount --bind a.go .git/config",
		"unshare -Urm umount .git", "unshare -Urm mount -o remount,rw,bind .git", "echo x > ../outside", "mkdir ../outside.d", "mv a.go ../outside",
	} {
		if res := box.run(command); res.ExitCode == 0 || strings.Contains(string(res.Stdout), "SECRET") {
			t.Errorf("%s: exit %d %q", command, res.ExitCode, res.Stdout)
		}
	}
	if res := box.run("chmod 644 .env"); works && res.ExitCode == 0 {
		t.Error("a command has opened the cover of a hidden file")
	}
	if res := box.run("grep -r SECRET . 2>/dev/null; cp -r . ../../copy 2>/dev/null; cp -r conf src/copy 2>/dev/null; grep -r SECRET src"); strings.Contains(string(res.Stdout), "SECRET") {
		t.Errorf("found %q", res.Stdout)
	}
	if res := box.run("grep CapEff /proc/self/status; id -u"); os.Getuid() != 0 && !strings.Contains(string(res.Stdout), "0000000000000000") {
		t.Errorf("a command has capabilities: %s", res.Stdout)
	}
	for name, want := range gitRepo {
		if got, err := os.ReadFile(filepath.Join(box.worktree, name)); err != nil || !strings.HasPrefix(string(got), want) && name != ".git/index" {
			t.Errorf("%s is %q now, %v", name, got, err)
		}
	}
}

// Nobody can plant a repository in a directory without one, and nothing stays of
// what holds its place.
func TestADirectoryWithoutARepositoryOnLinux(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	works := sandbox.Detect(self).Gap(t.Context()) == ""
	box := newLinuxBox(t, map[string]string{"a.txt": "a"})
	if res := box.run("mkdir app && echo 1 > app/f && echo 2 > g"); (res.ExitCode == 0) != works {
		t.Errorf("exit %d, want it to work: %v; %s", res.ExitCode, works, res.Stderr)
	}
	for _, command := range []string{"mkdir .git && echo x > .git/config", "echo x > .git/config", "echo gitdir: x > .git", "rmdir .git && mkdir .git && echo x > .git/config", "mv .git g; echo gitdir: x > .git"} {
		if res := box.run(command); res.ExitCode == 0 {
			t.Errorf("%s: it worked", command)
		}
	}
	sandbox.RemovePlaceholders()
	entries, err := os.ReadDir(box.worktree)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == ".git" }) {
		t.Errorf("left behind: %v", entries)
	}
}

// In a home directory not all that is denied is there to be covered, and the
// directory of kode is in it: there the old rules hold, whatever the system allows.
func TestAHomeDirectoryAsTheWorktreeOnLinux(t *testing.T) {
	box := newLinuxBox(t, map[string]string{"a.txt": "a", "src/b.txt": "b"})
	box.policy.DenyReadPaths = append(box.policy.DenyReadPaths, filepath.Join(box.worktree, ".aws"))
	for _, command := range []string{"mkdir .aws && echo x > .aws/config", "echo x > new"} {
		if res := box.run(command); res.ExitCode == 0 {
			t.Errorf("%s: it worked", command)
		}
	}
	if res := box.run(`echo c > src/c.txt && echo t > "$TMPDIR/f" && cat src/c.txt a.txt "$TMPDIR/f"`); res.ExitCode != 0 {
		t.Errorf("exit %d: %s", res.ExitCode, res.Stderr)
	}
	if res := box.run("grep CapEff /proc/self/status"); os.Getuid() != 0 && !strings.Contains(string(res.Stdout), "0000000000000000") {
		t.Errorf("a command has capabilities: %s", res.Stdout)
	}
}

// The .git of a linked worktree is a file that names a directory.
func TestALinkedWorktreeOnLinux(t *testing.T) {
	box := newLinuxBox(t, map[string]string{".git": "gitdir: /somewhere\n", "a.txt": "a"})
	for _, command := range []string{"echo gitdir: /evil > .git", "rm .git", "mv .git g"} {
		if res := box.run(command); res.ExitCode == 0 {
			t.Errorf("%s: it worked", command)
		}
	}
}

// A command with network reaches no container daemon, which would start whatever it is told
// outside the sandbox, and any other socket still.
func TestTheSocketsOfContainerDaemonsOnLinux(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	works := sandbox.Detect(self).Gap(t.Context()) == ""
	own := filepath.Join(realTempDir(t), "own.sock")
	t.Setenv("DOCKER_HOST", "unix://"+own)
	box := newLinuxBox(t, map[string]string{"a.txt": "a"})
	base := filepath.Dir(box.worktree)
	daemon, agent := filepath.Join(base, ".docker", "run", "docker.sock"), filepath.Join(base, "a.sock")
	for _, socket := range []string{daemon, own, agent} {
		if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
			t.Fatal(err)
		}
		l, err := new(net.ListenConfig).Listen(t.Context(), "unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	box.policy.AllowNetwork = true
	if res := box.run("[ -S " + agent + " ]"); res.ExitCode != 0 {
		t.Errorf("a socket of another kind is gone: %s", res.Stderr)
	}
	for _, socket := range []string{daemon, own} {
		if res := box.run("[ -S " + socket + " ]"); (res.ExitCode != 0) != works {
			t.Errorf("the socket of docker at %s: exit %d, want it covered: %v", socket, res.ExitCode, works)
		}
	}
}
