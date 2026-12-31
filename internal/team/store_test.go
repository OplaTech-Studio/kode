package team_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/team"
)

const runID = "run1"

// board opens the state.db at path as a kode process of its own would.
func board(t *testing.T, path string) *team.Store {
	t.Helper()
	db := sqlite.NewLazy(path, team.Migrations())
	t.Cleanup(func() { _ = db.Close() })
	return team.NewStore(db, time.Now, func(s string) string { return strings.ReplaceAll(s, "SECRET", "[redacted]") })
}

// newBoard is a board with an active run and members a and b.
func newBoard(t *testing.T, limits team.Limits) (*team.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s := board(t, path)
	must(t, s.CreateRun(t.Context(), team.Run{ID: runID, SessionID: "s1", Kind: "swarm", Goal: "review", Limits: limits}))
	for _, name := range []string{"a", "b"} {
		must(t, s.PutMember(t.Context(), runID, name, team.MemberSpec{Role: "reviews " + name}))
	}
	return s, path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), part) {
		t.Errorf("got error %v, want one with %q", err, part)
	}
}

func addTask(t *testing.T, s *team.Store, in team.NewTask) int {
	t.Helper()
	id, err := s.CreateTask(t.Context(), runID, team.Lead, in)
	must(t, err)
	return id
}

// states is the board as "1:ready/ 2:claimed/a".
func states(t *testing.T, s *team.Store) string {
	t.Helper()
	tasks, err := s.Tasks(t.Context(), runID)
	must(t, err)
	parts := make([]string, len(tasks))
	for i, task := range tasks {
		parts[i] = fmt.Sprintf("%d:%s/%s", task.ID, task.State, task.Owner)
	}
	return strings.Join(parts, " ")
}

func wantStates(t *testing.T, s *team.Store, want string) {
	t.Helper()
	if got := states(t, s); got != want {
		t.Errorf("board = %q, want %q", got, want)
	}
}

func TestOnlyOneMemberClaimsATask(t *testing.T) {
	t.Parallel()
	first, path := newBoard(t, team.Limits{})
	const tasks, members = 8, 4
	for range tasks {
		addTask(t, first, team.NewTask{Title: "look"})
	}
	var mu sync.Mutex
	won := map[int]string{}
	var wg sync.WaitGroup
	for m := range members {
		s, name := board(t, path), fmt.Sprintf("m%d", m) // a process each
		wg.Go(func() {
			for id := 1; id <= tasks; id++ {
				err := s.Claim(context.Background(), runID, id, name)
				mu.Lock()
				switch other := won[id]; {
				case err == nil && other != "":
					t.Errorf("task %d went to %s and %s", id, other, name)
				case err == nil:
					won[id] = name
				case !strings.Contains(err.Error(), "claim another one"):
					t.Errorf("%s was told %q", name, err)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(won) != tasks {
		t.Errorf("%d of %d tasks were claimed", len(won), tasks)
	}
}

func TestMembersTakeEveryTaskOnce(t *testing.T) {
	t.Parallel()
	first, path := newBoard(t, team.Limits{})
	for range 12 {
		addTask(t, first, team.NewTask{Title: "look"})
	}
	var mu sync.Mutex
	var done []int
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		s := board(t, path)
		wg.Go(func() {
			for {
				task, ok, err := s.NextTask(context.Background(), runID, name)
				if err != nil {
					t.Error(err)
				}
				if err != nil || !ok {
					return
				}
				if err := s.CompleteTask(context.Background(), runID, task.ID, name, []string{"read it"}, ""); err != nil {
					t.Error(err)
				}
				mu.Lock()
				done = append(done, task.ID)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.Sort(done)
	if len(done) != 12 || len(slices.Compact(done)) != 12 {
		t.Errorf("done: %v", done)
	}
}

func TestATaskWaitsForWhatItDependsOn(t *testing.T) {
	t.Parallel()
	s, _ := newBoard(t, team.Limits{})
	ctx := t.Context()
	addTask(t, s, team.NewTask{Title: "schema"})
	addTask(t, s, team.NewTask{Title: "handler", DependsOn: []int{1}})
	addTask(t, s, team.NewTask{Title: "docs", DependsOn: []int{1, 2}, Owner: "b"})
	wantStates(t, s, "1:ready/ 2:pending/ 3:pending/b")
	wantErr(t, s.Claim(ctx, runID, 2, "a"), "task 2 waits for 1")
	wantErr(t, s.CompleteTask(ctx, runID, 2, team.Lead, []string{"x"}, ""), "still waits for 1")

	must(t, s.Claim(ctx, runID, 1, "a"))
	wantErr(t, s.CompleteTask(ctx, runID, 1, "a", nil, " "), "what shows that it is done")
	must(t, s.CompleteTask(ctx, runID, 1, "a", []string{"go test ./... exit 0"}, ""))
	wantStates(t, s, "1:completed/a 2:ready/ 3:pending/b")
	must(t, s.CompleteTask(ctx, runID, 2, team.Lead, nil, "nothing to change"))
	wantStates(t, s, "1:completed/a 2:completed/ 3:claimed/b") // its owner's at once
	task, ok, err := s.NextTask(ctx, runID, "b")
	must(t, err)
	if !ok || task.ID != 3 {
		t.Errorf("b gets %+v, %t", task, ok)
	}
	if _, err := s.CreateTask(ctx, runID, team.Lead, team.NewTask{Title: "x", DependsOn: []int{4}}); err == nil {
		t.Error("a task depends on itself")
	}
	if _, err := s.CreateTask(ctx, runID, team.Lead, team.NewTask{Title: "x", DependsOn: []int{9}}); !errors.Is(err, team.ErrNotFound) {
		t.Errorf("a task depends on one that is not there: %v", err)
	}
	wantStates(t, s, "1:completed/a 2:completed/ 3:claimed/b") // neither was kept
}

func TestWhoMayChangeATask(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, by string
		change   team.TaskChange
		err      string // part of it; "" when it is allowed
		want     string
	}{
		{"its owner starts it", "a", team.TaskChange{State: team.TaskInProgress}, "", "1:in_progress/a"},
		{"its owner is stuck", "a", team.TaskChange{State: team.TaskBlocked, Note: "no access"}, "", "1:blocked/a"},
		{"another member", "b", team.TaskChange{State: team.TaskFailed}, "belongs to a", "1:claimed/a"},
		{"its owner hands it on", "a", team.TaskChange{Owner: "b"}, "only the lead", "1:claimed/a"},
		{"its owner cancels it", "a", team.TaskChange{State: team.TaskCancelled}, "only the lead", "1:claimed/a"},
		{"without evidence", "a", team.TaskChange{State: team.TaskCompleted}, "takes the evidence", "1:claimed/a"},
		{"nobody makes one ready", team.Lead, team.TaskChange{State: team.TaskReady}, "the board says", "1:claimed/a"},
		{"the lead hands it on", team.Lead, team.TaskChange{Owner: "b"}, "", "1:claimed/b"},
		{"the lead hands it to nobody known", team.Lead, team.TaskChange{Owner: "c"}, `no member "c"`, "1:claimed/a"},
		{"the lead frees it", team.Lead, team.TaskChange{Free: true}, "", "1:ready/"},
		{"the lead cancels it", team.Lead, team.TaskChange{State: team.TaskCancelled}, "", "1:cancelled/a"},
		// A state holds, whatever stands beside it.
		{"it is cancelled and freed", team.Lead, team.TaskChange{State: team.TaskCancelled, Free: true}, "", "1:cancelled/a"},
		{"it is cancelled, with its owner", team.Lead, team.TaskChange{State: team.TaskCancelled, Owner: "a"}, "", "1:cancelled/a"},
		{"it is cancelled, with another owner", team.Lead, team.TaskChange{State: team.TaskCancelled, Owner: "b"}, "", "1:cancelled/b"},
		{"it has failed, with another owner", team.Lead, team.TaskChange{State: team.TaskFailed, Owner: "b"}, "", "1:failed/b"},
		{"it is blocked and freed", team.Lead, team.TaskChange{State: team.TaskBlocked, Free: true}, "", "1:blocked/a"},
		{"a note alone", team.Lead, team.TaskChange{Note: "soon"}, "", "1:claimed/a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newBoard(t, team.Limits{})
			addTask(t, s, team.NewTask{Title: "look", Owner: "a"})
			if err := s.UpdateTask(t.Context(), runID, 1, tc.by, tc.change); tc.err == "" {
				must(t, err)
			} else {
				wantErr(t, err, tc.err)
			}
			wantStates(t, s, tc.want)
			if next, ok, err := s.NextTask(t.Context(), runID, "b"); err != nil || ok && next.State.Over() || ok && tc.change.State != "" {
				t.Errorf("b is given %+v, %v", next, err)
			}
		})
	}
}

func TestTasksOfAMemberThatEndsGoBackToTheBoard(t *testing.T) {
	t.Parallel()
	s, _ := newBoard(t, team.Limits{})
	addTask(t, s, team.NewTask{Title: "one", Owner: "a"})
	addTask(t, s, team.NewTask{Title: "two", Owner: "a", DependsOn: []int{1}})
	addTask(t, s, team.NewTask{Title: "three", Owner: "b"})
	must(t, s.EndMember(t.Context(), runID, "a", team.MemberStopped, "it was stopped"))
	wantStates(t, s, "1:ready/ 2:pending/ 3:claimed/b")
	tasks, err := s.Tasks(t.Context(), runID)
	must(t, err)
	if tasks[0].Note != "it was stopped" {
		t.Errorf("the note is %q", tasks[0].Note)
	}
	// It stood there while the next one had long been at work.
	must(t, s.UpdateTask(t.Context(), runID, 1, team.Lead, team.TaskChange{Owner: "b"}))
	must(t, s.UpdateTask(t.Context(), runID, 1, "b", team.TaskChange{State: team.TaskInProgress}))
	tasks, err = s.Tasks(t.Context(), runID)
	must(t, err)
	if tasks[0].Note != "" {
		t.Errorf("the note of the task under way is %q", tasks[0].Note)
	}
}

func TestAMessageArrivesOnce(t *testing.T) {
	t.Parallel()
	s, path := newBoard(t, team.Limits{})
	ctx := t.Context()
	send := func(key, body string) error {
		return s.Send(ctx, team.Run{ID: runID}, team.Message{From: "a", To: "b", Kind: team.MsgFinding, Body: body, Key: key})
	}
	must(t, send("k1", "first, with a SECRET"))
	must(t, send("k1", "first again"))
	must(t, send("k2", "second"))
	wantErr(t, send("k3", strings.Repeat("x", 17<<10)), "over the limit")
	wantErr(t, send("k4", " "), "empty")
	wantErr(t, s.Send(ctx, team.Run{ID: runID}, team.Message{From: "a", To: "c", Kind: team.MsgText, Body: "x", Key: "k5"}), `no member "c"`)

	read := func(s *team.Store) []string {
		mail, err := s.Unread(ctx, runID, "b")
		must(t, err)
		var bodies []string
		for _, m := range mail {
			bodies = append(bodies, m.Body)
		}
		return bodies
	}
	want := []string{"first, with a [redacted]", "second"}
	if got := read(s); !slices.Equal(got, want) {
		t.Fatalf("b got %q", got)
	}
	// Until the reader says that it has them, as after a crash, they are there.
	if got := read(board(t, path)); !slices.Equal(got, want) {
		t.Errorf("after a restart b got %q", got)
	}
	mail, err := s.Unread(ctx, runID, "b")
	must(t, err)
	must(t, s.MarkRead(ctx, runID, "b", mail[0].ID))
	if got := read(s); !slices.Equal(got, want[1:]) {
		t.Errorf("b still has %q", got)
	}
}

func TestLimitsOfARun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		limits team.Limits
		use    team.Usage
		over   string
		near   string
	}{
		{"none", team.Limits{}, team.Usage{InputTokens: 1e6, CostUSD: 50}, "", ""},
		{"below", team.Limits{InputTokens: 100, CostUSD: 1, Messages: 2, Minutes: 5}, team.Usage{InputTokens: 74, CostUSD: .7}, "", ""},
		{"near", team.Limits{InputTokens: 100, CostUSD: 1}, team.Usage{InputTokens: 75, CostUSD: .7}, "", "75 of 100 input tokens"},
		{"tokens", team.Limits{InputTokens: 100}, team.Usage{InputTokens: 100}, "100 of 100 input tokens", "100 of 100 input tokens"},
		{"cost", team.Limits{CostUSD: 1}, team.Usage{CostUSD: 1.5}, "$1.50 of $1.00", "$1.50 of $1.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newBoard(t, tc.limits)
			must(t, s.AddUsage(t.Context(), runID, "a", tc.use))
			run, err := s.LatestRun(t.Context(), "s1")
			must(t, err)
			over, near, err := s.Reached(t.Context(), run)
			must(t, err)
			for got, want := range map[string]string{"over " + over: "over " + tc.over, "near " + near: "near " + tc.near} {
				if (len(got) > 5) != (len(want) > 5) || !strings.Contains(got, want[5:]) {
					t.Errorf("%q, want %q", got, want)
				}
			}
		})
	}
}

func TestATeamStopsWritingToEachOther(t *testing.T) {
	t.Parallel()
	s, _ := newBoard(t, team.Limits{})
	run := team.Run{ID: runID, Limits: team.Limits{Messages: 2}}
	send := func(kind team.MessageKind, key string) error {
		return s.Send(t.Context(), run, team.Message{From: "a", To: "b", Kind: kind, Body: "x", Key: key})
	}
	must(t, send(team.MsgText, "1"))
	must(t, send(team.MsgIdle, "2")) // written by kode
	must(t, send(team.MsgQuestion, "3"))
	wantErr(t, send(team.MsgText, "4"), "all of its 2 messages")
	must(t, send(team.MsgIdle, "5"))
}

func TestARunIsThereForTheNextProcess(t *testing.T) {
	t.Parallel()
	s, path := newBoard(t, team.Limits{Members: 3})
	ctx := t.Context()
	wantErr(t, s.CreateRun(ctx, team.Run{ID: "run2", SessionID: "s1"}), "has a team already")
	must(t, s.SetMember(ctx, runID, "a", team.MemberWorking, "reading a.go"))
	must(t, s.SetMember(ctx, runID, "a", team.MemberWorking, "reading a.go")) // no news

	next := board(t, path)
	run, err := next.LatestRun(ctx, "s1")
	must(t, err)
	if run.ID != runID || run.State != team.RunActive || run.Limits.Members != 3 || run.Goal != "review" {
		t.Errorf("run = %+v", run)
	}
	members, err := next.Members(ctx, runID)
	must(t, err)
	if len(members) != 2 || members[0].State != team.MemberWorking || members[0].Detail != "reading a.go" || members[1].Spec.Role != "reviews b" {
		t.Errorf("members = %+v", members)
	}
	must(t, next.EndRun(ctx, runID, team.RunStopped, "the user stopped it"))
	must(t, next.EndRun(ctx, runID, team.RunOver, "too late"))
	events, err := s.Events(ctx, runID, 10)
	must(t, err)
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	if want := []string{"run_created", "member_started", "member_started", "member_working", "run_stopped"}; !slices.Equal(kinds, want) {
		t.Errorf("events = %q, want %q", kinds, want)
	}
	if _, err := s.LatestRun(ctx, "other"); !errors.Is(err, team.ErrNotFound) {
		t.Errorf("a session without a team: %v", err)
	}
	must(t, s.CreateRun(ctx, team.Run{ID: "run2", SessionID: "s1"})) // the first one is over
}

func TestWhatLooksLikeASecretDoesNotBreakTheBoard(t *testing.T) {
	t.Parallel()
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), team.Migrations())
	t.Cleanup(func() { _ = db.Close() })
	secret := regexp.MustCompile(`token = \S*`)
	s := team.NewStore(db, time.Now, func(s string) string { return secret.ReplaceAllString(s, "[redacted]") })
	must(t, s.CreateRun(t.Context(), team.Run{ID: runID, SessionID: "s1"}))
	addTask(t, s, team.NewTask{Title: "one", Accept: []string{`no token = "abc" is left`, "tests pass"}})
	must(t, s.CompleteTask(t.Context(), runID, 1, team.Lead, []string{`auth.go:12 has token = "abc"`, "go test exit 0"}, ""))
	tasks, err := s.Tasks(t.Context(), runID)
	must(t, err)
	if got := tasks[0]; !slices.Equal(got.Accept, []string{"no [redacted] is left", "tests pass"}) || !slices.Equal(got.Evidence, []string{"auth.go:12 has [redacted]", "go test exit 0"}) {
		t.Errorf("task %+v", got)
	}
}

func TestAnOwnerOnlyReportsOnWhatItMayWorkOn(t *testing.T) {
	t.Parallel()
	s, _ := newBoard(t, team.Limits{})
	ctx := t.Context()
	addTask(t, s, team.NewTask{Title: "A"})
	addTask(t, s, team.NewTask{Title: "B", Owner: "b", DependsOn: []int{1}})
	addTask(t, s, team.NewTask{Title: "C", Owner: "b"})
	begin := team.TaskChange{State: team.TaskInProgress}
	wantErr(t, s.UpdateTask(ctx, runID, 2, "b", begin), "task 2 waits for 1")
	must(t, s.UpdateTask(ctx, runID, 3, team.Lead, team.TaskChange{State: team.TaskCancelled}))
	wantErr(t, s.UpdateTask(ctx, runID, 3, "b", begin), "task 3 is cancelled")
	wantStates(t, s, "1:ready/ 2:pending/b 3:cancelled/b")
}

func TestAnEndedMemberGetsNoTasks(t *testing.T) {
	t.Parallel()
	s, _ := newBoard(t, team.Limits{})
	ctx := t.Context()
	addTask(t, s, team.NewTask{Title: "A"})
	must(t, s.SetMember(ctx, runID, "a", team.MemberStopped, ""))
	_, err := s.CreateTask(ctx, runID, team.Lead, team.NewTask{Title: "B", Owner: "a"})
	wantErr(t, err, "a has ended")
	wantErr(t, s.UpdateTask(ctx, runID, 1, team.Lead, team.TaskChange{Owner: "a"}), "a has ended")
	must(t, s.PutMember(ctx, runID, "a", team.MemberSpec{Role: "again"})) // the lead starts one with this name again
	must(t, s.UpdateTask(ctx, runID, 1, team.Lead, team.TaskChange{Owner: "a"}))
	wantStates(t, s, "1:claimed/a")
}
