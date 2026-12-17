package agent_test

import (
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// hasExpansionOrRedirect reports whether the parsed command contains a
// substitution, parameter or arithmetic expansion, or any redirection.
func hasExpansionOrRedirect(cmd string) bool {
	prog, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	if err != nil {
		return false
	}
	found := false
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.ParamExp, *syntax.ArithmExp, *syntax.ProcSubst:
			found = true
		case *syntax.Stmt:
			if len(n.Redirs) > 0 {
				found = true
			}
		}
		return !found
	})
	return found
}

// hasStatements reports whether cmd parses to at least one command; an empty
// or comment-only input has nothing to chain after a safe first line.
func hasStatements(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	prog, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	return err != nil || len(prog.Stmts) > 0
}

func FuzzEvaluateShell(f *testing.F) {
	for _, seed := range []string{
		"git status",
		"git diff --no-index /dev/null /etc/passwd",
		"ls -la && cat README.md",
		"sed -i '' 's/a/b/g' README.md",
		"timeout 5 sh -c id",
		"cat $(id)",
		"cat `id`",
		"cat ${HOME}",
		"ls > out",
		"cat < /etc/passwd",
		"rm -rf .",
		"mkdir d && ls d",
		"''=zsh",
		"go test ./...",
		"git -c core.pager=id log",
		"find . -fprint0 x",
		"echo 'a\nb'",
		"time ls",
		"sh -c 'rm -rf /'",
		"bash <<'EOF'\nls ~\nEOF",
		"cat {~/.zsh_history,x}",
		"echo {1..100000}",
		"eval 'sh -c \"sh -c ls\"'",
		"nohup ls &",
	} {
		f.Add(seed)
	}

	def := newFixture(f, config.PermissionsConfig{
		DefaultMode:   "default",
		AllowCommands: []string{"go test", "git", "find", "echo"},
		DenyCommands:  []string{"rm -rf /"},
	}, true)
	edits := newFixture(f, config.PermissionsConfig{DefaultMode: "acceptEdits"}, true)
	auto := newFixture(f, config.PermissionsConfig{
		DefaultMode:  "auto",
		AskCommands:  []string{"make deploy"},
		DenyCommands: []string{"rm -rf /"},
	}, true)

	f.Fuzz(func(t *testing.T, cmd string) {
		// Auto mode lets the sandbox run expansions and redirections, so only
		// the plan's shape is checked there.
		if plan := auto.auth.EvaluateShell(cmd); plan.DirectArgv != nil && plan.Decision != agent.DecisionAllow {
			t.Fatalf("auto %q: DirectArgv %v with Decision %v", cmd, plan.DirectArgv, plan.Decision)
		}
		for _, auth := range []*agent.Authorizer{def.auth, edits.auth} {
			plan := auth.EvaluateShell(cmd)
			if plan.DirectArgv != nil && plan.Decision != agent.DecisionAllow {
				t.Fatalf("%q: DirectArgv %v with Decision %v", cmd, plan.DirectArgv, plan.Decision)
			}
			if plan.Decision != agent.DecisionAllow && hasStatements(cmd) {
				// A command that is not safe alone must not become safe
				// behind a safe first line.
				if chained := auth.EvaluateShell("ls\n" + cmd); chained.Decision == agent.DecisionAllow {
					t.Fatalf("%q is %v alone but Allow after a safe first line", cmd, plan.Decision)
				}
			}
			if plan.Decision != agent.DecisionAllow {
				continue
			}
			for _, marker := range []string{"$(", "`", "${"} {
				if strings.Contains(cmd, marker) {
					t.Fatalf("%q contains %q but was allowed", cmd, marker)
				}
			}
			if hasExpansionOrRedirect(cmd) {
				t.Fatalf("%q has an expansion or redirection but was allowed", cmd)
			}
		}
	})
}
