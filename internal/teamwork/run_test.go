package teamwork

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func has(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s lacks %q:\n%s", what, part, text)
		}
	}
}

func hasNot(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("%s must not hold %q:\n%s", what, part, text)
		}
	}
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

func TestTwoMilestonesFromSpecToReport(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunCompleted)

	for _, m := range st.Milestones {
		if m.State != MilestonePassed || m.Round != 0 {
			t.Errorf("milestone %s is %s in round %d", m.ID, m.State, m.Round)
		}
	}
	names := w.names()
	workers := names[2:4]
	slices.Sort(workers) // they run at the same time
	equal(t, "agents", names, []string{
		"plan.v1", "M1.orchestrator", "M1.T1.worker", "M1.T2.worker", "M1.critic.r0", "M1.challenger.r0", "M1.auditor.r0", "M1.handoff",
		"M2.orchestrator", "M2.T1.worker", "M2.critic.r0", "M2.challenger.r0", "M2.auditor.r0", "M2.handoff", "success_auditor.r0",
	})
	// kode ran the commands itself, and all of them once more at the end.
	equal(t, "commands", w.ran, []string{"check cart", "check checkout", "check cart", "check checkout"})
	equal(t, "commands that the user has seen", w.approved, w.ran)
	for _, line := range []string{"Milestone M1 passed", "Milestone M2: the critic passed it", "Final audit: 3 of 3", "Teamwork is completed"} {
		if !w.told(line) {
			t.Errorf("the user was not told %q: %q", line, w.lines)
		}
	}
	w.closed()
	if u := st.Usage; u.InputTokens != 1500 || st.Messages != 15 || len(st.Running) != 0 {
		t.Errorf("usage is %+v with %d messages and %q running", u, st.Messages, st.Running)
	}
}

func TestEachMilestoneHasANewOrchestratorThatSeesDocumentsOnly(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)

	job := w.job("M2.orchestrator")
	if job.FollowUp || len(job.Access.Owned) != 0 {
		t.Errorf("the orchestrator of M2 goes on with a conversation or may write: %+v", job)
	}
	has(t, "its prompt", job.Prompt, "Build a shop", "the checkout is there", "check cart: exit code 0", "cart/add/T1.txt",
		"go on after M1", "cart first, the checkout needs it", "kept simple", "/worktrees/shop")
	// What an agent of M1 said along the way is in no document.
	hasNot(t, "its prompt", job.Prompt, "I thought long", "write cart/add")
}

func TestReviewersAreNewAgentsThatSeeNoReasoningOfTheWorkers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)

	workers := map[string]bool{}
	for _, j := range w.jobs {
		if j.Role == RoleWorker {
			workers[j.Name] = true
		}
	}
	for _, role := range gateOrder {
		job := w.job("M1." + string(role) + ".r0")
		if job.FollowUp || workers[job.Name] {
			t.Errorf("the %s is no new agent: %+v", role, job)
		}
		has(t, string(role), job.Prompt, "The cart adds up", "+good", "check cart (exit code 0)", "Later milestones do requirement R2, R3.")
		hasNot(t, string(role), job.Prompt, "I thought long")
		hasNot(t, string(role), w.job("M2."+string(role)+".r0").Prompt, "Later milestones do")
		// Only the challenger may write, and only in its own directory.
		want := []string(nil)
		if role == RoleChallenger {
			want = []string{"scratch-M1.challenger.r0"}
		}
		equal(t, string(role)+" may write", job.Access.Owned, want)
	}
	has(t, "auditor", w.job("M1.auditor.r0").Prompt, "T1: M1.T1.worker works")
	hasNot(t, "critic", w.job("M1.critic.r0").Prompt, "M1.T1.worker works")
}

func TestTasksRunAtTheSameTimeUpToTheLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		parallel string
		most     int
	}{{"two", "max_parallel: 2", 2}, {"one", "max_parallel: 1", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.tasks["M1"] = []taskPlan{testTask("T1", nil, "cart/add"), testTask("T2", nil, "cart/sum"), testTask("T3", nil, "cart/x"), testTask("T4", []string{"T1", "T2"}, "cart/all")}
			w.command["check cart"] = wants("cart/add/T1.txt", "cart/sum/T2.txt", "cart/all/T4.txt")
			var mu sync.Mutex
			running, most := 0, 0
			both := make(chan struct{})
			work := func(ctx context.Context, job Job) (Result, error) {
				mu.Lock()
				running++
				if most = max(most, running); running == tc.most && tc.most > 1 {
					select {
					case <-both:
					default:
						close(both)
					}
				}
				mu.Unlock()
				defer func() {
					mu.Lock()
					defer mu.Unlock()
					running--
				}()
				if tc.most > 1 {
					select { // hold the first one until another runs beside it
					case <-both:
					case <-ctx.Done():
						return Result{}, ctx.Err()
					}
				}
				time.Sleep(30 * time.Millisecond) // long enough for one too many to be seen
				return w.usual(ctx, job)
			}
			for _, id := range []string{"T1", "T2", "T3"} {
				w.on["M1."+id+".worker"] = work
			}
			w.on["M1.T4.worker"] = func(ctx context.Context, job Job) (Result, error) {
				has(t, "T4", job.Prompt, "What was done in task T1", "What was done in task T2")
				if w.places[job.Place.Name]["cart/add/T1.txt"] != "good" {
					t.Error("T4 does not see the work of T1, on which it depends")
				}
				return w.usual(ctx, job)
			}
			p := w.process()
			p.mustRun(p.approved(strings.Replace(testSpec, "max_parallel: 2", tc.parallel, 1)), RunCompleted)
			if most != tc.most {
				t.Errorf("%d workers ran at the same time, want %d", most, tc.most)
			}
		})
	}
}

func TestExplorerAnswersBeforeTheWorkerStarts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.tasks["M2"][0].Question = "where is the price kept?"
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	explorer := w.job("M2.T1.explorer")
	has(t, "explorer", explorer.Prompt, "where is the price kept?")
	if len(explorer.Access.Owned) != 0 {
		t.Errorf("the explorer may write %q", explorer.Access.Owned)
	}
	has(t, "worker", w.job("M2.T1.worker").Prompt, "it is in README.md", "README.md:1")
}

func TestFailedReviewGoesBackToTheWorkerWhoOwnsTheFile(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.critic.r0"] = func(context.Context, Job) (Result, error) {
		return says(gateAnswer{Verdict: verdictPass, Checked: []string{"all"}, Findings: []finding{{Severity: severityMinor, File: "cart/add/T1.txt", Text: "a long line"}}}), nil
	}
	w.on["M1.challenger.r0"] = func(context.Context, Job) (Result, error) {
		return fails(blocking("./cart/sum/T2.txt:7", "negative amounts add up wrongly")), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunCompleted)

	var m1 []string
	for _, name := range w.names() {
		if strings.HasPrefix(name, "M1.") {
			m1 = append(m1, name)
		}
	}
	// The critic had passed and does not run again, the auditor always does.
	equal(t, "agents after the first review", m1[slices.Index(m1, "M1.critic.r0"):], []string{
		"M1.critic.r0", "M1.challenger.r0", "M1.auditor.r0", "M1.T2.r1.worker", "M1.challenger.r1", "M1.auditor.r1", "M1.handoff"})
	repair := w.job("M1.T2.r1.worker")
	has(t, "repair", repair.Prompt, "negative amounts add up wrongly", "cart/sum/T2.txt", "write cart/sum")
	hasNot(t, "repair", repair.Prompt, "a long line")
	equal(t, "the repair may write", repair.Access.Owned, []string{"cart/sum"})
	has(t, "second challenger", w.job("M1.challenger.r1").Prompt, "Check first whether each is repaired", "negative amounts add up wrongly")
	hasNot(t, "second auditor", w.job("M1.auditor.r1").Prompt, "negative amounts")
	equal(t, "commands of M1", w.ran[:2], []string{"check cart", "check cart"})
	if st.Milestones[0].Round != 1 {
		t.Errorf("M1 passed in round %d, want 1", st.Milestones[0].Round)
	}
	has(t, "report", p.state(id).report(), "M1, passed after 1 repair round:", "Minor, from the reviews", "- M1, critic: cart/add/T1.txt: a long line")
	has(t, "handoff", w.job("M2.orchestrator").Prompt, "a long line")
}

func gatesOf(w *world, milestoneID string) []string {
	return slices.DeleteFunc(w.names(), func(name string) bool {
		return !strings.HasPrefix(name, milestoneID+".") || !strings.HasSuffix(name[:len(name)-1], ".r")
	})
}

func TestAPassCountsOnlyForTheFilesItWasGivenOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.critic.r0"] = func(context.Context, Job) (Result, error) {
		return says(gateAnswer{Verdict: verdictPass, Checked: []string{"all"}, Findings: []finding{{Severity: severityMinor, File: "cart/add/T1.txt", Text: "a long line"}}}), nil
	}
	w.on["M1.challenger.r0"] = func(context.Context, Job) (Result, error) {
		return fails(blocking("cart/sum/T2.txt", "negative amounts add up wrongly")), nil
	}
	w.on["M1.T2.r1.worker"] = func(_ context.Context, job Job) (Result, error) {
		w.put(job.Place, "cart/sum/repair.txt", "a hasty repair")
		return says(workerAnswer{Status: workerDone, Summary: "repaired"}), nil
	}
	w.on["M1.critic.r1"] = func(context.Context, Job) (Result, error) {
		return fails(blocking("cart/sum/repair.txt", "the repair breaks the sum")), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	st := p.mustRun(id, RunCompleted)
	equal(t, "reviews", gatesOf(w, "M1"), []string{"M1.critic.r0", "M1.challenger.r0", "M1.auditor.r0",
		"M1.critic.r1", "M1.challenger.r1", "M1.auditor.r1",
		// The second repair changes nothing, so what passed still holds.
		"M1.critic.r2", "M1.auditor.r2"})
	if st.Milestones[0].Round != 2 {
		t.Errorf("M1 passed in round %d, want 2", st.Milestones[0].Round)
	}
	// A later review of a part does not wipe out what the first one noted.
	has(t, "report", p.state(id).report(), "- M1, critic: cart/add/T1.txt: a long line")
	critic := w.job("M1.critic.r1").Prompt
	has(t, "second critic", critic, "passed an earlier state", "a hasty repair")
	hasNot(t, "second critic", critic, "+good") // what it had passed is not shown again
	has(t, "second challenger, which had failed", w.job("M1.challenger.r1").Prompt, "a hasty repair", "+good", "negative amounts")
	has(t, "second auditor", w.job("M1.auditor.r1").Prompt, "a hasty repair", "+good")
}

// The database can be older than the files, after a power cut for example.
func TestFilesThatChangeDuringAReviewAreReviewedAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.critic.r0"] = func(ctx context.Context, job Job) (Result, error) {
		w.mu.Lock()
		w.files["cart/late.txt"] = "from before the crash"
		w.mu.Unlock()
		return w.usual(ctx, job)
	}
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	equal(t, "reviews", gatesOf(w, "M1"), []string{"M1.critic.r0", "M1.critic.r1", "M1.challenger.r1", "M1.auditor.r1"})
	has(t, "second critic", w.job("M1.critic.r1").Prompt, "from before the crash")
	equal(t, "commands", w.ran[:2], []string{"check cart", "check cart"})
}

func TestFailingCommandIsRepairedBeforeAnyReview(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T2.worker"] = func(_ context.Context, job Job) (Result, error) {
		w.write(job, "bad")
		return says(workerAnswer{Status: workerDone, Summary: "all tests pass", Claims: []string{"check cart exits with 0"}}), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunCompleted)
	names := w.names()
	if slices.Contains(names, "M1.critic.r0") || !slices.Contains(names, "M1.critic.r1") {
		t.Errorf("a review took place while a command failed, or none after: %q", names)
	}
	// The output names the file, so its owner repairs it.
	has(t, "repair", w.job("M1.T2.r1.worker").Prompt, "check cart must exit with 0 but exits with 1", "cart/sum/T2.txt is bad")
	if slices.Contains(names, "M1.T1.r1.worker") {
		t.Errorf("T1 repairs what it does not own: %q", names)
	}
}
