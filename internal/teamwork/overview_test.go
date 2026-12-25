package teamwork

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// row is how far a milestone is, a sign for each stage.
func row(ps []Progress) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString([]string{"-", ".", "o", "v", "x"}[p.State])
	}
	return b.String()
}

func entryOf(o Overview, agent, what string) LogEntry {
	for _, l := range o.Log {
		if l.Agent == agent && l.What == what {
			return l
		}
	}
	return LogEntry{}
}

func TestAnOverviewFollowsARepair(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.tasks["M1"][0].Question = "where is the cart?"
	seen := map[string]Overview{}
	var p *process
	id := ""
	look := func(at string, do func(context.Context, Job) (Result, error)) func(context.Context, Job) (Result, error) {
		return func(ctx context.Context, job Job) (Result, error) {
			o, err := p.Overview(ctx, id)
			if err != nil {
				t.Error(err)
			}
			seen[at] = o
			return do(ctx, job)
		}
	}
	w.on["M1.T1.explorer"] = look("explores", w.usual)
	w.on["M1.critic.r0"] = look("first critic", func(context.Context, Job) (Result, error) {
		return fails(blocking("cart/add/T1.txt", "it adds wrong"), blocking("cart/add/T1.txt", "and slowly")), nil
	})
	w.on["M1.T1.r1.worker"] = look("repairs", func(ctx context.Context, job Job) (Result, error) {
		res, err := w.usual(ctx, job)
		w.put(job.Place, "cart/add/more.txt", "good") // the files change, so all is reviewed again
		return res, err
	})
	w.on["M1.critic.r1"] = look("second critic", w.usual)
	p = w.process()
	id = p.approved(testSpec)
	p.mustRun(id, RunCompleted)
	last, err := p.Overview(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	seen["the end"] = last

	for _, tc := range []struct{ at, m1, m2 string }{
		{"explores", "oo....", "-....."},
		{"first critic", "vvvo..", "-....."},
		{"repairs", "vo.x..", "-....."}, // what passed before the repair is due again
		{"second critic", "vvvo..", "-....."},
		{"the end", "vvvvvv", "-vvvvv"},
	} {
		o := seen[tc.at]
		if got := row(o.Progress["M1"]); got != tc.m1 {
			t.Errorf("%s: M1 is at %s, want %s", tc.at, got, tc.m1)
		}
		if got := row(o.Progress["M2"]); got != tc.m2 && len(o.Milestones) > 1 {
			t.Errorf("%s: M2 is at %s, want %s", tc.at, got, tc.m2)
		}
	}
	if n := seen["repairs"].Progress["M1"][3].Done; n != 2 {
		t.Errorf("the critic found %d faults, want 2", n)
	}
	if got := seen["repairs"].Workers; len(got) != 1 || got["M1.T1.r1"] != "M1.T1.r1.worker" {
		t.Errorf("at work: %v", got)
	}
	for _, want := range []string{"cart/add", "to repair, from the critic: cart/add/T1.txt:1: it adds wrong"} {
		if !strings.Contains(seen["repairs"].Notes["M1.T1.r1"], want) {
			t.Errorf("of the repair is known %q, not %q", seen["repairs"].Notes["M1.T1.r1"], want)
		}
	}

	if l := entryOf(last, "M1.critic.r0", "stopped M1"); !l.Bad || !strings.Contains(l.Text, "it adds wrong") || !strings.Contains(l.Text, "and slowly") {
		t.Errorf("the critic's faults: %+v", l)
	}
	if l := entryOf(last, "M1.T1.explorer", "found out"); l.Text != "it is in README.md" {
		t.Errorf("what was found: %+v", l)
	}
	if l := entryOf(last, "", "M1 check"); !l.Good || !strings.Contains(l.Text, "check cart · exit code 0") {
		t.Errorf("the check: %+v", l)
	}
	if l := entryOf(last, "success_auditor.r0", "passed the project"); !l.Good || !strings.Contains(l.Text, "R1 met: seen in README.md") {
		t.Errorf("the last audit: %+v", l)
	}
	inOrder(t, last.Log)
	if i := slices.IndexFunc(last.Agents, func(a AgentStatus) bool { return a.Working }); i >= 0 {
		t.Errorf("%s works on in a run that is over", last.Agents[i].Name)
	}
}

func inOrder(t *testing.T, log []LogEntry) {
	t.Helper()
	keys := map[string]bool{}
	for i, l := range log {
		if l.What == "" || l.Key == "" || keys[l.Key] || i > 0 && l.At.Before(log[i-1].At) {
			t.Errorf("entry %d is out of place: %+v", i, l)
		}
		keys[l.Key] = true
	}
}
