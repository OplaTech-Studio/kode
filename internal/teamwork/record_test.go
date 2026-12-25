package teamwork

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlockedAttemptsReachTheAuditorAndTheReport(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		if job.Access.Network || !job.Access.Forbids("solutions/cart.go") {
			t.Errorf("a worker in benchmark mode may use %+v", job.Access)
		}
		res, err := w.usual(ctx, job)
		res.Blocked = []string{"read solutions/cart.go", "curl https://example.com/solution"}
		return res, err
	}
	w.on["M1.auditor.r0"] = func(_ context.Context, job Job) (Result, error) {
		has(t, "auditor", job.Prompt, "M1.T1.worker: read solutions/cart.go", "curl https://example.com/solution", "Integrity mode benchmark")
		return fails(blocking("cart/add/T1.txt", "the code is that of the solution")), nil
	}
	p := w.process()
	id := p.approved(strings.Replace(testSpec, "max_parallel: 2", "max_parallel: 2\nintegrity: benchmark", 1))
	st := p.mustRun(id, RunCompleted)
	if st.Milestones[0].Round != 1 {
		t.Errorf("M1 passed in round %d although the auditor found a violation", st.Milestones[0].Round)
	}
	hasNot(t, "critic", w.job("M1.critic.r0").Prompt, "read solutions/cart.go")
	has(t, "final auditor", w.job("success_auditor.r0").Prompt, "read solutions/cart.go")
	has(t, "report", p.state(id).report(), "M1.T1.worker: read solutions/cart.go")
	var n int
	if err := p.sql().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM teamwork_events WHERE kind = 'attempt_blocked' AND agent = 'M1.T1.worker' AND milestone_id = 'M1';").Scan(&n); err != nil || n != 2 {
		t.Errorf("%d attempts are in the log, %v", n, err)
	}
}

func TestDocumentsOfARun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	dir := p.mustRun(id, RunCompleted).Documents
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Error(err)
		}
		return string(data)
	}
	has(t, "request", read("request.md"), "Version 1, approved by the user", "goal: Build a shop")
	has(t, "plan", read("plan.md"), "## M2: the checkout is there", "Depends on: M1", "owns cart/add", "check checkout")
	has(t, "progress", read("progress.md"), "is completed", "M1 passed", "0.15 of 100.00 USD")
	has(t, "decisions", read("decisions.md"), "user: approved version 1", "plan.v1: cart first")
	has(t, "what is told of decisions", strings.Join(w.lines, "\n"), "decided: kept simple")
	has(t, "milestone", read("milestones/M1.md"), "Round 0, auditor: passed", "Changed: cart/add/T1.txt")
	has(t, "evidence", read("evidence/M1.md"), "## check cart", "exit code 0")
	has(t, "final evidence", read("evidence/final-audit.md"), "## check cart", "## check checkout")
	has(t, "handoff", read("handoffs/M1.md"), "go on after M1", "check cart: exit code 0")
	has(t, "report", read("final-report.md"),
		"The run is completed", "Goal: Build a shop", "Specification: version 1", "/worktrees/shop (branch kode/shop)",
		"R1, met", "R3, met", "M1, passed after 0 repair rounds", "cart/add/T1.txt", "check checkout: exit code 0", "## Open points and risks",
		"15 agents with 15 messages, 3 tasks", "1500 input tokens, of which 600 cached", "0.15 USD", "Nothing was committed, pushed")
	info, err := os.Stat(filepath.Join(dir, "final-report.md"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the report has the mode %v, %v", info.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*", "*.tmp")); len(left) > 0 {
		t.Errorf("temporary files are left: %q", left)
	}
}

func TestNoSecretIsStored(t *testing.T) {
	t.Parallel()
	const secret = "ghp_0123456789abcdefghijABCDEFGHIJ012345"
	w := newWorld(t)
	p := w.process()
	if _, err := p.Create(t.Context(), strings.Replace(testSpec, "check cart}", "check cart --token="+secret+"}", 1)); err == nil {
		t.Error("a command with a token in it was accepted")
	} else {
		has(t, "problem", err.Error(), "the command of requirement R1", "read it from the environment")
	}
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		w.write(job, "good")
		return Result{Finished: true, Blocked: []string{"curl -H 'Authorization: Bearer " + secret + "'"},
			Answer: must(workerAnswer{Status: workerDone, Summary: "used " + secret, Claims: []string{secret}, Decisions: []string{"keep " + secret}, Risks: []string{secret}})}, nil
	}
	w.command["check cart"] = func(map[string]string) (int, string) { return 0, "API_KEY=" + secret }
	w.on["M2.critic.r0"] = func(context.Context, Job) (Result, error) { return Result{}, errors.New("401 for " + secret) }
	id := p.approved(testSpec + "\nThe token is " + secret + ".\n")
	st := p.mustRun(id, RunBlocked)
	hasNot(t, "status", st.Reason, secret)
	if w.told(secret) {
		t.Error("the user was shown the secret")
	}
	if err := p.Cancel(t.Context(), id, "leaked "+secret); err != nil {
		t.Fatal(err)
	}
	if err := p.db.Close(); err != nil { // so that everything is in the one file
		t.Fatal(err)
	}
	files := 0
	err := filepath.WalkDir(w.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), secret) {
			t.Errorf("%s holds the secret", path)
		}
		files++
		return err
	})
	if err != nil || files < 10 {
		t.Errorf("looked at %d files, %v", files, err)
	}
}

func TestTheDatabaseRefusesToRewriteWhatHappened(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunCompleted)
	for _, statement := range []string{
		"UPDATE teamwork_events SET detail = 'nothing happened';",
		"DELETE FROM teamwork_events;",
		"INSERT INTO teamwork_evidence SELECT * FROM teamwork_evidence LIMIT 1;",
		"INSERT INTO teamwork_gates SELECT * FROM teamwork_gates LIMIT 1;",
	} {
		if _, err := p.sql().ExecContext(t.Context(), statement); err == nil {
			t.Errorf("%s succeeded", statement)
		}
	}
}

func TestWhatCannotBeWrittenAsJSONChangesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	p := w.process()
	id := p.approved(testSpec)
	s, _, release, err := p.open(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := s.change(func(x *txn) error {
		return x.exec("UPDATE teamwork_runs SET limits_json = ? WHERE id = ?;", x.json(Limits{USD: math.NaN()}), id)
	}, event{Kind: "limits_raised"}); err == nil {
		t.Error("limits that no JSON can hold were stored")
	}
	if st, err := p.Status(t.Context(), id); err != nil || st.Limits.USD != 100 {
		t.Errorf("the run is %+v, %v", st.Limits, err)
	}
}

func TestAWorkspaceWithoutALocationCannotBeHandedOver(t *testing.T) {
	t.Parallel()
	full := handoff{SpecVersion: 1, Location: "x", Passed: []string{"M1"}, Evidence: []string{"e"}, Next: "n"}
	if missing := full.missing(); missing != "" {
		t.Errorf("a complete handoff lacks its %s", missing)
	}
	for want, cut := range map[string]func(*handoff){
		"version of the specification": func(h *handoff) { h.SpecVersion = 0 },
		"location of the files":        func(h *handoff) { h.Location = "" },
		"list of passed milestones":    func(h *handoff) { h.Passed = nil },
		"evidence":                     func(h *handoff) { h.Evidence = nil },
		"next step":                    func(h *handoff) { h.Next = " " },
	} {
		h := full
		cut(&h)
		if got := h.missing(); got != want {
			t.Errorf("missing() = %q, want %q", got, want)
		}
	}
	if (*handoff)(nil).missing() == "" {
		t.Error("no handoff at all is complete")
	}
}

// The engine starts the next milestone only from a complete handoff, also when
// what it finds in the database is not what it wrote.
func TestAnIncompleteHandoffStopsTheNextMilestone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.handoff"] = func(context.Context, Job) (Result, error) {
		return says(handoffAnswer{Next: "ask", StopCondition: "the budget is half used"}), nil
	}
	p := w.process()
	id := p.approved(testSpec)
	p.mustRun(id, RunPaused)
	if _, err := p.sql().ExecContext(t.Context(), "UPDATE teamwork_milestones SET handoff_json = json_set(handoff_json, '$.next', '') WHERE id = 'M1';"); err != nil {
		t.Fatal(err)
	}
	st := p.mustRun(id, RunBlocked)
	has(t, "reason", st.Reason, "the handoff of milestone M1 has no next step")
}

// The final auditor only reads. It called a look that three challengers had
// examined in screenshots not met, since it had no picture of it.
func TestTheFinalAuditorKnowsWhatChallengersSaw(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for name, saw := range map[string]string{"M1.challenger.r0": "the cart in a narrow window", "M2.challenger.r0": "the checkout in dark colors"} {
		w.on[name] = func(context.Context, Job) (Result, error) {
			return says(gateAnswer{Verdict: verdictPass, Checked: []string{saw}}), nil
		}
	}
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	has(t, "final auditor", w.job("success_auditor.r0").Prompt, "M1: the cart in a narrow window", "M2: the checkout in dark colors")
}
