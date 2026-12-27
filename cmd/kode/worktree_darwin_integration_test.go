//go:build integration && darwin

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

func TestIntegrationSandboxedSubagentCanCommitInItsWorktreeButNotTouchTheMainCheckout(t *testing.T) {
	base := t.TempDir()
	redirectUserCacheDir(t, base)
	repoDir := filepath.Join(base, "repo")
	runGit := initWorktreeTestRepo(t, repoDir)
	mainHead := strings.TrimSpace(runGit(repoDir, "rev-parse", "HEAD"))

	ws, err := config.ResolveWorkspace(repoDir, filepath.Join(base, "home"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{Workspace: ws}
	_, wtPath, _, err := a.newGitWorktreeFactory(nil)(context.Background(), "task-1", nil, "")
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	t.Cleanup(func() {
		runGit(repoDir, "worktree", "remove", "--force", wtPath)
		runGit(repoDir, "branch", "-D", "worktree-"+filepath.Base(wtPath))
	})
	wt, err := a.openTaskWorktree(t.Context(), wtPath)
	if err != nil {
		t.Fatal(err)
	}
	// The worktree lives under kode home, which the sandbox denies as a whole;
	// the policy must grant this one worktree back.
	wtWS := ws
	wtWS.WorktreeRoot, wtWS.CWD, wtWS.GitWritePaths = wtPath, wtPath, wt.gitWritePaths(nil)

	sh := func(script string) procgroup.Result {
		t.Helper()
		spec, err := sandbox.Wrap(t.Context(), "", procgroup.Spec{
			Path: "/bin/sh", Args: []string{"-c", script}, Dir: wtPath,
			Env: append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com"),
		}, sandbox.DefaultPolicy(wtWS, false))
		if err != nil {
			t.Fatalf("sandbox.Wrap: %v", err)
		}
		res, err := procgroup.Run(t.Context(), spec)
		if err != nil {
			t.Fatalf("run %q: %v", script, err)
		}
		return res
	}

	if res := sh("echo feature > feature.txt && git add feature.txt && git commit -q -m feature"); res.ExitCode != 0 {
		t.Fatalf("git commit in the worktree failed under the sandbox (exit %d): %s", res.ExitCode, res.Stderr)
	}
	if log := runGit(wtPath, "log", "-1", "--format=%s"); strings.TrimSpace(log) != "feature" {
		t.Fatalf("worktree commit missing, last subject %q", log)
	}

	common := filepath.Join(repoDir, ".git")
	for _, script := range []string{
		"git -C '" + repoDir + "' commit -q --allow-empty -m escaped",
		"echo x > '" + filepath.Join(repoDir, "README.md") + "'",
		"echo '#!/bin/sh' > '" + filepath.Join(common, "hooks", "pre-commit") + "'",
		"git config core.hooksPath /tmp",
	} {
		if res := sh(script); res.ExitCode == 0 {
			t.Errorf("sandboxed sub-agent was allowed to run %q", script)
		}
	}
	if got := strings.TrimSpace(runGit(repoDir, "rev-parse", "HEAD")); got != mainHead {
		t.Fatalf("main checkout HEAD moved from %s to %s", mainHead, got)
	}
	if _, err := os.Stat(filepath.Join(common, "hooks", "pre-commit")); err == nil {
		t.Fatal("a hook was planted in the shared .git/hooks")
	}
}
