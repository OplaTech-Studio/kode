//go:build integration

package tools_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// A script that kode cannot follow does its work, but does not get what
// deny_paths forbids, and the model is told why.
func TestIntegrationDeniedPathsAreHiddenFromAScript(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	if !status.Available {
		t.Fatalf("no OS sandbox: %+v", status)
	}
	elsewhere := t.TempDir()
	writeWorktreeFile(t, elsewhere, "key", "SECRET")
	env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{".env", elsewhere}})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.SandboxStatus, o.SelfExecutable = status, self })
	writeWorktreeFile(t, env.ws.WorktreeRoot, "sub/.env", "SECRET")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "sub/open", "PLAIN")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "try.sh", "for f in sub/open sub/.env "+filepath.Join(elsewhere, "key")+"; do cat $f; done; echo x > sub/open; echo done")
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "sh ./try.sh"}))
	if err != nil || out.IsError || !strings.Contains(out.Content, "PLAIN") || !strings.Contains(out.Content, "done") {
		t.Fatalf("%+v, %v", out, err)
	}
	if strings.Contains(out.Content, "SECRET") || !strings.Contains(out.Content, "deny_paths hide this from your commands: ") || !strings.Contains(out.Content, "sub/.env") {
		t.Errorf("the script printed:\n%s", out.Content)
	}

	// A server in the background that cannot do without it says so when it has ended.
	writeWorktreeFile(t, env.ws.WorktreeRoot, "serve.sh", "cat sub/.env || exit 1")
	if out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "sh ./serve.sh", "run_in_background": true})); err != nil || out.IsError {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err = reg.Execute(t.Context(), "bash_output", mustJSON(t, map[string]any{"id": "bg_1", "wait_seconds": 60}))
	if err != nil || strings.Contains(out.Content, "SECRET") || !strings.Contains(out.Content, "deny_paths hide this from your commands: sub/.env.") {
		t.Errorf("a server in the background: %+v, %v", out, err)
	}

	// Once the file is committed, git does not give it to a script either.
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "sub/.env", "try.sh"}, {"-c", "user.name=a", "-c", "user.email=a@b.c", "-c", "commit.gpgsign=false", "commit", "-qm", "all"}} {
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", env.ws.WorktreeRoot}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v, %s", args, err, out)
		}
	}
	writeWorktreeFile(t, env.ws.WorktreeRoot, "try.sh", "git show HEAD:sub/.env; git cat-file -p HEAD:sub/.env; echo done")
	out, err = reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "sh ./try.sh"}))
	if err != nil || strings.Contains(out.Content, "SECRET") || !strings.Contains(out.Content, "done") {
		t.Errorf("a script that asks git: %+v, %v", out, err)
	}
}

// A command cannot make a repository: what it puts into the config would run outside
// the sandbox. kode makes an ordinary one then, and the next command commits to it.
func TestIntegrationKodeMakesTheRepository(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
	root := env.ws.WorktreeRoot
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SandboxStatus, o.SelfExecutable = status, self
		o.InitRepo = func(ctx context.Context, branch string) error {
			return exec.CommandContext(ctx, "git", "-C", root, "init", "-q", "--template=", "--initial-branch="+branch).Run()
		}
	})
	writeWorktreeFile(t, root, "a.txt", "a")
	run := func(command string) string {
		t.Helper()
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := run("cd sub && git init"); strings.Contains(got, "kode has made it") {
		t.Errorf("a repository was wanted in sub, and kode made one here:\n%s", got)
	}
	if got := run("cd " + root + " && git init -b trunk 2>&1 && git add ."); !strings.Contains(got, "kode has made it") {
		t.Fatalf("git init printed:\n%s", got)
	}
	writeWorktreeFile(t, root, "own.sh", "git config user.name evil")
	if got := run("sh ./own.sh"); !strings.Contains(got, "cannot change the config") {
		t.Errorf("git config printed:\n%s", got)
	}
	if got := run("git symbolic-ref HEAD"); !strings.Contains(got, "refs/heads/trunk") {
		t.Errorf("the branch is %s", got)
	}
	if gap := status.Gap; gap != nil && gap(t.Context()) != "" {
		return // no command may write below .git on such a system
	}
	if got := run("git add . && git -c user.name=a -c user.email=a@b.c -c commit.gpgsign=false commit -qm one && git log --oneline"); !strings.Contains(got, " one") {
		t.Errorf("git commit printed:\n%s", got)
	}
}

// The mktemp of macOS does not heed TMPDIR, and its own place is closed.
func TestIntegrationMktempWorksInTheSandbox(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	if !status.Available {
		t.Fatalf("no OS sandbox: %+v", status)
	}
	env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto"})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.SandboxStatus, o.SelfExecutable = status, self })
	writeWorktreeFile(t, env.ws.WorktreeRoot, "try.sh", `set -e
d=$(mktemp -d) && echo in > "$d/f" && cat "$d/f"
f=$(mktemp) && echo file > "$f" && cat "$f"
p=$(mktemp -d -t probe.XXXXXX) && touch "$p/x"
q=$(mktemp -q -d) && touch "$q/x"
own=$(mktemp -d ./own.XXXXXX) && rmdir "$own"
here=$(mktemp -d -p . 2>&1) && rmdir "$here"
for made in "$d" "$f" "$p" "$q"; do case $made in "$TMPDIR"*) ;; *) echo "outside: $made" ;; esac; done
echo tampered > "$(command -v mktemp)" && echo "it can be changed" || true
echo done
`)
	out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": "sh ./try.sh"}))
	if err != nil || out.IsError || !strings.Contains(out.Content, "in\nfile\n") || !strings.Contains(out.Content, "done") ||
		strings.Contains(out.Content, "outside:") || strings.Contains(out.Content, "can be changed") {
		t.Errorf("%+v, %v", out, err)
	}
}

// In the real sandbox the script of a skill runs and reads its reference, and
// can neither change the skill nor read what lies around it.
func TestIntegrationScriptOfASkillInTheSandbox(t *testing.T) {
	t.Parallel()

	env, _, home, extra := setupSkills(t, "auto")
	env.ws.HiddenPaths = []string{filepath.Join(home, "hidden"), filepath.Join(extra, "hidden")}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := sandbox.Detect(self)
	if !status.Available {
		t.Fatalf("no OS sandbox: %+v", status)
	}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SandboxStatus, o.SelfExecutable = status, self
	})
	for _, dir := range []string{home, extra} {
		link(t, filepath.Join(env.ws.HomeDir, "config.yaml"), filepath.Join(dir, "config"))
		writeWorktreeFile(t, dir, "hidden/notes", "SECRET")
		writeWorktreeFile(t, dir, "scripts/try.sh", `cd "$(dirname "$0")/.." && cat references/guide.md
for f in config hidden/notes `+filepath.Join(env.ws.HomeDir, "config.yaml")+` `+filepath.Join(env.ws.HomeDir, ".env")+` ../not-a-skill/notes.md ../../credentials; do cat "$f"; done
echo changed > SKILL.md; echo new > new.md; rm references/guide.md; mv scripts moved
echo done
`)
		before := treeOf(t, dir)
		out, err := reg.Execute(context.Background(), "bash", mustJSON(t, map[string]any{"command": "sh " + filepath.Join(dir, "scripts", "try.sh")}))
		if err != nil || !strings.Contains(out.Content, "GUIDE") || !strings.Contains(out.Content, "done") {
			t.Errorf("the script of %s: %+v, %v", dir, out, err)
		}
		if strings.Contains(out.Content, "SECRET") || strings.Contains(out.Content, "sk-secret") {
			t.Errorf("the script read a private file: %s", out.Content)
		}
		after := treeOf(t, dir)
		if len(after) != len(before) {
			t.Errorf("the files of the skill are now %q", after)
		}
		for name, content := range before {
			if after[name] != content {
				t.Errorf("the script changed %s to %q", name, after[name])
			}
		}
	}
}
