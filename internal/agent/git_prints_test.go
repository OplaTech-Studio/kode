package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// Which git commands may print a file that they do not name, and which of those git can be
// asked about. What is not known to be silent counts as one that prints.
func TestWhichGitCommandsMayPrintAFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main.go", "sub/a.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const silent, commits, listed, all, elsewhere = "silent", "silent for commits", "git lists them", "all that git has", "cannot be told"
	kinds := map[string][]string{
		silent: {
			"git status", "git status -sb", "git status --porcelain=v2 --branch", "git -C . status", "git -c color.ui=never status", "git log -1", "git log --oneline -20", "git log --stat", "git log -5 --stat -M", "git log -S func --oneline",
			"git log --format='%h %s' main..HEAD", "git log --name-only -- secrets", "git -C sub log --oneline", "git diff --stat", "git diff --stat -M", "git diff --name-only HEAD~1", "git diff --cached --numstat", "git diff-tree --name-only -r HEAD",
			"git diff-index --quiet HEAD", "git show --stat HEAD", "git show -s HEAD~2", "git show HEAD:main.go", "git blame main.go", "git blame -L 1,9 main.go", "git branch -a", "git branch -vv", "git tag", "git remote -v", "git rev-parse HEAD", "git ls-files",
			"git stash", "git stash list", "git stash pop", "git stash show --stat", "git reflog", "git shortlog -sn", "git cherry -v", "git show-branch", "git bisect start", "git submodule status", "git submodule foreach 'git status'", "git submodule foreach git pull",
			"git apply x.patch", "git am x.patch", "git cat-file -t HEAD", "git cat-file -s HEAD:main.go", "git hash-object main.go", "git ls-remote", "git clone https://example.com/x.tar", "git for-each-ref --format='%(refname)'",
			"git add .", "git add -A", "git add main.go", "git commit -m 'git show HEAD'", `git commit -m "$(cat msg)"`, "git commit -am x", "git commit --amend --no-edit", "git -c user.name=x commit -m z",
			"git checkout main", "git checkout -b x", "git switch -c x", "git restore main.go", "git reset --hard HEAD~1", "git merge main", "git rebase main", "git rebase --continue", "git cherry-pick abc",
			"git push -u origin x", "git pull --rebase", "git fetch --all", "git grep -l needle", "git grep -c needle HEAD", "git worktree list", "git diff --stat $BASE...HEAD", "git log --oneline $(git describe --tags)..HEAD", "git commit -S -m x", "git sparse-checkout list", "sed -i s/c/d/ main.go && git diff -- main.go", "sed -i s/c/d/ main.go && git diff main.go", "git commit -qam z; git log -p -1 -- main.go", "git add main.go; git commit -qm y; git show -- main.go", "make && cd sub && git diff -- a.go",
			"git push --porcelain", "git push -o ci.skip", "git fetch --jobs=4", "git pull --stat", "git merge --stat x", "git commit --no-status -m x", "git rebase --rebase-merges main", "git log --stat --stat-width=80", "git log --oneline --notes",
			"git diff --stat --ignore-submodules", "git verify-commit HEAD", "git notes add -m x", "git lfs ls-files", "git worktree move a b", "echo git show", "man git show", "grep git main.go", "cat main.go", "make", "git commit -m x && git show --stat HEAD",
		},
		commits: {"git show --stat abc", "git show --name-status abc def", "git show abc:main.go", "git show --stat 'HEAD^{/a: b}'", "git -C sub show -s abc", "make && git show --stat abc"},
		listed: {
			"git log -p", "git log --patch", "git log -u -3", "git log --cc", "git log -c", "git show -m abc", "git log -p -- .", "git log -p -- main.go", "git log -p -- '*.go'", "git log -p --graph --all --oneline", "git log -p -1 main.go",
			"git show", "git show HEAD", "git show abc def", "git show --stat -p HEAD", "git show HEAD~1 -- . --name-only", "git show 'HEAD^{/a: b}'", "git show FETCH_HEAD", "git show HEAD main.go", "git -C sub show HEAD",
			"git diff", "git diff HEAD~3", "git diff A B", "git diff --stat -p", "git diff --cached", "git diff --word-diff", "git diff --check", "git diff main.go", "git diff -- main.go", "git diff HEAD~2 HEAD -- --stat .", "git diff -M", "cd sub && git diff", "git diff | head",
			"git grep -n needle", "git grep x HEAD", "git grep --cached x", "git grep -e x HEAD", "git grep -elog HEAD", "env X=1 git show", "timeout 5 git show HEAD", "sudo git show", "(git show)", "git status && git show", "command git show", "/usr/bin/git show",
			"git --icase-pathspecs log -p -- SUB", "git grep -e x -e -q HEAD", "git stash show", "git stash show -p", "git -c safe.directory='*' show HEAD", "git diff A B -- . ':(exclude)secrets'",
			"make && git show HEAD", "make; git log -p -1", "g=git; $g show HEAD", "/usr/lib/git-core/git-show HEAD",
		},
		all: {
			"git log --pat", "git log -S x -p", "git diff -S --stat HEAD~1", "git log -G x -p", "git log -L 1,9:main.go", "git log -p --follow -- main.go", "git log -p --diff-filter=R -M", "git show HEAD:main.go HEAD", "git show --all HEAD:main.go", "git show :1:x", "git diff HEAD~1:sub HEAD:sub",
			"git cat-file -p HEAD:x", "git cat-file --batch", "git archive HEAD", "git format-patch -1", "git format-patch --stdout HEAD~1", "git bundle create x HEAD", "git whatchanged -p", "git status -v", "git commit -v", "git commit --dry-run -v -m x", "git add -p",
			"git checkout -p", "git reset -p", "git stash list -p", "git stash push -p", "git reflog -p", "git reflog show -p", "git rebase --show-current-patch", "git am --show-current-patch", "git worktree add ../x", "git clone . x",
			"git checkout-index -a --prefix=x/", "git diff-tree -p HEAD", "git range-diff a b c", "git frobnicate", "git $S HEAD", "S=show; git $S HEAD", `git "$S" HEAD`, "git log $FLAGS", `git log "$F"`,
			"git for-each-ref --format='%(raw)'", "git config --blob abc -l", "git fsck --lost-found", "git rev-list HEAD | xargs git show", "xargs -n1 git show < x", "echo show HEAD | xargs git", "find . -name x -exec git show {} +", "git commit -m x && git show HEAD~1",
			"git add main.go && git reset -q && git diff --cached", "make && git diff HEAD~1", "git tag -f x abc && git show --stat x",
			"git branch -f side HEAD~1 && git show side", "git tag -f v1 HEAD~1 && git show v1", "git remote update && git log -p HEAD..origin/main", "git rm -rq --cached . && git diff --cached", "git symbolic-ref HEAD refs/heads/side; git diff --cached",
			"gh pr checkout 5 && git show HEAD", "sh co.sh && git show HEAD", "make && git diff HEAD~1 sub", "./co && git show HEAD", "git grep x HEAD:sub", "git fetch -q && git diff origin/main", "git pull && git log -p -1", `git status "$X"`, "git apply x.patch; git diff", "git submodule update --init; git diff",
		},
		elsewhere: {
			"git show HEAD --submodule=diff", "git log -p --subm=diff", "git grep --recurse-submodules x HEAD", "GIT_DIR=x git show HEAD", "env GIT_DIR=x git show HEAD", "git --git-dir=x show HEAD", "env -C sub git show HEAD", "git submodule foreach 'git show HEAD'",
			"for d in sub; do git -C $d show HEAD; done", "find . -name HEAD -execdir git show HEAD ';'", "git -c alias.x='show HEAD' x", "git fetch ../x y && git show FETCH_HEAD", "make && git add sub && git diff --cached", "GIT_ICASE_PATHSPECS=1 git log -p -- SUB", "git config diff.submodule diff && git show", `cd "$X" && git show HEAD`,
			"git add -f x && git diff --cached",
		},
	}
	kindOf := func(plan agent.ShellPlan) string {
		kind := silent
		for _, look := range plan.GitLooks {
			switch {
			case look.Stored == agent.GitAnywhere:
				return elsewhere
			case look.Silent:
				kind = commits
			case look.Names != nil:
				kind = listed
			default:
				return all
			}
		}
		return kind
	}
	for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAuto, agent.ModeBypass} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: string(mode), DenyPaths: []string{"secrets/**"}}, WorktreeRoot: root, HomeKodeDir: t.TempDir(), SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		for want, commands := range kinds {
			for _, command := range commands {
				if plan := auth.EvaluateShell(command); kindOf(plan) != want && plan.Decision != agent.DecisionDeny {
					t.Errorf("%s: %s counts as %q, want %q: %+v", mode, command, kindOf(plan), want, plan.GitLooks)
				}
			}
		}
		// Nested in another program or a function it is one of those that ask, whichever.
		for _, command := range []string{"sh -c 'git log -p'", "bash -c 'cd sub && git show'", "eval git show", "if true; then git show; fi", "flock x -c 'git show HEAD'", "script -qc 'git show HEAD' /dev/null", "env -S 'git show HEAD'", "trap 'git show HEAD' EXIT; true", "GIT_EDITOR='git show HEAD; false' git commit --amend", "x=$(git show HEAD)", "g() { git \"$@\"; }; g show"} {
			if plan := auth.EvaluateShell(command); len(plan.GitLooks) == 0 {
				t.Errorf("%s: %s counts as silent", mode, command)
			}
		}
	}
	free, _, _ := newTestAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"})
	if len(free.EvaluateShell("git show HEAD").GitLooks) > 0 {
		t.Error("where no rule closes a file there is nothing to ask about")
	}
}
