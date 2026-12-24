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
		{nil, "any/file.go", true},
		{[]string{}, "any/file.go", false},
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
		if got := (agent.Bounds{Owns: tc.owns}).MayChange(tc.path); got != tc.want {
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
	child := parent.NarrowChild(false, nil).WithBounds(agent.Bounds{Owns: []string{"src", "solution"}, Forbidden: []string{"solution/**"}})
	if dec, reason := child.CheckRead("solution/answer.go"); dec != agent.DecisionDeny || !strings.Contains(reason, "solution/**") {
		t.Errorf("reading it: %v, %q", dec, reason)
	}
	if why := child.OutOfBounds("solution/answer.go"); why == "" {
		t.Error("it may be changed, although it is owned and forbidden")
	}
	if why := child.OutOfBounds("src/a.go"); why != "" {
		t.Errorf("its own file: %s", why)
	}
	if why := child.OutOfBounds("lib/a.go"); !strings.Contains(why, "not among the paths you own (src, solution)") {
		t.Errorf("another's file: %q", why)
	}
	if plan := child.EvaluateShell("cat solution/answer.go"); plan.Decision != agent.DecisionDeny {
		t.Errorf("a command reads it: %+v", plan)
	}
	if dec, _ := parent.CheckRead("solution/answer.go"); dec != agent.DecisionAllow || parent.OutOfBounds("lib/a.go") != "" {
		t.Error("the bounds of the child hold for the session too")
	}
}
