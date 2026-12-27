package agent_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// What kode cannot follow runs in auto mode with the forbidden files hidden. The
// other modes ask, as does auto mode where a rule for commands may be got around.
func TestAutoModeHidesWhatACommandMayRead(t *testing.T) {
	t.Parallel()
	unseen := []string{
		"python3 - <<'EOF'\nprint(1)\nEOF", "./build.sh", "make", "sh ./x.sh", "$TOOL x",
		`for f in *.txt; do cat "$f"; done`, `cat < "$f"`, "sed -n '1,3l' a.txt", `awk '{getline x < $1}' a.txt`,
		"git ls-files | xargs wc -l", "find . -name '*.txt' -exec wc -l {} +", "python3 -V; echo hi",
	}
	seen := []string{"cat a.txt", "ls", "python3 --version; echo hi", "grep -rn x .", "go test ./...", "command -v bash; echo hi", "command -V python3", "command -pv bash", "command -p -v bash"}

	auto := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, true)
	deniedFiles(t, auto.worktree)
	for _, cmd := range unseen {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow || !plan.HideDenied || !plan.Unseen {
			t.Errorf("%q: %+v", cmd, plan)
		}
	}
	// "grep -r" prints them too, so they are hidden from every command.
	asking := newFixture(t, config.PermissionsConfig{DefaultMode: "default", DenyPaths: denyPathsConfig}, true)
	for _, cmd := range seen {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow || !plan.HideDenied || plan.Unseen {
			t.Errorf("%q: %+v", cmd, plan)
		}
	}
	if plan := asking.auth.EvaluateShell("cat a.txt"); plan.Decision != agent.DecisionAllow || !plan.HideDenied {
		t.Errorf("a command that needs no question: %+v", plan)
	}
	if plan := asking.auth.EvaluateShell("python3 x.py"); plan.Decision != agent.DecisionAsk || plan.HideDenied {
		t.Errorf("a command that a person allows: %+v", plan)
	}
	if plan := auto.auth.EvaluateShell("python3 x.py; curl https://example.com"); plan.Decision != agent.DecisionAsk || !plan.Unseen {
		t.Errorf("with the network, once that is granted: %+v", plan)
	}
	// It names what is forbidden, or a rule for commands may be got around.
	for _, cmd := range []string{`cat "$d/.env" | wc -l`, `cd sub; cat .env`, "python3 x.py; git show HEAD:.env"} {
		if plan := auto.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q is allowed: %+v", cmd, plan)
		}
	}
	for name, cfg := range map[string]config.PermissionsConfig{
		"a deny rule":     {DefaultMode: "auto", DenyPaths: denyPathsConfig, DenyCommands: []string{"rm -rf"}},
		"an ask rule":     {DefaultMode: "auto", DenyPaths: denyPathsConfig, AskCommands: []string{"git push"}},
		"the asking mode": {DefaultMode: "default", DenyPaths: denyPathsConfig},
	} {
		f := newFixture(t, cfg, true)
		if plan := f.auth.EvaluateShell("python3 x.py"); plan.Decision != agent.DecisionAsk {
			t.Errorf("%s: %+v", name, plan)
		}
	}
	bare := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPathsConfig}, false)
	if plan := bare.auth.EvaluateShell("python3 x.py"); plan.Decision != agent.DecisionAsk || plan.HideDenied {
		t.Errorf("without a sandbox: %+v", plan)
	}
}

func TestDeniedPlacesAreAllThatIsForbidden(t *testing.T) {
	t.Parallel()
	places := func(t *testing.T, f fixture) []string {
		t.Helper()
		got, err := f.auth.DeniedPlaces(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range got {
			got[i] = strings.TrimPrefix(p, f.worktree+"/")
		}
		slices.Sort(got)
		return got
	}
	rules := func(paths ...string) fixture {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: paths}, true)
		deniedFiles(t, f.worktree)
		mustMkdir(t, filepath.Join(f.worktree, "app", "conf"))
		mustWrite(t, filepath.Join(f.worktree, "app", ".env"), "x\n")
		mustWrite(t, filepath.Join(f.worktree, "app", "conf", "k.pem"), "x\n")
		mustWrite(t, filepath.Join(f.worktree, ".git", "k.pem"), "x\n")
		return f
	}
	for name, tc := range map[string]struct{ rules, want []string }{
		"names, directories and globs": {denyPathsConfig, []string{".env", ".git/k.pem", "app/.env", "app/conf/k.pem", "secrets"}},
		"at the root only":             {[]string{"./.env"}, []string{".env"}},
		"outside, not there yet":       {[]string{"/no/such/place/**", "/no/such/file"}, []string{"/no/such/file", "/no/such/place"}},
		"nothing of that name":         {[]string{"*.key"}, nil},
		"what is in a directory":       {[]string{"app/*"}, []string{"app/.env", "app/conf"}},
		"at any depth":                 {[]string{"app/**/k.{pem,key}", "sec[r]ets/**"}, []string{"app/conf/k.pem", "secrets"}},
		"all of it":                    {[]string{"app/**/*"}, []string{"app/.env", "app/conf"}},
		"all of the root":              {[]string{"./*"}, []string{"-", ".env", ".git", "README.md", "a.txt", "app", "g", "k", "linkdir-target", "o", "secrets", "sub"}},
	} {
		if got := places(t, rules(tc.rules...)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}

	if got, err := rules("/srv/*/keys", ".env").auth.DeniedPlaces(t.Context()); err == nil || !strings.Contains(err.Error(), "/srv/*/keys") || len(got) != 2 {
		t.Errorf("a pattern outside the workspace: %q, %v", got, err)
	}
	many := rules("*.many")
	for i := range 1001 {
		mustWrite(t, filepath.Join(many.worktree, fmt.Sprintf("%d.many", i)), "")
	}
	if _, err := many.auth.DeniedPlaces(t.Context()); err == nil || !strings.Contains(err.Error(), "name directories") {
		t.Errorf("more than can be hidden: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := many.auth.DeniedPlaces(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("after the turn was stopped: %v", err)
	}
}
