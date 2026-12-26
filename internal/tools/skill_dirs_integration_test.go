//go:build integration

package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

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
