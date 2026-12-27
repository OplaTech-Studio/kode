package agent_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A command that only reads runs without a question when all that it reads is in the
// workspace, also where one system takes a word for an option and another for a file.
func TestReadingCommandsStayInTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{}, true)
	outside := filepath.Join(filepath.Dir(f.worktree), "outside")
	for name, text := range map[string]string{
		filepath.Join(outside, "a.go"): "package outside\n", filepath.Join(f.worktree, "one.json"): "{}\n", filepath.Join(f.worktree, "two.json"): "{}\n",
	} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	asks := []string{
		"find -E " + outside + " -type f", "find -x -E ../outside -name '*.go'",
		"go doc -src " + outside + " Secret", "go doc ../outside", "go version -m " + outside + "/a.go",
		"diff o* linkdir*", "jq *.json", "UNIQ a.txt b.txt",
		"command declare -xp", "command typeset -px", "export -p",
		"unset TMPDIR; cat ${TMPDIR:-/tmp}/x", "TMPDIR=/etc; cat ${TMPDIR:-/tmp}/passwd",
	}
	allowed := []string{"find . -type f", "go doc strings.Cut", "go version", "diff a.txt README.md", "git --no-optional-locks status", "git --literal-pathspecs diff README.md", "grep --context=2 a a.txt", "wc -l *.json"}
	if runtime.GOOS == "darwin" {
		asks, allowed = append(asks, "grep --context x "+outside+"/a.go"), append(allowed, "find -E . -name a.txt")
	}
	for _, cmd := range asks {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
			t.Errorf("%q runs without a question", cmd)
		}
	}
	for _, cmd := range allowed {
		if plan := f.auth.EvaluateShell(cmd); plan.Decision != agent.DecisionAllow {
			t.Errorf("%q = %v (%s), want it allowed", cmd, plan.Decision, plan.Reason)
		}
	}
}

// An allow rule or the auto mode does not cover what runs programs, deletes files or
// changes later commands, however it is written.
func TestTheRiskyFormsOfACommandAreAskedFor(t *testing.T) {
	t.Parallel()
	for mode, cmds := range map[string][]string{
		"default": {"go -C . env -w GOFLAGS=-mod=mod", "go -C=. env -u GOFLAGS", "go env -w GOFLAGS=-mod=mod"},
		"auto":    {"ps -E", "ps -axE -o command", `find . -ok rm {} \;`, `find . -okdir rm {} \;`, `find . -execdir rm {} \;`},
	} {
		f := newFixture(t, config.PermissionsConfig{DefaultMode: mode, AllowCommands: []string{"go"}}, true)
		for _, cmd := range cmds {
			if plan := f.auth.EvaluateShell(cmd); plan.Decision == agent.DecisionAllow {
				t.Errorf("%q runs without a question in the mode %s", cmd, mode)
			}
		}
	}
}

// An accented letter is one character or two, as the system that made the file likes.
func TestAPlaceIsNamedInEitherSpellingOfItsAccents(t *testing.T) {
	t.Parallel()
	const typed, onDisk = "t\u00e0i-li\u1ec7u", "ta\u0300i-lie\u0323\u0302u"
	f := newFixture(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	place := filepath.Join(filepath.Dir(f.worktree), onDisk)
	if err := os.MkdirAll(place, 0o700); err != nil {
		t.Fatal(err)
	}
	f.auth.UserSaid("Xem " + filepath.Join(filepath.Dir(f.worktree), typed) + " nh\u00e9")
	if allow, refusal := f.auth.AutoRead(filepath.Join(place, "a.txt")); allow || refusal != "" {
		t.Errorf("AutoRead = %v, %q; want the user to decide about a place they have named", allow, refusal)
	}
}

// An ask rule asks each time, so "don't ask again" is not offered for it.
func TestAnAskRuleOffersNoRuleThatWouldNotHold(t *testing.T) {
	t.Parallel()
	f := newFixture(t, config.PermissionsConfig{AskCommands: []string{"git push"}}, true)
	if plan := f.auth.EvaluateShell("git push origin main"); plan.Decision != agent.DecisionAsk || plan.CanPersistPrefix || len(f.auth.PersistPreview(plan)) != 0 {
		t.Errorf("%+v", plan)
	}
}
