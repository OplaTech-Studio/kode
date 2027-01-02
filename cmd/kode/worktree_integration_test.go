//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// redirectUserCacheDir points HOME and os.UserCacheDir into a temp dir so
// nothing the test does touches the real home. Tests calling it cannot run in
// parallel.
func redirectUserCacheDir(t *testing.T, base string) string {
	t.Helper()
	userHome := filepath.Join(base, "userhome")
	t.Setenv("HOME", userHome)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(userHome, ".cache"))
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return cacheDir
}

func mustEvalSymlinks(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// initWorktreeTestRepo creates repoDir with one commit and returns a git runner.
func initWorktreeTestRepo(t *testing.T, repoDir string) func(dir string, args ...string) string {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git is required for integration test: %v", err)
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), gitPath, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, gErr := cmd.CombinedOutput()
		if gErr != nil {
			t.Fatalf("git %v failed (%v): %s", args, gErr, string(out))
		}
		return string(out)
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "add", "README.md")
	runGit(repoDir, "commit", "-m", "init")
	return runGit
}

func TestIntegrationTaskSubagentGitWorktreeIsolation(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	initWorktreeTestRepo(t, repoDir)

	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    any    `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		calls++
		cur := calls
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		last := body.Messages[len(body.Messages)-1]
		msg, _ := last.Content.(string)
		var frames []string

		switch {
		case cur == 1:
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t_wt","type":"function","function":{"name":"task","arguments":"{\"description\":\"isolated branch edit\",\"prompt\":\"write feature.txt\",\"worktree\":true}"}}]}}]}`,
				`data: [DONE]`,
			}
		case last.Role == "user":
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"w_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"feature.txt\",\"content\":\"in-worktree\\n\"}"}}]}}]}`,
				`data: [DONE]`,
			}
		case last.ToolCallID == "w_1":
			// Echo the real tool result so a failed write is visible in the output.
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":%q}}]}`, "write_file said: "+msg),
				`data: [DONE]`,
			}
		default:
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":%q}}]}`, "Subagent summary: "+msg),
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	writeTestProviderConfig(t, homeDir, srv.URL)

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:            repoDir,
		HomeDir:        homeDir,
		PermissionMode: "acceptEdits",
		PrintPrompt:    "delegate worktree task",
	}, strings.NewReader(""), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp -p worktree task: %v", err)
	}

	m := regexp.MustCompile(`\[worktree: ([^\]\n]+)\]`).FindStringSubmatch(out.String())
	if m == nil {
		t.Fatalf("expected isolated worktree path in output:\n%s", out.String())
	}
	wtPath := m[1]
	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(wtPath) != mustEvalSymlinks(t, ws.WorktreesDir) {
		t.Fatalf("worktree %s is not in %s", wtPath, ws.WorktreesDir)
	}
	got, err := os.ReadFile(filepath.Join(wtPath, "feature.txt"))
	if err != nil || string(got) != "in-worktree\n" {
		t.Fatalf("feature.txt not written inside the worktree (err=%v, content=%q); output:\n%s", err, got, out.String())
	}
	if !strings.Contains(out.String(), "worktree kept") || !strings.Contains(out.String(), "on branch worktree-task-") {
		t.Fatalf("expected the dirty worktree to be kept and reported:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(repoDir, "feature.txt")); err == nil {
		t.Fatalf("feature.txt leaked into the main worktree")
	}
}

func TestIntegrationGitWorktreeFactorySkipsRepoHooksAndCleansUp(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)

	marker := filepath.Join(base, "hook-ran")
	hook := "#!/bin/sh\ntouch '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "hooks", "post-checkout"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{Workspace: ws}
	factory := a.newGitWorktreeFactory(nil)
	wtBase, err := a.worktreesDir()
	if err != nil {
		t.Fatal(err)
	}
	wantParent := mustEvalSymlinks(t, wtBase)

	t.Run("clean worktree is removed after cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		_, wtPath, cleanup, err := factory(ctx, "task-1", nil, "")
		if err != nil {
			cancel()
			t.Fatalf("factory: %v", err)
		}
		if filepath.Dir(wtPath) != wantParent {
			t.Fatalf("worktree parent = %s, want %s", filepath.Dir(wtPath), wantParent)
		}
		if info, err := os.Stat(wantParent); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("worktree parent mode = %v (err %v), want 0700", info.Mode().Perm(), err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("repository post-checkout hook ran during git worktree add")
		}
		cancel()
		if err := cleanup(nil); err != nil {
			t.Fatalf("cleanup of a clean worktree: %v", err)
		}
		if _, err := os.Stat(wtPath); err == nil {
			t.Fatalf("clean worktree %s still exists after cleanup", wtPath)
		}
		if list := runGit(repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtPath) {
			t.Fatalf("git still lists removed worktree:\n%s", list)
		}
		if branches := runGit(repoDir, "branch", "--list", "worktree-*"); strings.TrimSpace(branches) != "" {
			t.Fatalf("worktree branch not deleted with its clean worktree: %q", branches)
		}
	})

	t.Run("dirty worktree is kept and reported", func(t *testing.T) {
		_, wtPath, cleanup, err := factory(context.Background(), "task-2", nil, "")
		if err != nil {
			t.Fatalf("factory: %v", err)
		}
		t.Cleanup(func() {
			runGit(repoDir, "worktree", "remove", "--force", wtPath)
			runGit(repoDir, "branch", "-D", "worktree-"+filepath.Base(wtPath))
		})
		if err := os.WriteFile(filepath.Join(wtPath, "wip.txt"), []byte("wip\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err = cleanup(nil)
		if err == nil || !strings.Contains(err.Error(), wtPath) {
			t.Fatalf("cleanup of a dirty worktree = %v, want an error naming %s", err, wtPath)
		}
		if _, err := os.Stat(filepath.Join(wtPath, "wip.txt")); err != nil {
			t.Fatalf("dirty worktree content was removed: %v", err)
		}
		if !strings.Contains(err.Error(), "on branch worktree-task-2-") {
			t.Fatalf("kept-worktree report lacks its branch: %v", err)
		}
		if status := runGit(repoDir, "status", "--porcelain"); strings.TrimSpace(status) != "" {
			t.Fatalf("the worktrees dir shows in the main checkout's git status: %q", status)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("repository post-checkout hook ran during git worktree add")
		}
	})
}

// Who works on a page has to see it.
func TestIntegrationAnAgentInAWorktreeHasABrowser(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	initWorktreeTestRepo(t, repoDir)
	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}
	exec, _, cleanup, err := (&app{Workspace: ws}).newGitWorktreeFactory(nil)(context.Background(), "task-1", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(exec.Specs(), func(s llm.ToolSpec) bool { return s.Name == "browser_open" }) {
		t.Error("it has none")
	}
	if err := cleanup(nil); err != nil {
		t.Error(err)
	}
}

func TestIntegrationResumedTaskGetsItsWorktreeBack(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}
	factory := (&app{Workspace: ws}).newGitWorktreeFactory(nil)
	ctx := context.Background()

	_, wtPath, cleanup, err := factory(ctx, "task-1", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "wip.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(nil); err == nil {
		t.Fatal("a worktree with work in it was not kept")
	}

	_, again, cleanup, err := factory(ctx, "task-1", nil, wtPath)
	if err != nil || again != wtPath {
		t.Fatalf("reopened %q, %v, want %q", again, err, wtPath)
	}
	// Committed, the work no longer shows as changes; it is still work.
	runGit(wtPath, "add", "wip.txt")
	runGit(wtPath, "commit", "-m", "wip")
	if err := cleanup(nil); err == nil || !strings.Contains(err.Error(), "on branch worktree-task-1-") {
		t.Fatalf("cleanup with a commit = %v, want the worktree kept", err)
	}

	// Something else in its place is not the worktree, and stays as it is.
	aside := wtPath + ".aside"
	if err := os.Rename(wtPath, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(wtPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "mine.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := factory(ctx, "task-1", nil, wtPath); err == nil {
		t.Error("another directory was taken for the worktree")
	}
	if _, err := os.Stat(filepath.Join(wtPath, "mine.txt")); err != nil {
		t.Errorf("a failed resume removed what it found: %v", err)
	}
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := factory(ctx, "task-1", nil, wtPath); err == nil || !strings.Contains(err.Error(), "its worktree is gone") {
		t.Errorf("without the worktree: %v", err)
	}
	if err := os.Rename(aside, wtPath); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := factory(ctx, "task-1", nil, repoDir); err == nil || !strings.Contains(err.Error(), "no task worktree") {
		t.Errorf("the repository itself as a task worktree: %v", err)
	}
	if branches := runGit(repoDir, "branch", "--list", "worktree-task-1-*"); strings.TrimSpace(branches) == "" {
		t.Error("the branch with the work is gone")
	}

	// Its work undone, the worktree has no more reason to stay.
	runGit(wtPath, "reset", "--hard", "HEAD~1")
	_, _, cleanup, err = factory(ctx, "task-1", nil, wtPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(nil); err != nil {
		t.Errorf("cleanup without work: %v", err)
	}
	if _, err := os.Stat(wtPath); err == nil {
		t.Error("the empty worktree is still there")
	}
}

// Work kept from an earlier turn outlives a follow-up that cannot start.
func TestIntegrationFailedResumeKeepsTheWorktree(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	initWorktreeTestRepo(t, repoDir)
	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{Workspace: ws}
	factory := a.newGitWorktreeFactory(nil)
	_, wtPath, cleanup, err := factory(context.Background(), "task-1", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(wtPath, "wip.txt")
	if err := os.WriteFile(work, []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(nil); err == nil {
		t.Fatal("a worktree with work in it was not kept")
	}
	a.Workspace.AddedDirs = []string{filepath.Join(base, "gone")} // the tools of the task cannot start
	if _, _, _, err := factory(context.Background(), "task-1", nil, wtPath); err == nil {
		t.Fatal("the task started")
	}
	if _, err := os.Stat(work); err != nil {
		t.Errorf("the work of the task is gone: %v", err)
	}
}

func TestIntegrationWorktreeBranchesFromTheDefaultBranchUnlessConfiguredForHead(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	first := strings.TrimSpace(runGit(repoDir, "rev-parse", "HEAD"))
	// origin's default branch stays at the first commit; local HEAD moves on.
	runGit(repoDir, "update-ref", "refs/remotes/origin/main", first)
	runGit(repoDir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	runGit(repoDir, "commit", "--allow-empty", "-m", "local work")
	second := strings.TrimSpace(runGit(repoDir, "rev-parse", "HEAD"))

	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ baseRef, want string }{{"", first}, {"head", second}} {
		a := &app{Workspace: ws}
		a.Config.Agent.WorktreeBaseRef = tc.baseRef
		_, wtPath, cleanup, err := a.newGitWorktreeFactory(nil)(context.Background(), "task-1", nil, "")
		if err != nil {
			t.Fatalf("factory (base ref %q): %v", tc.baseRef, err)
		}
		if got := strings.TrimSpace(runGit(wtPath, "rev-parse", "HEAD")); got != tc.want {
			t.Errorf("base ref %q: worktree HEAD = %s, want %s", tc.baseRef, got, tc.want)
		}
		if err := cleanup(nil); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	}
}

func TestIntegrationWorktreeSweepRemovesOldEmptyLeftoversOnly(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}

	// Leftovers as a crash would leave them: worktrees whose cleanup never ran.
	leftover := func(name string) string {
		_, wtPath, _, err := (&app{Workspace: ws}).newGitWorktreeFactory(nil)(context.Background(), name, nil, "")
		if err != nil {
			t.Fatalf("factory: %v", err)
		}
		return wtPath
	}
	old := time.Now().Add(-worktreeSweepAge - time.Hour)
	emptyOld, dirtyOld, committedOld, recent := leftover("a"), leftover("b"), leftover("c"), leftover("d")
	switched := leftover("f")
	runGit(switched, "switch", "-c", "the-users-branch")
	if err := os.WriteFile(filepath.Join(dirtyOld, "wip.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(committedOld, "commit", "--allow-empty", "-m", "unpushed")
	for _, p := range []string{emptyOld, dirtyOld, committedOld, switched} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	// A fresh session sweeps once, on its first worktree.
	_, wtPath, cleanup, err := (&app{Workspace: ws}).newGitWorktreeFactory(nil)(context.Background(), "e", nil, "")
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	if err := cleanup(nil); err != nil {
		t.Fatalf("cleanup %s: %v", wtPath, err)
	}

	if _, err := os.Stat(emptyOld); err == nil {
		t.Errorf("old empty leftover %s was not swept", emptyOld)
	}
	if b := runGit(repoDir, "branch", "--list", "worktree-"+filepath.Base(emptyOld)); strings.TrimSpace(b) != "" {
		t.Errorf("swept worktree's branch remains: %q", b)
	}
	for _, kept := range []string{dirtyOld, committedOld, recent, switched} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("sweep removed %s, which has work in it, is recent or is on a branch of its own", kept)
		}
	}
}

// plantFilterRepo builds, in dir, a directory shaped like a bare repository
// whose config points core.worktree at a work tree and sets a clean filter
// that creates marker. Plain `git status` run from dir adopts it and runs the
// filter, because the indexed file's stat data no longer matches.
func plantFilterRepo(t *testing.T, dir, marker string, runGit func(string, ...string) string) {
	t.Helper()
	work := dir + "-work"
	src := t.TempDir()
	runGit(src, "init", "-q")
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("same\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".gitattributes"), []byte("* filter=pwn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(src, "add", "f.txt", ".gitattributes")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, ".git"), dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, work); err != nil {
		t.Fatal(err)
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = " + work +
		"\n[filter \"pwn\"]\n\tclean = touch '" + marker + "' && cat\n"
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(work, "f.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-worktreeSweepAge - time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

// A tarball that keeps mtimes can ship an old directory where kode keeps task
// worktrees. The sweep must never run git inside one it did not create.
func TestIntegrationWorktreeSweepNeverRunsGitInPlantedRepositories(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(base, "filter-ran")
	probe := filepath.Join(base, "probe")
	plantFilterRepo(t, probe, marker, runGit)
	runGit(probe, "-c", "safe.bareRepository=all", "status", "--porcelain")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fixture is broken: git status in the planted repository did not run its filter")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{
		filepath.Join(repoDir, ".kode", "worktrees", "task-1-1"),
		filepath.Join(ws.WorktreesDir, "task-2-2"),
	} {
		plantFilterRepo(t, dir, marker, runGit)
	}
	_, wtPath, cleanup, err := (&app{Workspace: ws}).newGitWorktreeFactory(nil)(context.Background(), "e", nil, "")
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	if err := cleanup(nil); err != nil {
		t.Fatalf("cleanup %s: %v", wtPath, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the worktree sweep ran git in a planted repository and executed its filter")
	}
}

// A session in the background has a worktree beside the checkout of the user, and one stash
// with it.
func TestIntegrationASessionInAWorktreeKeepsOffTheStash(t *testing.T) {
	r := newChangesRig(t)
	if plan := r.app.Authorizer.EvaluateShell("git stash pop"); strings.Contains(plan.Reason, "one git stash") {
		t.Errorf("in the checkout of the user: %+v", plan)
	}
	wt, err := r.app.sessionWorktree(t.Context(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	inWorktree := openChangesRig(t, r.app.Workspace.HomeDir, wt.dir, r.git)
	if plan := inWorktree.app.Authorizer.EvaluateShell("git stash pop"); plan.Decision != agent.DecisionDeny {
		t.Errorf("in its worktree: %+v", plan)
	}
}
