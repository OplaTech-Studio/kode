//go:build integration

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/team"
)

// The lead has a checkout without the work of its team. It has to see and test
// that work before it says that all is done.
func TestTheLeadTestsWhatItsTeamHandedIn(t *testing.T) {
	t.Parallel()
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
	if said := h.Over(t.Context()); !strings.Contains(said, "/worktrees apply") || strings.Contains(said, "not handed in") {
		t.Errorf("at the end the user is told %q", said)
	}
	if left := r.git(r.repo, "worktree", "list"); strings.Count(left, "\n") > 2 || strings.Contains(left, checksPlace) {
		t.Errorf("worktrees after the end:\n%s", left)
	}
}

// Leads copied the work of their team into the checkout through temporary files, as
// that is where the user had asked for it.
func TestTheLeadPutsTheWorkOfItsTeamIntoTheCheckout(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	dir := t.TempDir()
	host := func() *teamHost {
		return &teamHost{app: r.app, run: team.Run{ID: "res2"}, dir: dir, wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	}
	h := host()
	deliver := func(want string) {
		t.Helper()
		out, err := h.Deliver(t.Context())
		if err != nil {
			out = err.Error()
		}
		if !strings.Contains(out, want) {
			t.Errorf("got %q, want %q", out, want)
		}
	}
	setMode := func(mode agent.Mode) {
		t.Helper()
		if err := r.app.Authorizer.SetMode(mode); err != nil {
			t.Fatal(err)
		}
	}
	deliver("end the team, and kode offers them the command") // default mode, and nobody can be asked
	setMode(agent.ModeAuto)
	deliver("nobody has changed a file")
	tree, err := h.openTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	deliver("nothing is handed in yet")
	handIn := func(name, file, text string) {
		t.Helper()
		dir, err := tree.Place(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		put(t, dir, file, text, 0o644)
		if _, err := tree.Submit(t.Context(), name, agent.OwnedOnly([]string{file})); err != nil {
			t.Fatal(err)
		}
	}
	handIn("ann", "api/new.txt", "one\n")
	put(t, r.repo, "old.txt", "the user is at it\n", 0o644)
	setMode(agent.ModeDefault) // it asks before it changes a file, and so before it changes many
	r.app.confirmHere = answers(false)
	deliver("the user does not want it")
	setMode(agent.ModePlan)
	deliver("end the team, and kode offers them the command")
	setMode(agent.ModeDefault)
	r.app.confirmHere = answers(true)
	deliver("not committed: 1 file")
	setMode(agent.ModeAuto)
	deliver("has all of it already")
	tree.Suspend()
	h = host() // as the next process does
	deliver("has all of it already")
	if tree, err = h.openTree(t.Context()); err != nil {
		t.Fatal(err)
	}
	handIn("ann", "api/new.txt", "one\ntwo\n") // what came later goes on top
	deliver("not committed: 1 file")
	if got := r.read(r.repo, "api/new.txt") + r.read(r.repo, "old.txt"); got != "one\ntwo\nthe user is at it\n" {
		t.Errorf("the checkout has %q", got)
	}
	handIn("bo", "old.txt", "by bo\n")
	deliver("do not fit the files of " + r.repo + ", which are as they were")
	put(t, r.repo, "old.txt", "old\n", 0o644)
	deliver("not committed: 1 file")
	if said := h.Over(t.Context()); !strings.Contains(said, "is in your checkout, not committed; /worktrees remove team-res2-result") || r.app.nextCommand.Load() != nil {
		t.Errorf("at the end: %q, next %v", said, r.app.nextCommand.Load())
	}
}

// The lead puts the first part into the checkout, and the team is ended, by the user or at its
// limit, when more was handed in. The command that kode offers then brings what came later, also
// when the user has gone on with the first part.
func TestWhatCameAfterADeliveryCanStillBeApplied(t *testing.T) {
	t.Parallel()
	for _, edited := range []bool{false, true} {
		r := newTreeRig(t)
		r.notices()
		if err := r.app.Authorizer.SetMode(agent.ModeAuto); err != nil {
			t.Fatal(err)
		}
		h := &teamHost{app: r.app, run: team.Run{ID: "res3"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
		tree, err := h.openTree(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		handIn := func(name, file, text string) {
			t.Helper()
			dir, err := tree.Place(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			put(t, dir, file, text, 0o644)
			if _, err := tree.Submit(t.Context(), name, anything); err != nil {
				t.Fatal(err)
			}
		}
		handIn("ann", "api/a.txt", "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n")
		if _, err := h.Deliver(t.Context()); err != nil {
			t.Fatal(err)
		}
		mine := "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n"
		if edited { // the user goes on with what they got
			mine = "ONE, and better\ntwo\nthree\nfour\nfive\nsix\nseven\n"
			put(t, r.repo, "api/a.txt", mine, 0o644)
		}
		handIn("bo", "ui/b.txt", "b\nmore\n")
		said := h.Over(t.Context())
		if !strings.Contains(said, "/worktrees apply team-res3-result puts it") {
			t.Fatalf("at the end: %q", said)
		}
		out := r.run("apply team-res3-result")
		if got := r.read(r.repo, "ui/b.txt") + r.read(r.repo, "api/a.txt"); got != "b\nmore\n"+mine || !strings.Contains(out, "applied 1 file") {
			t.Errorf("the checkout has %q after %q", got, out)
		}
		if asked := strings.Join(r.term.asked, "\n"); strings.Contains(out, "not applied") || strings.Contains(asked, "not fit") {
			t.Errorf("what the checkout has got already is taken for a conflict: asked %q, said %q", asked, out)
		}
	}
}

// /swarm stop ends members in the middle of their work. That stays in their worktrees, and
// nothing said so but the list of /worktrees.
func TestTheUserHearsOfWorkThatWasNotHandedIn(t *testing.T) {
	t.Parallel()
	for _, handsIn := range []bool{false, true} {
		r := newTreeRig(t)
		r.notices()
		h := &teamHost{app: r.app, run: team.Run{ID: "res4"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
		tree, err := h.openTree(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ann", "bo"} {
			dir, err := tree.Place(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			put(t, dir, name+".txt", "by "+name+"\n", 0o644)
		}
		want := "the team handed in no files. Work that was not handed in is kept too: that of ann (/worktrees team-res4-ann shows it), that of bo"
		if handsIn {
			if _, err := tree.Submit(t.Context(), "bo", anything); err != nil {
				t.Fatal(err)
			}
			want = "into your checkout. Work that was not handed in is kept too: that of ann (/worktrees team-res4-ann shows it)"
		}
		for _, name := range []string{"ann", "bo"} {
			_ = h.Leave(t.Context(), team.Member{Name: name, Spec: team.MemberSpec{Worktree: true}}, nil, true)
		}
		if said := h.Over(t.Context()); !strings.Contains(said, want) || handsIn && strings.Contains(said, "that of bo") {
			t.Errorf("at the end: %q", said)
		}
	}
}

// A team begins at the last commit. Before its members work on files that the user has changed
// since, the lead and the user hear which those are.
func TestWhatTheUserHasNotCommittedIsNamed(t *testing.T) {
	t.Parallel()
	r := newTreeRig(t)
	said := r.notices()
	h := &teamHost{app: r.app, run: team.Run{ID: "res6"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	if got := h.Missing(t.Context()); got != "" {
		t.Errorf("with nothing changed: %q", got)
	}
	put(t, r.repo, "old.txt", "the user is at it\n", 0o644)
	put(t, r.repo, "một tệp mới.txt", "new\n", 0o644)
	if got := h.Missing(t.Context()); got != "old.txt, một tệp mới.txt" || !strings.Contains(said.String(), "without what you have not committed: old.txt, một tệp mới.txt") {
		t.Errorf("the members do not see %q; the user hears %q", got, said.String())
	}
	if _, err := h.openTree(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.Missing(t.Context()); got != "" {
		t.Errorf("once the team has begun: %q", got)
	}
}

// Who has their home under git, and a team at work in it, is asked before a file is put where
// their keys are, also in the modes that ask about no other.
func TestTheWorkOfATeamChangesNoSecretUnasked(t *testing.T) {
	r := newTreeRig(t)
	t.Setenv("HOME", r.repo)
	r.changesRig = openChangesRig(t, r.app.Workspace.HomeDir, r.repo, r.git)
	h := &teamHost{app: r.app, run: team.Run{ID: "res7"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	tree, err := h.openTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"ann": "api/new.txt", "bo": ".ssh/authorized_keys"} {
		dir, err := tree.Place(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		put(t, dir, file, "x\n", 0o600)
		if _, err := tree.Submit(t.Context(), name, agent.OwnedOnly([]string{file})); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	says := func(yes bool) func(context.Context, string, string, []string, string) (bool, error) {
		return func(_ context.Context, _, _ string, items []string, _ string) (bool, error) {
			asked = items
			return yes, nil
		}
	}
	for _, tc := range []struct {
		mode      agent.Mode
		answer    func(context.Context, string, string, []string, string) (bool, error)
		want, key string
	}{
		{agent.ModeAuto, says(true), "credentials or what runs by itself there; here the user puts it into the checkout", "(none)"},
		{agent.ModeAcceptEdits, nil, "credentials or what runs by itself there; here the user puts it into the checkout", "(none)"},
		{agent.ModeAcceptEdits, says(false), "the user does not want it", "(none)"},
		{agent.ModeAcceptEdits, says(true), "not committed: 2 files", "x\n"},
	} {
		if err := r.app.Authorizer.SetMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		r.app.confirmHere = tc.answer
		out, err := h.Deliver(t.Context())
		if err != nil {
			out = err.Error()
		}
		if got := r.read(r.repo, ".ssh/authorized_keys"); !strings.Contains(out, tc.want) || got != tc.key {
			t.Errorf("%s: %q, and the checkout has %q", tc.mode, out, got)
		}
	}
	if len(asked) != 2 || !strings.HasPrefix(asked[0], ".ssh/authorized_keys (") || asked[1] != "api/new.txt" {
		t.Errorf("the user is asked about %q", asked)
	}
}

// Stopping a team after a limit pause ends it without running Leave(..., over=true) on each
// member. Over must still drop clean member worktrees, report only unsubmitted ones, and
// release every directory flock.
func TestOverDropsCleanMemberWorktreesAndReleasesLocks(t *testing.T) {
	r := newTreeRig(t)
	r.notices()
	h := &teamHost{app: r.app, run: team.Run{ID: "res8"}, dir: t.TempDir(), wake: func() {}, refresh: func() {}, saved: map[string]int64{}}
	tree, err := h.openTree(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	annDir, err := tree.Place(t.Context(), "ann")
	if err != nil {
		t.Fatal(err)
	}
	put(t, annDir, "api/a.txt", "by ann\n", 0o644)
	if _, err := tree.Submit(t.Context(), "ann", anything); err != nil {
		t.Fatal(err)
	}
	boDir, err := tree.Place(t.Context(), "bo")
	if err != nil {
		t.Fatal(err)
	}
	put(t, boDir, "ui/b.txt", "by bo unsubmitted\n", 0o644)

	said := h.Over(t.Context())
	if strings.Contains(said, "that of ann") {
		t.Errorf("clean member worktree was falsely reported as unsubmitted: %q", said)
	}
	if !strings.Contains(said, "/worktrees apply team-res8-result") || !strings.Contains(said, "that of bo (/worktrees team-res8-bo shows it)") {
		t.Errorf("unexpected Over summary: %q", said)
	}
	if list := r.git(r.repo, "worktree", "list"); strings.Contains(list, "team-res8-ann") {
		t.Errorf("clean member worktree leaked after Over:\n%s", list)
	}
	unlock, err := config.TryLockDir(boDir)
	if err != nil {
		t.Errorf("flock leaked on unsubmitted member worktree %s: %v", boDir, err)
	} else {
		unlock()
	}
}
