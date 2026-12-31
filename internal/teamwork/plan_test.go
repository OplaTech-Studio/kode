package teamwork

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func mustSpec(t *testing.T, text string) *Spec {
	t.Helper()
	spec, err := ParseSpec(text)
	if err != nil {
		t.Fatal(err)
	}
	return &spec
}

func TestPlanProblems(t *testing.T) {
	t.Parallel()
	spec := mustSpec(t, testSpec)
	for _, tc := range []struct {
		name string
		edit func(p *planAnswer)
		want []string
	}{
		{"good", func(*planAnswer) {}, nil},
		{"no milestones", func(p *planAnswer) { p.Milestones = nil }, []string{"1 to 20 entries, not 0"}},
		{"uncovered requirement", func(p *planAnswer) { p.Milestones[1].Requirements = []string{"R2"} }, []string{"requirement R3 is in no milestone"}},
		{"unknown requirement", func(p *planAnswer) { p.Milestones[0].Requirements = []string{"R1", "R9"} }, []string{`"R9", which is not in the specification`}},
		{"cycle", func(p *planAnswer) { p.Milestones[0].DependsOn = []string{"M2"} }, []string{"these milestones wait for each other and could never start: M1, M2"}},
		{"unknown dependency", func(p *planAnswer) { p.Milestones[0].DependsOn = []string{"M7"} }, []string{`M1 depends on "M7", which does not exist`}},
		{"the same id in other letters", func(p *planAnswer) { p.Milestones[1].ID = "m1" }, []string{"the milestone id m1 is used twice"}},
		{"an id that is a path", func(p *planAnswer) { p.Milestones[0].ID = "../x" }, []string{`has the id "../x"`}},
		{"an id that differs only in a sign", func(p *planAnswer) { p.Milestones[0].ID = "M1-" }, []string{`has the id "M1-": use 1 to 32 letters and digits`}},
		{"a hidden character in a command", func(p *planAnswer) { p.Milestones[0].Commands = []string{"true\x1b[8m; rm -r x"} }, []string{"a command of milestone M1 holds the character U+001B"}},
		{"an id of an earlier plan", func(p *planAnswer) { p.Milestones[0].ID, p.Milestones[1].DependsOn = "old", []string{"old"} }, nil},
		{"no commands", func(p *planAnswer) { p.Milestones[0].Commands = nil }, []string{"M1 has no commands"}},
		{"an empty command", func(p *planAnswer) { p.Milestones[0].Commands = []string{" "} }, []string{"a command of milestone M1 is empty"}},
		{"everything at once", func(p *planAnswer) { p.Milestones = []milestonePlan{{ID: "M1"}, {ID: "M1"}} },
			[]string{"used twice", "M1 has no goal", "M1 names no requirement", "R1 is in no milestone", "R2 is in no milestone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan := testPlan()
			tc.edit(&plan)
			got := plan.check(spec, nil, []string{"old"}, []string{"R1", "R2", "R3"})
			if len(tc.want) == 0 && len(got) > 0 {
				t.Errorf("problems of a good plan: %q", got)
			}
			has(t, "problems", got.Error(), tc.want...)
		})
	}
}

// A planner that plans again numbers from M1 again. That is no reason to refuse
// its plan three times and to stop the run.
func TestMilestonesOfASecondPlanGetNewNumbers(t *testing.T) {
	t.Parallel()
	plan := planAnswer{Milestones: []milestonePlan{{ID: "M1"}, {ID: "M2", DependsOn: []string{"M1", "M4"}}, {ID: "M6", DependsOn: []string{"m2", "M2"}}}}
	plan.renumber([]string{"M1", "m2", "M3", "M4", "M5"})
	var got []string
	for _, m := range plan.Milestones {
		got = append(got, m.ID+"<"+strings.Join(m.DependsOn, ","))
	}
	if want := []string{"M7<", "M8<M7,M4", "M6<m2,M8"}; !slices.Equal(got, want) {
		t.Errorf("the milestones are %q, want %q", got, want)
	}
	twice := planAnswer{Milestones: []milestonePlan{{ID: "M1"}, {ID: "M1"}}}
	if problems := twice.check(&Spec{}, nil, nil, nil); !strings.Contains(problems.Error(), "used twice") {
		t.Errorf("two milestones with one id: %v", problems)
	}
}

func TestMilestonesAreDoneInTheOrderOfTheirDependencies(t *testing.T) {
	t.Parallel()
	plan := planAnswer{Milestones: []milestonePlan{{ID: "C", DependsOn: []string{"B", "done"}}, {ID: "A"}, {ID: "B", DependsOn: []string{"A"}}, {ID: "D"}}}
	var got []string
	for _, m := range plan.sorted([]string{"done"}) {
		got = append(got, m.ID)
	}
	equal(t, "order", got, []string{"A", "B", "C", "D"})
}

func TestTaskProblems(t *testing.T) {
	t.Parallel()
	access := Access{Forbidden: []string{"solutions", "**/secret*"}, Frozen: dependencyFiles}
	for _, tc := range []struct {
		name  string
		tasks []taskPlan
		want  []string
	}{
		{"separate paths", []taskPlan{testTask("T1", nil, "a/b", "c.go"), testTask("T2", nil, "a/c", "*.md")}, nil},
		{"the same path one after the other", []taskPlan{testTask("T1", nil, "a"), testTask("T2", []string{"T1"}, "a"), testTask("T3", []string{"T2"}, "a/x")}, nil},
		{"overlap", []taskPlan{testTask("T1", nil, "a"), testTask("T2", nil, "b", "A/x.go")}, []string{`T1 and T2 can run at the same time and both own files of "a" and "A/x.go"`}},
		{"overlap of globs", []taskPlan{testTask("T1", nil, "a/*_test.go"), testTask("T2", nil, "a/b*")}, []string{"T1 and T2 can run at the same time"}},
		{"overlap of siblings behind one task", []taskPlan{testTask("T1", nil, "x"), testTask("T2", []string{"T1"}, "a"), testTask("T3", []string{"T1"}, "a")}, []string{"T2 and T3"}},
		{"forbidden", []taskPlan{testTask("T1", nil, "Solutions/a.go")}, []string{"forbidden path"}},
		{"outside", []taskPlan{testTask("T1", nil, "../other"), testTask("T2", nil, "/etc")}, []string{"../other must be a plain path", "/etc must be a plain path"}},
		{"git's data", []taskPlan{testTask("T1", nil, "a/.GIT/hooks")}, []string{"is git's own data"}},
		{"dependencies", []taskPlan{testTask("T1", nil, "tools/go.mod")}, []string{"declares dependencies"}},
		{"ids that become one name", []taskPlan{testTask("T1", nil, "a"), testTask("T1-", nil, "b"), testTask("t1", nil, "c")}, []string{`the id "T1-"`, "the task id t1 is used twice"}},
		{"nothing owned", []taskPlan{testTask("T1", nil)}, []string{"T1 has no owned_paths"}},
		{"cycle", []taskPlan{testTask("T1", []string{"T2"}, "a"), testTask("T2", []string{"T1"}, "b")}, []string{"these tasks wait for each other"}},
		{"itself", []taskPlan{testTask("T1", []string{"T1"}, "a")}, []string{"these tasks wait for each other"}},
		{"empty", []taskPlan{{ID: "T1", Owned: []string{"a"}}}, []string{"needs a title and instructions"}},
		{"none", nil, []string{"1 to 12 entries, not 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			answer := tasksAnswer{Tasks: tc.tasks}
			got := answer.check(access)
			if len(tc.want) == 0 && len(got) > 0 {
				t.Errorf("problems of good tasks: %q", got)
			}
			has(t, "problems", got.Error(), tc.want...)
		})
	}
}

func TestInvalidAnswersGoBackToTheSameAgentTwice(t *testing.T) {
	t.Parallel()
	bad := planAnswer{Milestones: testPlan().Milestones[:1]}
	cyclic := testPlan()
	cyclic.Milestones[0].DependsOn = []string{"M2"}
	answers := []Result{
		{Answer: "I would start with the cart.", Finished: true},
		says(bad),
		{Answer: "```json\n" + must(testPlan()) + "\n```\nGood luck!", Finished: true},
	}
	w := newWorld(t)
	turn := 0
	w.on["plan.v1"] = func(context.Context, Job) (Result, error) {
		turn++
		return answers[turn-1], nil
	}
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	equal(t, "the first agents", w.names()[:4], []string{"plan.v1", "plan.v1+", "plan.v1+", "M1.orchestrator"})
	has(t, "first correction", w.jobs[1].Prompt, "holds no JSON object")
	has(t, "second correction", w.jobs[2].Prompt, "requirement R2 is in no milestone", "requirement R3 is in no milestone")

	for _, tc := range []struct {
		name   string
		answer Result
		reason string
	}{
		{"no JSON", Result{Answer: "Done!", Finished: true}, "holds no JSON object"},
		{"broken JSON", Result{Answer: `{"milestones": [`, Finished: true}, "not valid JSON"},
		{"wrong type", Result{Answer: `{"milestones": "M1"}`, Finished: true}, "milestones holds a JSON string, which is the wrong type"},
		{"cycle", says(cyclic), "wait for each other"},
		{"not finished", Result{Answer: must(testPlan())}, "stopped before you had finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.on["plan.v1"] = func(context.Context, Job) (Result, error) { return tc.answer, nil }
			p := w.process()
			st := p.mustRun(p.approved(testSpec), RunBlocked)
			has(t, "reason", st.Reason, "plan.v1 gave no usable answer in 3 attempts", tc.reason)
			equal(t, "agents", w.names(), []string{"plan.v1", "plan.v1+", "plan.v1+"})
		})
	}
}

func TestWorkOutsideOfTheOwnedPathsIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.on["M1.T1.worker"] = func(ctx context.Context, job Job) (Result, error) {
		if !job.FollowUp {
			w.put(job.Place, "cart/sum/T2.txt", "mine now")
			return w.usual(ctx, job)
		}
		has(t, "refusal", job.Prompt, "cart/sum/T2.txt is outside of the owned paths (cart/add)")
		if w.files["cart/add/T1.txt"] != "" {
			t.Error("a part of the refused work was taken over")
		}
		w.put(job.Place, "cart/sum/T2.txt", w.files["cart/sum/T2.txt"])
		w.mu.Lock()
		w.places[job.Place.Name+" before"]["cart/sum/T2.txt"] = w.files["cart/sum/T2.txt"]
		w.mu.Unlock()
		return w.usual(ctx, job)
	}
	p := w.process()
	p.mustRun(p.approved(testSpec), RunCompleted)
	if got := w.files["cart/sum/T2.txt"]; got != "good" {
		t.Errorf("the file of T2 is %q", got)
	}
}

func TestGateAnswerProblems(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer gateAnswer
		want   []string
	}{
		{"pass", gateAnswer{Verdict: "pass", Checked: []string{"x"}, Findings: []finding{{Severity: "minor", File: "./a/b.go:3:7", Text: "x"}}}, nil},
		{"verdict without a reason", gateAnswer{Verdict: "fail", Checked: []string{"x"}, Findings: []finding{{Severity: "minor", Text: "x"}}}, []string{"no finding is blocking"}},
		{"blanks filled in", gateAnswer{Verdict: verdictPass, Checked: []string{"", " "}}, []string{"checked is empty"}},
		{"nothing filled in", gateAnswer{Findings: []finding{{}}}, []string{`verdict is ""`, "checked is empty", `the severity ""`, "finding 1 has no text"}},
		{"a file elsewhere", gateAnswer{Verdict: "fail", Checked: []string{"x"}, Findings: []finding{blocking("/tmp/x.go", "x")}}, []string{`"/tmp/x.go", must be a plain path`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.answer.check()
			if len(tc.want) == 0 && len(got) > 0 {
				t.Errorf("problems of a good answer: %q", got)
			}
			has(t, "problems", got.Error(), tc.want...)
		})
	}
	a := gateAnswer{Findings: []finding{{File: "./a/b.go:3:7"}}}
	if problems := a.check(); len(problems) == 0 || a.Findings[0].File != "a/b.go" {
		t.Errorf("the file is %q, want a/b.go", a.Findings[0].File)
	}
}

func TestFaultsGoToTheRightWorkers(t *testing.T) {
	t.Parallel()
	st := &state{SpecVersion: 1, specs: map[int]Spec{1: *mustSpec(t, testSpec)}}
	m := milestone{milestonePlan: milestonePlan{ID: "M1"}, Round: 1}
	add := func(id string, body taskBody, round int) {
		body.Plan.Instructions = "instructions of " + id
		st.tasks = append(st.tasks, task{Milestone: "M1", ID: id, Position: len(st.tasks), Round: round, State: TaskDone, taskBody: body})
	}
	add("T0", taskBody{Plan: testTask("T0", nil, "a"), ReplacedBy: []string{"T1"}}, 0)
	st.tasks[0].State = TaskCancelled // nothing is given to a task that was replaced
	add("T1", taskBody{Plan: testTask("T1", nil, "a")}, 0)
	add("T2", taskBody{Plan: testTask("T2", nil, "b")}, 0)
	add("T3", taskBody{Plan: testTask("T3", []string{"T1"}, "a/deep")}, 0)
	add("T2.r1", taskBody{Plan: testTask("T2.r1", nil, "b"), Repairs: "T2", Granted: []string{"extra.go"}}, 1)

	fault1 := func(file, text string) fault { return fault{blocking(file, text), "critic"} }
	for _, tc := range []struct {
		name   string
		faults []fault
		want   []string // repair, what it may write, what it waits for
		why    string
	}{
		{"by its file", []fault{fault1("b/x.go", "x"), fault1("b/y.go", "y")}, []string{"T2.r2 b,extra.go "}, ""},
		{"the last of two owners", []fault{fault1("a/deep/x.go", "x")}, []string{"T3.r2 a/deep "}, ""},
		{"granted in an earlier round", []fault{fault1("extra.go", "x")}, []string{"T2.r2 b,extra.go "}, ""},
		{"a free file goes to the first", []fault{fault1("new/x.go", "x")}, []string{"T1.r2 a,new/x.go "}, ""},
		{"a forbidden file goes to nobody", []fault{fault1("solutions/x.go", "x")}, nil, "no worker may repair: solutions/x.go is a forbidden path"},
		{"files named in the text", []fault{fault1("", "FAIL a/x.go:3 and b/y.go:4")}, []string{"T1.r2 a ", "T2.r2 b,extra.go "}, ""},
		{"no file at all", []fault{fault1("", "it hangs"), fault1("b/x.go", "x")}, []string{"T1.r2 a,b,extra.go,a/deep ", "T2.r2 b,extra.go T1.r2"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repairs, why := st.assign(m, tc.faults)
			var got []string
			for _, r := range repairs {
				got = append(got, r.ID+" "+strings.Join(append(r.Plan.Owned, r.Granted...), ",")+" "+strings.Join(r.Plan.DependsOn, ","))
				if r.Round != 2 || r.State != TaskPending || !strings.Contains(r.Plan.Instructions, r.Repairs) {
					t.Errorf("repair %+v", r)
				}
			}
			equal(t, "repairs", got, tc.want)
			if !strings.Contains(why, tc.why) || (why == "") != (tc.why == "") {
				t.Errorf("why = %q, want %q", why, tc.why)
			}
		})
	}
}
