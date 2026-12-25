//go:build integration

package main

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// The lead has a checkout without the work of its team. It has to see and test
// that work before it says that all is done.
func TestTheLeadTestsWhatItsTeamHandedIn(t *testing.T) {
	r := newChangesRigWith(t, "http://127.0.0.1:1/v1", "permissions:\n  deny_commands: [\"cal\"]\n")
	put(t, r.repo, "api/a.txt", "a\n", 0o644)
	put(t, r.repo, "ui/b.txt", "b\n", 0o644)
	r.git(r.repo, "add", "-A")
	r.git(r.repo, "commit", "-m", "files")
	if err := r.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
		t.Fatal(err)
	}
	h := &teamHost{app: r.app, run: team.Run{ID: "res1"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	ask := func(command string) string {
		t.Helper()
		out, err := h.Result(t.Context(), command)
		if err != nil {
			t.Fatalf("%q: %v", command, err)
		}
		return out
	}
	if out := ask(""); !strings.Contains(out, "nobody has changed a file") {
		t.Errorf("without a member that writes: %s", out)
	}
	tree, err := h.openTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if out := ask(""); !strings.Contains(out, "nothing is handed in yet") {
		t.Errorf("before anything is handed in: %s", out)
	}
	for name, file := range map[string]string{"ann": "api/a.txt", "bo": "ui/new.txt"} {
		dir, err := tree.Place(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		put(t, dir, file, "by "+name+"\n", 0o644)
		if _, err := tree.Submit(t.Context(), name, agent.OwnedOnly([]string{file})); err != nil {
			t.Fatal(err)
		}
	}

	if out := ask(""); !strings.Contains(out, "changed: api/a.txt, ui/new.txt") || !strings.Contains(out, "+by ann") || !strings.Contains(out, "+by bo") {
		t.Errorf("the changes: %s", out)
	}
	if out := ask("cat api/a.txt ui/new.txt; echo left > ui/junk.txt; exit 3"); !strings.HasPrefix(out, "exit code 3\nby ann\nby bo") {
		t.Errorf("a command on the work of both: %q", out)
	}
	if out := ask("ls ui"); out != "exit code 0\nb.txt\nnew.txt" {
		t.Errorf("after a command that left a file: %q", out)
	}
	if out := ask(""); strings.Contains(out, "junk") {
		t.Errorf("a command changed the result: %s", out)
	}
	if out := ask("seq 1 9000"); len(out) > teamResultBytes+200 || !strings.Contains(out, "the beginning is left out") || !strings.HasSuffix(out, "\n9000") {
		t.Errorf("%d bytes of a long output end in %q", len(out), out[max(0, len(out)-40):])
	}
	if _, err := h.Result(t.Context(), "cal"); err == nil || !strings.Contains(err.Error(), "denied by policy") {
		t.Errorf("a command that the user forbids: %v", err)
	}

	// The next command would clear the worktree of a member with that name.
	if _, err := h.Open(t.Context(), team.Member{Name: checksPlace, Spec: team.MemberSpec{Role: "x", Worktree: true}}, nil, nil); err == nil {
		t.Error("a member has the place of the commands")
	}
	for _, name := range []string{"ann", "bo"} {
		if err := h.Leave(t.Context(), team.Member{Name: name, Spec: team.MemberSpec{Worktree: true}}, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	if said := h.Over(t.Context()); !strings.Contains(said, "/worktrees apply") {
		t.Errorf("at the end the user is told %q", said)
	}
	if left := r.git(r.repo, "worktree", "list"); strings.Count(left, "\n") > 2 || strings.Contains(left, checksPlace) {
		t.Errorf("worktrees after the end:\n%s", left)
	}
}
