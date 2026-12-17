package agent_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestSubagentFollowsModeSwitchedAfterSpawn(t *testing.T) {
	t.Parallel()
	parent, worktree, _ := newPlainAuthorizer(t, config.PermissionsConfig{}, true)
	child := parent.NarrowChild(false, nil)
	wtChild := child.WithWorktreeRoot(worktree)

	if got := child.CheckEdit("x"); got != agent.DecisionAsk {
		t.Fatalf("child CheckEdit in default mode = %v, want Ask", got)
	}
	if got := child.EvaluateShell("cat /proc/meminfo"); got.Decision != agent.DecisionAsk {
		t.Fatalf("child /proc read in default mode = %v, want Ask", got.Decision)
	}
	if child.CycleMode() != agent.ModeDefault || parent.Mode() != agent.ModeDefault {
		t.Fatal("a sub-agent must not cycle the session mode")
	}

	parent.CycleMode() // acceptEdits
	for name, a := range map[string]*agent.Authorizer{"child": child, "worktree child": wtChild} {
		if got := a.CheckEdit("x"); got != agent.DecisionAllow {
			t.Errorf("%s CheckEdit after switch to acceptEdits = %v, want Allow", name, got)
		}
	}
	parent.CycleMode() // auto
	for name, a := range map[string]*agent.Authorizer{"child": child, "worktree child": wtChild} {
		if a.Mode() != agent.ModeAuto {
			t.Errorf("%s Mode = %v, want auto", name, a.Mode())
		}
		if got := a.EvaluateShell("cat /proc/meminfo"); got.Decision != agent.DecisionAllow {
			t.Errorf("%s /proc read after switch to auto = %v (%q), want Allow", name, got.Decision, got.Reason)
		}
	}
	parent.CycleMode() // plan
	if got := child.CheckEdit("x"); got != agent.DecisionDeny {
		t.Errorf("child CheckEdit after switch to plan = %v, want Deny", got)
	}
}

func TestGrantInOneAgentAppliesToWholeSession(t *testing.T) {
	t.Parallel()
	parent, _, permFile := newPlainAuthorizer(t, config.PermissionsConfig{}, true)
	first, sibling := parent.NarrowChild(false, nil), parent.NarrowChild(false, nil)

	plan := first.EvaluateShell("cargo test")
	if plan.Decision != agent.DecisionAsk || !plan.CanPersistPrefix {
		t.Fatalf("child cargo test = %+v, want Ask offering don't-ask-again", plan)
	}
	if got := first.PersistPreview(plan); !slices.Equal(got, []string{"cargo test"}) {
		t.Fatalf("PersistPreview = %v, want [cargo test]", got)
	}
	// A second agent queued the same prompt before the answer.
	queued := sibling.EvaluateShell("cargo test")
	if queued.Decision != agent.DecisionAsk {
		t.Fatalf("sibling before the grant = %v, want Ask", queued.Decision)
	}

	if err := first.PersistShellPrefixes(plan.PersistPrefixes); err != nil {
		t.Fatalf("child PersistShellPrefixes: %v", err)
	}
	for name, a := range map[string]*agent.Authorizer{"parent": parent, "granting child": first, "sibling": sibling} {
		if got := a.EvaluateShell("cargo test --lib"); got.Decision != agent.DecisionAllow {
			t.Errorf("%s after the grant = %v (%q), want Allow", name, got.Decision, got.Reason)
		}
	}
	if got := sibling.Reevaluate("cargo test"); got.Decision != agent.DecisionAllow {
		t.Errorf("Reevaluate of the queued prompt = %v, want Allow", got.Decision)
	}
	saved, err := os.ReadFile(permFile)
	if err != nil || !strings.Contains(string(saved), "cargo test") {
		t.Errorf("permissions.yaml = %q (%v), want the grant saved", saved, err)
	}

	if err := sibling.EnableAcceptEdits(); err != nil {
		t.Fatalf("child EnableAcceptEdits: %v", err)
	}
	if got := parent.CheckEdit("x"); got != agent.DecisionAllow {
		t.Errorf("parent CheckEdit after a child chose accept edits = %v, want Allow", got)
	}
}

func TestAcceptEditsAnswerDoesNotLowerAutoMode(t *testing.T) {
	t.Parallel()
	parent, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{DefaultMode: "auto"}, true)
	if err := parent.NarrowChild(false, nil).EnableAcceptEdits(); err != nil {
		t.Fatal(err)
	}
	if parent.Mode() != agent.ModeAuto {
		t.Errorf("Mode = %v, want auto kept", parent.Mode())
	}
}

func TestReadOnlySubagentStaysPlanWhateverTheSessionMode(t *testing.T) {
	t.Parallel()
	parent, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{}, true)
	ro := parent.NarrowChild(true, nil)
	nested := ro.NarrowChild(false, nil)
	parent.CycleMode()
	parent.CycleMode() // auto

	for name, a := range map[string]*agent.Authorizer{"read-only child": ro, "child of read-only child": nested} {
		if a.Mode() != agent.ModePlan {
			t.Errorf("%s Mode = %v, want plan", name, a.Mode())
		}
		if got := a.CheckEdit("x"); got != agent.DecisionDeny {
			t.Errorf("%s CheckEdit = %v, want Deny", name, got)
		}
		if got := a.EvaluateShell("cat /proc/meminfo"); got.Decision != agent.DecisionDeny {
			t.Errorf("%s shell = %v, want Deny", name, got.Decision)
		}
		if err := a.PersistShellPrefixes([]string{"cargo test"}); err == nil {
			t.Errorf("%s PersistShellPrefixes succeeded, want refusal", name)
		}
		if err := a.EnableAcceptEdits(); err == nil {
			t.Errorf("%s EnableAcceptEdits succeeded, want refusal", name)
		}
	}
	if parent.Mode() != agent.ModeAuto {
		t.Errorf("parent Mode = %v, want auto", parent.Mode())
	}
}

func TestSubagentExtraDenyStaysWithThatSubagent(t *testing.T) {
	t.Parallel()
	parent, _, _ := newPlainAuthorizer(t, config.PermissionsConfig{AllowCommands: []string{"go test"}}, true)
	narrowed := parent.NarrowChild(false, []string{"go test"})
	sibling := parent.NarrowChild(false, nil)

	if got := narrowed.EvaluateShell("go test ./..."); got.Decision != agent.DecisionDeny {
		t.Errorf("narrowed child = %v, want Deny", got.Decision)
	}
	if got := narrowed.WithWorktreeRoot(t.TempDir()).EvaluateShell("go test ./..."); got.Decision != agent.DecisionDeny {
		t.Errorf("narrowed child in a task worktree = %v, want Deny", got.Decision)
	}
	for name, a := range map[string]*agent.Authorizer{"parent": parent, "sibling": sibling} {
		if got := a.EvaluateShell("go test ./..."); got.Decision != agent.DecisionAllow {
			t.Errorf("%s = %v (%q), want Allow", name, got.Decision, got.Reason)
		}
	}
	if err := sibling.PersistShellPrefixes([]string{"go vet"}); err != nil {
		t.Fatal(err)
	}
	if got := narrowed.EvaluateShell("go test ./..."); got.Decision != agent.DecisionDeny {
		t.Errorf("narrowed child after a sibling's grant = %v, want Deny", got.Decision)
	}
}

func TestSessionGrantsAndModeSwitchesAreRaceFree(t *testing.T) {
	t.Parallel()
	parent, worktree, permFile := newPlainAuthorizer(t, config.PermissionsConfig{}, true)
	const agents = 8
	var wg sync.WaitGroup
	for i := range agents {
		child := parent.NarrowChild(i%3 == 0, []string{fmt.Sprintf("tool%d drop", i)})
		if i%2 == 0 {
			child = child.WithWorktreeRoot(worktree)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				_ = child.EvaluateShell("cat /proc/meminfo && tool" + fmt.Sprint(j))
				_ = child.CheckEdit("x")
				_ = child.Mode()
				_ = child.PersistShellPrefixes([]string{fmt.Sprintf("tool%d-%d", i, j)})
				_ = child.EnableAcceptEdits()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			parent.CycleMode()
			_ = parent.EvaluateShell("cargo test")
		}
	}()
	wg.Wait()

	for i := range agents {
		if i%3 == 0 {
			continue // read-only children cannot grant
		}
		cmd := fmt.Sprintf("tool%d-19 --flag", i)
		if got := parent.EvaluateShell(cmd); got.Decision != agent.DecisionAllow {
			t.Errorf("%q after concurrent grants = %v, want Allow", cmd, got.Decision)
		}
	}
	saved, err := os.ReadFile(filepath.Clean(permFile))
	if err != nil || !strings.Contains(string(saved), "tool1-19") || !strings.Contains(string(saved), "tool7-19") {
		t.Errorf("permissions.yaml misses concurrent grants (%v):\n%s", err, saved)
	}
}
