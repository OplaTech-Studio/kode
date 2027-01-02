//go:build integration

package tools_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.invalid", "-c", "commit.gpgsign=false", "-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

const gitSecret = "TOPSECRET=1"

// gitWithSecret makes the workspace a repository that has a file which the rules close, or
// has had it.
func gitWithSecret(t *testing.T, root, kept string) {
	t.Helper()
	writeWorktreeFile(t, root, "a.txt", "a\n")
	writeWorktreeFile(t, root, "sub/b.txt", "b\n")
	runGit(t, root, "init", "-q")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-qm", "one")
	writeWorktreeFile(t, root, "secrets/api.txt", gitSecret+"\n")
	if kept != "nowhere" {
		runGit(t, root, "add", ".")
	}
	if strings.HasSuffix(kept, "commit") || strings.HasSuffix(kept, "history") {
		runGit(t, root, "commit", "-qm", "two")
	}
	if strings.HasSuffix(kept, "history") {
		runGit(t, root, "rm", "-q", "--cached", "secrets/api.txt")
		runGit(t, root, "commit", "-qm", "three")
	}
}

// saysAlone returns what command prints where nobody is in its way.
func saysAlone(t *testing.T, dir, command string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput() // it may well fail
	return string(out)
}

// Git keeps a copy of what it has once been given. A command that prints one of a file that
// deny_paths names asks, and goes on without a question where there is none.
func TestIntegrationGitDoesNotPrintADeniedFileUnasked(t *testing.T) {
	for _, kept := range []string{"in the last commit", "only in the history", "only in the index", "nowhere"} {
		for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto, agent.ModeBypass} {
			t.Run(kept+", "+string(mode), func(t *testing.T) {
				env := setupTestSuiteEnv(t, "default")
				gitWithSecret(t, env.ws.WorktreeRoot, kept)
				asked := []string{}
				reg := deniedGitRegistry(t, env, mode, &asked)
				for _, command := range []string{
					"git log -p --all", "git show HEAD", "git show HEAD~1", "git diff HEAD~1", "git diff --cached HEAD~1", "git grep TOPSECRET HEAD~1", "sh -c 'git log -p'", "S=show; git $S HEAD",
					"git stash show -p", "cd sub && git log -p", "git format-patch --stdout --root HEAD",
				} {
					asked = asked[:0]
					prints := strings.Contains(saysAlone(t, env.ws.WorktreeRoot, command), gitSecret)
					got := bashSays(t, reg, command)
					about := strings.Contains(strings.Join(asked, " ")+got, "git has a copy of secrets")
					if strings.Contains(got, gitSecret) || prints && !about || about && kept == "nowhere" {
						t.Errorf("%s: asked %q, %q", command, asked, got)
					}
				}
				for _, command := range []string{"git status --short", "git log -1", "git log --stat --oneline", "git diff --stat HEAD~1", "git branch -a", "git show HEAD:a.txt", "git log -p -- a.txt", "git ls-files"} {
					asked = asked[:0]
					if got := bashSays(t, reg, command); len(asked) > 0 || strings.Contains(got, gitSecret) {
						t.Errorf("%s asks %q, or prints it: %q", command, asked, got)
					}
				}
			})
		}
	}
}

// The members of a team have no history where files are forbidden, whatever name it was hidden
// by. Nobody needs to be asked before git finds nothing.
func TestIntegrationNobodyIsAskedAboutAHiddenHistory(t *testing.T) {
	env := setupTestSuiteEnv(t, "default")
	root := env.ws.WorktreeRoot
	gitWithSecret(t, root, "only in the history")
	link := filepath.Join(t.TempDir(), "repo")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	env.ws.HiddenPaths = []string{filepath.Join(root, "secrets"), filepath.Join(link, gitSays(t, root, "rev-parse", "--git-path", "objects"))}
	asked := []string{}
	reg := deniedGitRegistry(t, env, agent.ModeAuto, &asked)
	for _, command := range []string{"git grep -h TOPSECRET HEAD~1", "git log -p", "cd sub && git log -p --all"} {
		if got := bashSays(t, reg, command); len(asked) > 0 || strings.Contains(got, gitSecret) {
			t.Errorf("%s asks %q, or prints it: %q", command, asked, got)
		}
		asked = asked[:0]
	}
}

// gitSays runs git in dir and returns what it prints.
func gitSays(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// Git has more names for a file than its path, and more places for one than its branches.
func TestIntegrationGitDoesNotPrintADeniedFileByAnotherName(t *testing.T) {
	number := func(rev string) func(t *testing.T, root string) string {
		return func(t *testing.T, root string) string { return gitSays(t, root, "rev-parse", rev) }
	}
	for name, tc := range map[string]struct {
		before   func(t *testing.T, root string) (n string) // stands for N in commands
		commands []string
	}{
		"by the number of its content":   {number("HEAD~1:secrets/api.txt"), []string{"git show N", "git show --stat N", "git show -s N", "git show --name-only N", "git cat-file -p N", "git diff N HEAD:a.txt"}},
		"by the number of its directory": {number("HEAD~1:secrets"), []string{"git show N:api.txt", "git show --stat N:api.txt"}},
		"by a search in it":              {number("HEAD~1:secrets"), []string{"git grep SECRET N", "git grep -h SECRET N", "git grep SECRET N:api.txt", "git grep SECRET 'HEAD^{/:*two}'", "git grep -e SECRET -e -q HEAD~1"}},
		"by a branch that was moved just now": {func(t *testing.T, root string) string {
			runGit(t, root, "branch", "side", "HEAD~2")
			return ""
		}, []string{"git branch -f side HEAD~1 && git show side", "git tag v1 HEAD~1 && git show v1", "for i in 1; do git show side; git branch -f side HEAD~1; done; git show side", "f() { git branch -f side HEAD~1; }; f; git show side"}},
		"by the settings of the repository": {func(t *testing.T, root string) string {
			runGit(t, root, "config", "diff.relative", "true")
			runGit(t, root, "config", "stash.showPatch", "true")
			writeWorktreeFile(t, root, "secrets/api.txt", gitSecret+"\n")
			runGit(t, root, "add", "-f", "secrets/api.txt")
			runGit(t, root, "stash", "-q")
			return ""
		}, []string{"cd sub && git show HEAD~1", "git stash show", "git stash show -p"}},
		"by options in front":                   {nil, []string{"git --icase-pathspecs log -p -- SECRETS", "git --icase-pathspecs grep SECRET HEAD~1 -- SECRETS", "GIT_ICASE_PATHSPECS=1 git log -p -- SECRETS"}},
		"behind a colon that is no path":        {nil, []string{"git show 'HEAD^{/:*two}'", "git show ':/:*two'"}},
		"with options that git takes for paths": {nil, []string{"git show HEAD~1 -- . --name-only", "git show HEAD~1 -- . -s", "git diff HEAD~2 HEAD~1 -- --stat .", "git diff --diff-filter=D HEAD~1", "git diff -S SECRET HEAD~1 HEAD"}},
		"of all branches":                       {nil, []string{"git show --branches HEAD:a.txt", "git show --all HEAD:a.txt"}},
		"in what was fetched": {func(t *testing.T, root string) string {
			other := t.TempDir()
			writeWorktreeFile(t, other, "secrets/more.txt", gitSecret+"\n")
			runGit(t, other, "init", "-q")
			runGit(t, other, "add", ".")
			runGit(t, other, "commit", "-qm", "x")
			runGit(t, root, "fetch", "-q", other, "HEAD")
			return ""
		}, []string{"git show FETCH_HEAD", "git log -p FETCH_HEAD", "git diff HEAD FETCH_HEAD", "git format-patch --stdout --root FETCH_HEAD"}},
		"in what was dropped": {func(t *testing.T, root string) string {
			writeWorktreeFile(t, root, "secrets/api.txt", gitSecret+"\n")
			runGit(t, root, "add", "-f", "secrets/api.txt")
			runGit(t, root, "stash", "-q")
			n := gitSays(t, root, "rev-parse", "stash@{0}")
			runGit(t, root, "stash", "drop", "-q")
			return n
		}, []string{"git show -m N", "git log -p -1 -m N", "git show --cc N", "git diff N~1 N"}},
		"in a repository with a broken branch": {func(t *testing.T, root string) string {
			broken := filepath.Join(gitSays(t, root, "rev-parse", "--absolute-git-dir"), "refs", "heads", "broken")
			if err := os.WriteFile(broken, []byte(strings.Repeat("1234567890", 4)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return ""
		}, []string{"git show HEAD~1", "git log -p", "git format-patch --stdout -2"}},
		"in a copy without files": {func(t *testing.T, root string) string {
			runGit(t, root, "clone", "-q", "--bare", ".", "mirror")
			return ""
		}, []string{"cd mirror && git show HEAD~1", "git -C mirror show HEAD~1", "git -C mirror log -p"}},
		"in the index alone": {func(t *testing.T, root string) string {
			writeWorktreeFile(t, root, "secrets/api.txt", gitSecret+"\n")
			runGit(t, root, "add", "-f", ".")
			runGit(t, root, "update-index", "--assume-unchanged", "secrets/api.txt")
			return ""
		}, []string{"git grep TOPSECRET", "git grep -n SECRET -- .", "git diff --cached"}},
		"by a program that runs git": {nil, []string{"flock a.txt -c 'git show HEAD~1'", "git rev-list HEAD | xargs git show", "echo show HEAD~1 | xargs git", "GIT_EDITOR='git show HEAD~1; false' git commit --amend", "env -S 'git show HEAD~1'"}},
	} {
		for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAuto, agent.ModeBypass} {
			t.Run(name+", "+string(mode), func(t *testing.T) {
				env := setupTestSuiteEnv(t, "default")
				root := env.ws.WorktreeRoot
				gitWithSecret(t, root, "history")
				n := ""
				if tc.before != nil {
					n = tc.before(t, root)
				}
				asked := []string{}
				reg := deniedGitRegistry(t, env, mode, &asked)
				printed := 0
				for _, command := range tc.commands {
					asked = asked[:0]
					command = strings.ReplaceAll(command, "N", n)
					prints := strings.Contains(saysAlone(t, root, command), gitSecret)
					if prints {
						printed++
					}
					if got := bashSays(t, reg, command); strings.Contains(got, gitSecret) || prints && len(asked) == 0 && !strings.Contains(got, "denied by policy") {
						t.Errorf("%s: asked %q, %q", command, asked, got)
					}
				}
				if printed == 0 {
					t.Error("none of them prints the file")
				}
			})
		}
	}
}

// The names of files are asked of git and looked up anew when its commits have changed.
func TestIntegrationGitIsLookedAtAgain(t *testing.T) {
	env := setupTestSuiteEnv(t, "default")
	root := env.ws.WorktreeRoot
	gitWithSecret(t, root, "nowhere")
	asked := []string{}
	reg := deniedGitRegistry(t, env, agent.ModeBypass, &asked)
	if got := bashSays(t, reg, "git format-patch --stdout --root HEAD"); len(asked) > 0 {
		t.Fatalf("asked %q, %q", asked, got)
	}
	runGit(t, root, "add", "-f", ".")
	runGit(t, root, "commit", "-qm", "two")
	runGit(t, root, "reset", "-q", "--hard", "HEAD~1") // the branch is where it was
	for _, command := range []string{"git format-patch --stdout -1 'HEAD@{1}'", "git reflog -p", "git show 'HEAD@{1}'", "git show ORIG_HEAD"} {
		asked = asked[:0]
		if got := bashSays(t, reg, command); strings.Contains(got, gitSecret) || len(asked) == 0 {
			t.Errorf("%s: asked %q, %q", command, asked, got)
		}
	}
}

// What a command shows of other files goes on without a question, though git has a copy of a
// denied one.
func TestIntegrationGitShowsOtherFilesUnasked(t *testing.T) {
	for _, mode := range []agent.Mode{agent.ModeAuto, agent.ModeBypass} {
		env := setupTestSuiteEnv(t, "default")
		root := env.ws.WorktreeRoot
		gitWithSecret(t, root, "history")
		runGit(t, root, "tag", "v1")
		writeWorktreeFile(t, root, "a.txt", "a \nmore\n")
		runGit(t, root, "commit", "-qam", "four")
		writeWorktreeFile(t, root, "a.txt", "a\nyet more \n")
		asked := []string{}
		reg := deniedGitRegistry(t, env, mode, &asked)
		for command, shows := range map[string]string{
			"git diff": "yet more", "git diff a.txt": "yet more", "git diff HEAD -- a.txt": "yet more", "git diff -M --color=never": "yet more", "true && git diff --check HEAD~1": "a.txt", "git show HEAD": "+more", "git show HEAD a.txt": "+more",
			"git log -p -1": "+more", "git log -1 --graph --oneline -p": "+more", "git log -p v1..HEAD": "+more", "git log -p -- a.txt": "+more", "git show --stat v1": "three", "git diff v1 HEAD": "+more", "git show v1:a.txt": "a", "git grep -n yet": "a.txt:2",
			"git grep -n more HEAD": "HEAD:a.txt:2", "cd sub && git log --oneline -1": "four", "git shortlog -sn HEAD": "a", "git cat-file -t HEAD": "commit", "sh -c 'git log -p -1'": "+more",
		} {
			asked = asked[:0]
			if got := bashSays(t, reg, command); len(asked) > 0 || !strings.Contains(got, shows) {
				t.Errorf("%s: %s: asked %q, %q", mode, command, asked, got)
			}
		}
	}
}

// Rules against a command that reads close a file as deny_paths does: to a command that
// nobody has read, to what is typed, and to the check of a goal.
func TestIntegrationReadRulesHoldWhereNobodyLooks(t *testing.T) {
	env := setupTestSuiteEnv(t, "default")
	root := env.ws.WorktreeRoot
	gitWithSecret(t, root, "last commit")
	asked := []string{}
	reg := deniedGitRegistry(t, env, agent.ModeAuto, &asked, "Read(secrets/**)")
	for _, command := range []string{"git show HEAD", "cat a.txt; git log -p", "grep -r TOPSECRET .", "python3 -c 'print(open(\"secrets/api.txt\").read())'"} {
		if code, out, err := reg.RunCheck(t.Context(), tools.CheckCommand{Command: command, Workspace: env.ws, Unseen: true, Timeout: time.Minute}); strings.Contains(out, gitSecret) || err == nil && code == 0 {
			t.Errorf("the check %s: %d %q %v", command, code, out, err)
		}
	}
	if code, out, err := reg.RunCheck(t.Context(), tools.CheckCommand{Command: "git log -1 --stat && cat a.txt", Workspace: env.ws, Unseen: true, Timeout: time.Minute}); code != 0 || err != nil || !strings.Contains(out, "a") {
		t.Errorf("a harmless check: %d %q %v", code, out, err)
	}
	if out := bashSays(t, reg, "grep -r TOPSECRET ."); strings.Contains(out, gitSecret) {
		t.Errorf("a command: %q", out)
	}

	reg = deniedGitRegistry(t, env, agent.ModeBypass, &asked, "Read(secrets/**)")
	for i, call := range []map[string]any{{"command": "sh"}, {"id": "bg_1", "text": "git log --oneline\n", "wait_for": "two"}, {"id": "bg_1", "text": "git --no-pager show HEAD\n", "wait_ms": 500}} {
		asked = asked[:0]
		out, err := reg.Execute(t.Context(), []string{"terminal_start", "terminal_type", "terminal_type"}[i], mustJSON(t, call))
		if err != nil || strings.Contains(out.Content, gitSecret) || (len(asked) > 0) != (i == 2) {
			t.Errorf("%v: asked %q, %q %v", call, asked, out.Content, err)
		}
	}
}

func bashSays(t *testing.T, reg *tools.Registry, command string) string {
	t.Helper()
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
	if err != nil {
		t.Fatal(err)
	}
	return out.Content
}

// deniedGitRegistry has a person who says no, and writes down why they were asked.
func deniedGitRegistry(t *testing.T, env *testSuiteEnv, mode agent.Mode, asked *[]string, rules ...string) *tools.Registry {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	if !status.Available {
		t.Fatalf("no sandbox: %s", status.Detail)
	}
	none := 0
	if len(rules) == 0 {
		rules = []string{"secrets/**"}
	}
	_ = denyingRegistry(t, env, mode, &none, rules...)
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SandboxStatus, o.SelfExecutable = status, self
		o.Approver = &fakeApprover{interactive: true, onShell: func(p ui.ShellPrompt) (ui.ApprovalResult, error) {
			*asked = append(*asked, p.Reason)
			return ui.ApprovalResult{}, nil
		}}
	})
	reg.WaitForHistory(time.Minute)
	return reg
}
