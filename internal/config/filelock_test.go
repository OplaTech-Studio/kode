package config_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// parallel runs save n times at once, as kode processes sharing ~/.kode do,
// and returns the error of each run.
func parallel(n int, save func(i int) error) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = save(i) })
	}
	wg.Wait()
	return errs
}

func TestConcurrentRuleEditsKeepEveryRule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects", "p", "permissions.yaml")
	const n = 8
	errs := parallel(n, func(i int) error {
		return config.EditPermissionRule(path, config.SourceProject, "", config.RuleDeny, fmt.Sprintf("tool%02d run", i))
	})
	got, err := config.LoadProjectPermissions(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, err := range errs {
		if rule := fmt.Sprintf("tool%02d run", i); err != nil || !slices.Contains(got.DenyCommands, rule) {
			t.Errorf("deny rule %q is not in the file (save error: %v)", rule, err)
		}
	}
}

func TestConcurrentProviderAddsKeepEveryProviderAndKey(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("ui:\n  tui: classic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	errs := parallel(6, func(i int) error {
		_, err := config.AddProvider(home, fmt.Sprintf("prov%d", i), config.ProviderInput{
			BaseURL: fmt.Sprintf("https://p%d.example/v1", i), APIKey: config.NewSecret(fmt.Sprintf("key-value-%d", i)),
		})
		return err
	})
	cfg, _ := os.ReadFile(filepath.Join(home, "config.yaml"))
	env, _ := os.ReadFile(filepath.Join(home, ".env"))
	for i, err := range errs {
		if err != nil {
			t.Errorf("add %d: %v", i, err)
		}
		if !strings.Contains(string(cfg), fmt.Sprintf("prov%d:", i)) {
			t.Errorf("prov%d was added without an error but is not in config.yaml", i)
		}
		if !strings.Contains(string(env), fmt.Sprintf("key-value-%d", i)) {
			t.Errorf("the key of prov%d was saved without an error but is not in .env", i)
		}
	}
}

// Writers of one trust file do not take each other's temp file.
func TestConcurrentTrustWritesSucceed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trust.yaml")
	hooks := config.HooksConfig{PostEdit: []config.PostEditHook{{Name: "x", Glob: "*.go", Command: []string{"gofmt"}}}}
	for i, err := range parallel(16, func(int) error { return config.SaveProjectHooksTrust(path, hooks) }) {
		if err != nil {
			t.Errorf("save %d: %v", i, err)
		}
	}
}

func TestAFileLockIsSeenUntilItIsReleased(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "open", "one")
	if config.IsLocked(path) {
		t.Error("what does not exist is locked")
	}
	for range 3 {
		unlock, err := config.TryLockFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !config.IsLocked(path) {
			t.Error("nobody sees the lock")
		}
		if _, err := config.TryLockFile(path); !errors.Is(err, config.ErrLocked) {
			t.Errorf("locked twice: %v", err)
		}
		unlock()
		if _, err := os.Stat(path); config.IsLocked(path) || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after the end: locked %v, %v", config.IsLocked(path), err)
		}
	}
}

// Whoever has the lock removes the file with it. One of several that come at that
// moment gets the lock on the file that the others see, too.
func TestAFileLockHasOneOwnerAtATime(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "one")
	var owners, had atomic.Int32
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			for range 300 {
				unlock, err := config.TryLockFile(path)
				if err != nil {
					continue
				}
				had.Add(1)
				if n := owners.Add(1); n != 1 {
					t.Errorf("%d owners", n)
				}
				owners.Add(-1)
				unlock()
			}
		})
	}
	all.Wait()
	if had.Load() == 0 {
		t.Error("nobody got it")
	}
}

func TestLockFileContextRespectsCancellationAndSerializes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sync")
	unlock, err := config.LockFileContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := config.LockFileContext(waitCtx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockFileContext while held = %v, want DeadlineExceeded", err)
	}

	unlock()
	unlock2, err := config.LockFileContext(context.Background(), path)
	if err != nil {
		t.Fatalf("LockFileContext after release: %v", err)
	}
	unlock2()
}
