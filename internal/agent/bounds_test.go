package agent_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestOwnedPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		owns []string
		path string
		want bool
	}{
		{nil, "any/file.go", false},
		{[]string{"internal/api"}, "internal/api/a.go", true},
		{[]string{"internal/api/"}, "internal/api/deep/a.go", true},
		{[]string{"internal/api"}, "internal/api2/a.go", false},
		{[]string{"internal/api"}, "internal/api/../ui/a.go", false},
		{[]string{"./go.mod"}, "go.mod", true},
		{[]string{"cmd/*.go"}, "cmd/a.go", true},
		{[]string{"cmd/*.go"}, "cmd/x/a.go", false},
		{[]string{"**/*_test.go"}, "a/b/c_test.go", true},
		{[]string{"**/*_test.go"}, "c_test.go", true},
		{[]string{"docs", "README.md"}, "README.md", true},
		{[]string{"app/[id]/page.tsx"}, "app/[id]/page.tsx", true},
		{[]string{"app/[id]"}, "app/[id]/page.tsx", true},
		{[]string{"app/[id]/*.tsx"}, "app/[id]/page.tsx", true},
		{[]string{"app/[id]"}, "app/i/page.tsx", false},
	} {
		if got := agent.OwnedOnly(tc.owns)(tc.path) == ""; got != tc.want {
			t.Errorf("%q may change %s: %t, want %t", tc.owns, tc.path, got, tc.want)
		}
	}
}

func TestForbiddenPathsAreNeitherReadNorChanged(t *testing.T) {
	t.Parallel()
	parent, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell: "zsh", Config: config.PermissionsConfig{DefaultMode: "auto"}, WorktreeRoot: t.TempDir(), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	child := parent.NarrowChild(false, nil).WithBounds(agent.Bounds{Refuse: agent.OwnedOnly([]string{"src", "solution"}), Forbidden: []string{"solution/**"}, NoNetwork: true})
	if dec, reason := child.CheckRead("solution/answer.go"); dec != agent.DecisionDeny || !strings.Contains(reason, agent.OutOfBounds) {
		t.Errorf("reading it: %v, %q", dec, reason)
	}
	if why := child.ChangeOutOfBounds("solution/answer.go"); why == "" {
		t.Error("it may be changed, although it is owned and forbidden")
	}
	if why := child.ChangeOutOfBounds("src/a.go"); why != "" {
		t.Errorf("its own file: %s", why)
	}
	if why := child.ChangeOutOfBounds("lib/a.go"); !strings.Contains(why, "not among the paths it owns (src, solution)") {
		t.Errorf("another's file: %q", why)
	}
	if plan := child.EvaluateShell("cat solution/answer.go"); plan.Decision != agent.DecisionDeny {
		t.Errorf("a command reads it: %+v", plan)
	}
	// Nobody is asked about a forbidden path, and one does not make the rest ask.
	if plan := child.EvaluateShell("git show HEAD:solution/answer.go"); plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, agent.OutOfBounds) {
		t.Errorf("git may show it: %+v", plan)
	}
	if plan := child.EvaluateShell("python3 x.py"); plan.Decision != agent.DecisionAllow {
		t.Errorf("a script needs an answer: %+v", plan)
	}
	if plan := child.EvaluateShell("curl https://example.com"); plan.Decision != agent.DecisionDeny || !strings.Contains(plan.Reason, agent.OutOfBounds) {
		t.Errorf("a command uses the network: %+v", plan)
	}
	if dec, _ := child.EvaluateDomain("example.com"); dec != agent.DecisionDeny {
		t.Error("a tool may fetch from the network")
	}
	if err := parent.SetMode(agent.ModePlan); err != nil || child.Mode() != agent.ModePlan {
		t.Errorf("a child keeps working in plan mode: %v, %s", err, child.Mode())
	}
	approved := child.WithBounds(agent.Bounds{Mode: agent.NewOwnMode(agent.ModeAuto)})
	if approved.Mode() != agent.ModeAuto || approved.EvaluateShell("make things").Decision != agent.DecisionAllow {
		t.Errorf("approved work stops in plan mode: %s, %+v", approved.Mode(), approved.EvaluateShell("make things"))
	}
	// Going round the modes of the session gives the others nothing.
	careful := agent.NewOwnMode(agent.ModeDefault)
	one, two := child.WithBounds(agent.Bounds{Mode: careful}), child.WithBounds(agent.Bounds{Mode: careful})
	for range 4 {
		if parent.CycleMode(); one.Mode() != agent.ModeDefault {
			t.Errorf("with the session in %s mode it works in %s mode", parent.Mode(), one.Mode())
		}
	}
	if err := one.EnableAcceptEdits(); err != nil || two.Mode() != agent.ModeAcceptEdits || parent.Mode() != agent.ModePlan {
		t.Errorf("accepting edits: %v, %s, and the session is in %s mode", err, two.Mode(), parent.Mode())
	}
	if dec, _ := parent.CheckRead("solution/answer.go"); dec != agent.DecisionAllow || parent.ChangeOutOfBounds("lib/a.go") != "" {
		t.Error("the bounds of the child hold for the session too")
	}
}
