//go:build integration

package sandbox_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func init() {
	testCommands["dial-unix"] = func(args []string) error {
		c, err := new(net.Dialer).DialContext(context.Background(), "unix", args[0])
		if err != nil {
			return err
		}
		return c.Close()
	}
}

// beHome makes the worktree of b the home of the user, with the directory of kode in it.
func (b *linuxBox) beHome(t *testing.T) {
	t.Helper()
	kodeHome := filepath.Join(b.worktree, ".kode")
	tmp := filepath.Join(kodeHome, "t", "p", "s")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	b.policy = sandbox.DefaultPolicy(config.WorkspacePaths{UserHomeDir: b.worktree, HomeDir: kodeHome, WorktreeRoot: b.worktree, SandboxTmpDir: tmp}, false)
}

// What keeps kode from guarding a home directory by mounts leaves the sockets of container
// daemons closed to a command with network, and what runs by itself there read-only, with a
// repository in the home and without one.
func TestAHomeKeepsContainerSocketsClosedOnLinux(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	works := sandbox.Detect(self).Gap(t.Context()) == ""
	t.Logf("mounts of its own: %v", works)
	for _, repository := range []bool{true, false} {
		files := map[string]string{"src/b.go": "package b\n", ".bashrc": "alias a=b\n", ".ssh/id": "SECRET\n"}
		if repository {
			for name, text := range gitRepo {
				files[name] = text
			}
		}
		own, agent := filepath.Join(realTempDir(t), "own.sock"), filepath.Join(realTempDir(t), "a.sock")
		t.Setenv("DOCKER_HOST", "unix://"+own)
		box := newLinuxBox(t, files)
		box.beHome(t)
		daemon := filepath.Join(box.worktree, ".docker", "run", "docker.sock")
		listenAt(t, daemon, own, agent)
		for _, network := range []bool{true, false} {
			box.policy.AllowNetwork = network
			for command, want := range map[string]bool{
				self + " dial-unix " + agent:  network,
				self + " dial-unix " + daemon: network && !works,
				self + " dial-unix " + own:    network && !works,
				"cat .bashrc":                 true,
				"echo x >> .bashrc":           false,
				"echo x > .zshrc":             false,
				"cat .ssh/id":                 false,
				"echo x > src/new.go":         true,
				"echo x >> .git/config":       false,
				"mv .git g":                   false,
				"mkdir -p .git/hooks && echo x > .git/hooks/post-checkout": false,
			} {
				if res := box.run(command); (res.ExitCode == 0) != want {
					t.Errorf("repository %v, network %v: %s: exit %d, want it to work: %v; %s", repository, network, command, res.ExitCode, want, res.Stderr)
				}
			}
		}
	}
}

func listenAt(t *testing.T, sockets ...string) {
	t.Helper()
	for _, socket := range sockets {
		if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
			t.Fatal(err)
		}
		l, err := new(net.ListenConfig).Listen(t.Context(), "unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
}
