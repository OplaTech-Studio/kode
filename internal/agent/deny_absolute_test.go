package agent_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A rule naming an absolute path inside the workspace refuses the files its
// relative form would, however the rule spells the root.
func TestReadRuleWrittenAsAnAbsolutePathInTheWorkspace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(canonical, link); err != nil {
		t.Fatal(err)
	}
	for _, spelled := range []string{root, canonical, link} {
		for _, perms := range []config.PermissionsConfig{
			{DenyPaths: []string{spelled + "/secrets/"}},
			{DenyPaths: []string{spelled + "/secrets/**"}},
			{DenyPaths: []string{spelled + "/*/db.txt"}},
			{DenyCommands: []string{"Read(" + spelled + "/secrets/**)"}},
		} {
			perms.DefaultMode = "auto"
			auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
				Shell:  "zsh",
				Config: perms, WorktreeRoot: root, HomeKodeDir: filepath.Join(root, "home"), SandboxAvailable: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			taskWorktree := auth.NarrowChild(false, nil).WithWorktreeRoot(t.TempDir())
			for name, dec := range map[string]func() (agent.Decision, string){
				"relative":      func() (agent.Decision, string) { return auth.CheckRead("secrets/db.txt") },
				"absolute":      func() (agent.Decision, string) { return auth.CheckRead(filepath.Join(root, "secrets", "db.txt")) },
				"task worktree": func() (agent.Decision, string) { return taskWorktree.CheckRead("secrets/db.txt") },
			} {
				if got, _ := dec(); got != agent.DecisionDeny {
					t.Errorf("rules %v %v, %s target: not denied", perms.DenyPaths, perms.DenyCommands, name)
				}
			}
			if got, reason := auth.CheckRead("docs/readme.md"); got == agent.DecisionDeny {
				t.Errorf("rules %v %v refuse docs/readme.md: %s", perms.DenyPaths, perms.DenyCommands, reason)
			}
		}
	}
}

// So does one that names a directory of the workspace through a link somewhere else, and
// when the link comes to lead elsewhere the rule goes with it.
func TestReadRuleWrittenThroughALink(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{"secrets", "docs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(outside, "link")
	lead := func(to string) {
		_ = os.Remove(link)
		if err := os.Symlink(filepath.Join(root, to), link); err != nil {
			t.Fatal(err)
		}
	}
	for _, perms := range []config.PermissionsConfig{
		{DenyPaths: []string{link}},
		{DenyPaths: []string{link + "/**"}},
		{DenyPaths: []string{link + "/*.txt"}},
		{DenyPaths: []string{link + "/{db,key}.txt"}},
		{DenyCommands: []string{"Read(" + link + "/**)"}},
	} {
		_ = os.Remove(link)
		auth := denyAuthorizer(t, root, perms)
		denied := func(p string) bool {
			dec, _ := auth.CheckRead(p)
			return dec == agent.DecisionDeny
		}
		if denied("secrets/db.txt") || denied("docs/db.txt") {
			t.Errorf("%v %v: denied before the link is there", perms.DenyPaths, perms.DenyCommands)
		}
		lead("secrets")
		if !denied("secrets/db.txt") || !denied(filepath.Join(root, "secrets", "db.txt")) || !denied(filepath.Join(link, "db.txt")) || denied("docs/db.txt") {
			t.Errorf("%v %v do not deny what the link leads to alone", perms.DenyPaths, perms.DenyCommands)
		}
		lead("docs")
		if denied("secrets/db.txt") || !denied("docs/db.txt") {
			t.Errorf("%v %v do not go with the link", perms.DenyPaths, perms.DenyCommands)
		}
	}
}

// A relative rule through a link closes what the link leads to as well, one with braces each
// place that it lists, and an agent in a worktree of its own does not read in the checkout of
// the session what is closed there.
func TestReadRulesByWhereTheyLead(t *testing.T) {
	t.Parallel()
	root, task := t.TempDir(), t.TempDir()
	for _, dir := range []string{"releases/3", "docs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("releases/3", filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"current/pw.txt", "./current/*.txt", "{current,docs/closed}/**", root + "/{none,current}/**"} {
		auth := denyAuthorizer(t, root, config.PermissionsConfig{DenyPaths: []string{rule}})
		for _, a := range []*agent.Authorizer{auth, auth.WithWorktreeRoot(task)} {
			for _, p := range []string{root + "/current/pw.txt", root + "/releases/3/pw.txt", "/System/Volumes/Data" + root + "/current/pw.txt", "/.vol/16777234/12345"} {
				if dec, _ := a.CheckRead(p); dec != agent.DecisionDeny {
					t.Errorf("%s does not close %s", rule, p)
				}
			}
			if dec, why := a.CheckRead(root + "/docs/pw.txt"); dec == agent.DecisionDeny {
				t.Errorf("%s closes docs/pw.txt: %s", rule, why)
			}
		}
	}
}
