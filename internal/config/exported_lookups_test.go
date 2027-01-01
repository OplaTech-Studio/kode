package config_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestUserAgentsReadsOnlyTheUsersFile(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("agents:\n  max_running: 3\n  group_by: directory\n  bell: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agents, err := config.UserAgents(home)
	if err != nil {
		t.Fatalf("UserAgents: %v", err)
	}
	if agents.MaxRunning != 3 || agents.GroupBy != config.GroupByDirectory || agents.Bell || agents.IdleExit.Std() == 0 {
		t.Fatalf("UserAgents = %+v, want max 3, grouped by directory, bell off", agents)
	}
}

func TestTryLockDirHoldsTheDirectoryAndRefusesASecondOwner(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	unlock, err := config.TryLockDir(dir)
	if err != nil {
		t.Fatalf("TryLockDir: %v", err)
	}
	if _, err := config.TryLockDir(dir); !errors.Is(err, config.ErrLocked) {
		t.Errorf("second TryLockDir = %v, want ErrLocked", err)
	}
	if !config.IsLocked(dir) {
		t.Error("IsLocked does not see the held directory lock")
	}
	unlock()
	if config.IsLocked(dir) {
		t.Error("IsLocked still sees the lock after unlock")
	}
	if _, err := config.TryLockDir(filepath.Join(dir, "missing")); err == nil {
		t.Error("TryLockDir on a missing directory succeeded")
	}
}

// The owner of a DirLock lets others read, and has the directory alone again once they are done.
// Nobody else gets the lock in all that time.
func TestADirLockIsSharedWithReadersOnly(t *testing.T) {
	dir := t.TempDir()
	lock, err := config.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.TryReadDir(dir); !errors.Is(err, config.ErrLocked) {
		t.Errorf("read while the owner works: %v", err)
	}
	if err := lock.LetRead(); err != nil {
		t.Fatal(err)
	}
	done, err := config.TryReadDir(dir)
	if err != nil {
		t.Fatalf("read while the owner rests: %v", err)
	}
	if _, err := config.TryLockDir(dir); !errors.Is(err, config.ErrLocked) {
		t.Errorf("locked under the owner: %v", err)
	}
	soon, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if err := lock.Retake(soon); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("taken back under a reader: %v", err)
	}
	done()
	if err := lock.Retake(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := config.TryReadDir(dir); !errors.Is(err, config.ErrLocked) {
		t.Errorf("read while the owner works again: %v", err)
	}
	lock.Unlock()
	if config.IsLocked(dir) {
		t.Error("still locked")
	}
}

func TestGitUserEmailPrefersTheUsersGitConfig(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	xdg := filepath.Join(base, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeGitConfig(t, filepath.Join(xdg, "git", "config"), "[user]\n\temail = xdg@example.com\n")
	writeGitConfig(t, filepath.Join(home, ".gitconfig"), "[user]\n\temail = \"home@example.com\" # work\n")

	if got := config.GitUserEmail(home); got != "home@example.com" {
		t.Errorf("GitUserEmail = %q, want home@example.com", got)
	}
	if got := config.GitConfigString(`"a \" b" value ; comment`); got != `a " b value` {
		t.Errorf("GitConfigString = %q, want escaped quote and no comment", got)
	}
	if got := config.GitConfigString("plain # trailing"); got != "plain" {
		t.Errorf("GitConfigString comment = %q, want plain", got)
	}
}

func writeGitConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPathDirsDropsRelativeAndEmptyEntries(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/opt/../bin:relative::.:/bin")

	got := config.PathDirs()
	want := []string{"/usr/bin", "/bin", "/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("PathDirs = %q, want %q", got, want)
	}
	t.Setenv("PATH", "")
	if got := config.PathDirs(); got != nil {
		t.Errorf("PathDirs with empty PATH = %q, want nil", got)
	}
}
