package teamwork

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// handoff is all the orchestrator of a later milestone learns about this one.
// Code fills in the facts; the orchestrator adds what only it can say.
type handoff struct {
	SpecVersion int      `json:"spec_version"`
	Location    string   `json:"location"`
	Passed      []string `json:"passed"` // every milestone so far, this one last
	Files       []string `json:"files"`
	Evidence    []string `json:"evidence"`
	Decisions   []string `json:"decisions"`
	Risks       []string `json:"risks"`
	Next        string   `json:"next"`
}

// missing names the first part a complete handoff has and this one lacks.
// Files, decisions and risks can rightly be empty.
func (h *handoff) missing() string {
	switch {
	case h == nil:
		return "document"
	case h.SpecVersion == 0:
		return "version of the specification"
	case h.Location == "":
		return "location of the files"
	case len(h.Passed) == 0:
		return "list of passed milestones"
	case len(h.Evidence) == 0:
		return "evidence"
	case strings.TrimSpace(h.Next) == "":
		return "next step"
	}
	return ""
}

// handoffFacts is the part of a handoff that follows from the state.
func (st *state) handoffFacts(m milestone) handoff {
	h := handoff{SpecVersion: m.SpecVersion, Location: st.Location, Files: limited(st.files(m.ID, m.Round), maxShownItems)}
	for _, p := range st.passed() {
		if p.Position <= m.Position {
			h.Passed = append(h.Passed, p.ID+": "+p.Goal)
		}
	}
	h.Evidence = append(h.Evidence, count(len(st.files(m.ID, m.Round)), "changed file"))
	for _, e := range st.evidenceOf(m.ID, m.Round) {
		if e.Command != "" {
			h.Evidence = append(h.Evidence, e.Command+": "+e.outcome())
		}
	}
	h.Decisions = slices.Concat(st.notesOf(eventDecision, ""), st.notesOf(eventDecision, m.ID))
	h.Risks = st.risks(m)
	return h
}

// minorRisk begins a risk that no review took for a reason to repair.
const minorRisk = "minor, "

// risks lists what is known to be open about a passed milestone.
func (st *state) risks(m milestone) []string {
	var out []string
	for _, e := range st.evidence {
		// A command that failed ran again in each later round. One that could not
		// run did not.
		if e.Milestone == m.ID && e.Accepted != "" && (e.Round == m.Round || e.ExitCode == notRun) {
			out = append(out, fmt.Sprintf("accepted by the user (%s): %s", e.Accepted, shorten(e.failure(), 300)))
		}
	}
	for _, g := range st.gates {
		if g.Milestone != m.ID {
			continue
		}
		for _, f := range g.Answer.Findings {
			switch {
			case f.Severity == severityMinor:
				out = appendNew(out, fmt.Sprintf("%s%s: %s", minorRisk, g.Name, f))
			case g.Accepted != "":
				out = appendNew(out, fmt.Sprintf("%s, %s: %s", acceptance(g.Accepted), g.Name, f))
			}
		}
	}
	for _, t := range st.tasksOf(m, -1) {
		if t.Result != nil {
			for _, r := range t.Result.Risks {
				out = append(out, fmt.Sprintf("worker of %s: %s", t.ID, r))
			}
		}
	}
	return out
}

// handOver writes the handoff of a milestone that has passed, and pauses the
// run when a stop condition of the specification holds.
func (s *session) handOver(ctx context.Context, st *state, m milestone) error {
	doc := st.handoffFacts(m)
	job := Job{Name: m.ID + ".handoff", Role: RoleOrchestrator, Prompt: handoffPrompt(st, m, doc), Access: st.access()}
	answer, agent, err := ask(ctx, s, m.ID, job, func(a *handoffAnswer) (Problems, error) { return a.check(), nil })
	if err != nil {
		return err
	}
	doc.Decisions = append(doc.Decisions, answer.Decisions...)
	doc.Risks = append(doc.Risks, answer.Risks...)
	doc.Next = answer.Next
	if missing := doc.missing(); missing != "" {
		return errors.Join(&stopError{state: RunBlocked, reason: fmt.Sprintf("the handoff of milestone %s has no %s", m.ID, missing)}, s.dismiss(agent, "failed"))
	}
	m.Handoff = &doc
	if err := s.change(func(t *txn) error { return errors.Join(t.saveMilestone(m), t.endAgent(agent, "done")) },
		append([]event{{Kind: "handoff_completed", Milestone: m.ID, Agent: job.Name}}, decisions(m.ID, job.Name, answer.Decisions)...)...); err != nil {
		return err
	}
	if s.opts.Decided != nil && len(answer.Decisions) > 0 {
		s.opts.Decided(ctx, answer.Decisions)
	}
	if holds := strings.TrimSpace(answer.StopCondition); holds != "" && len(st.spec().StopConditions) > 0 {
		return &stopError{state: RunPaused, reason: "a stop condition of the specification holds: " + holds}
	}
	return nil
}

// auditCommands verify the whole result: every command of the specification,
// and those of the milestones, which show what a later one broke.
func (st *state) auditCommands() []string {
	var all []string
	for _, r := range st.spec().Requirements {
		all = append(all, r.ID)
	}
	out := st.spec().commands(all)
	for _, m := range st.passed() {
		out = appendNew(out, m.Commands...)
	}
	return slices.DeleteFunc(out, st.waived)
}

// finalAudit gathers all evidence anew on the combined result, has a new agent
// judge every requirement by it, and completes the run when all are met.
func (s *session) finalAudit(ctx context.Context, st *state) (done bool, err error) {
	if done, err := s.gather(ctx, st, "", st.AuditRound, st.Base, st.auditCommands()); !done {
		return false, err
	}
	g, ok := st.lastGate("", RoleSuccessAuditor, st.AuditRound)
	switch {
	case !ok || g.Round != st.AuditRound:
		return false, s.runAudit(ctx, st)
	case g.ok():
		line := "Teamwork is completed: every requirement is met. The result is in " + st.Location
		if !g.Passed {
			line = "Teamwork is completed with accepted risks. The result is in " + st.Location
		}
		if n := st.leftOpen(); n > 0 {
			line += ". The report names " + count(n, "problem") + " left open"
		}
		return true, s.change(func(t *txn) error { return t.setRun(RunCompleted, "") }, event{Kind: "run_completed", line: line})
	}
	open := st.faults("", st.AuditRound)
	texts := make([]string, 0, len(open))
	for _, f := range open {
		texts = append(texts, shorten(f.Text, 200))
	}
	return false, &stopError{state: RunBlocked, reason: "the final audit found what is not met: " + strings.Join(texts, "; ")}
}

func (s *session) runAudit(ctx context.Context, st *state) error {
	diff, err := s.work.Diff(ctx, st.Base)
	if err != nil {
		return s.broken(ctx, "read the changes", err)
	}
	job := Job{Name: fmt.Sprintf("%s.r%d", RoleSuccessAuditor, st.AuditRound), Role: RoleSuccessAuditor, Prompt: auditPrompt(st, diff), Access: st.access()}
	answer, agent, err := ask(ctx, s, "", job, func(a *successAnswer) (Problems, error) { return a.check(st.spec()), nil })
	if err != nil {
		return err
	}
	st.correct(&answer)
	unmet := 0
	for _, v := range answer.Requirements {
		if v.Verdict != verdictMet {
			unmet++
		}
	}
	return s.change(func(t *txn) error {
		return errors.Join(t.addGate(gate{Round: st.AuditRound, Name: RoleSuccessAuditor, Passed: unmet == 0, Audit: answer}), t.endAgent(agent, "done"))
	}, event{Kind: "audit_decided", Agent: job.Name, Detail: fmt.Sprintf("%d of %d requirements met", len(answer.Requirements)-unmet, len(answer.Requirements)),
		line: fmt.Sprintf("Final audit: %d of %d requirements met", len(answer.Requirements)-unmet, len(answer.Requirements))})
}

// correct overrules an auditor that calls a requirement met although its
// command failed in front of kode.
func (st *state) correct(a *successAnswer) {
	for i := range a.Requirements {
		v := &a.Requirements[i]
		r, _ := st.spec().requirement(v.ID)
		if e, ok := st.find("", st.AuditRound, r.Command); r.Command != "" && v.Verdict == verdictMet && (!ok || e.ExitCode != 0) {
			v.Verdict, v.Reason = verdictNotMet, fmt.Sprintf("its command %s did not succeed (%s), whatever the auditor said: %s", r.Command, e.outcome(), v.Reason)
		}
	}
	slices.SortStableFunc(a.Requirements, func(x, y requirementVerdict) int { return st.position(x.ID) - st.position(y.ID) })
}

func (st *state) position(id string) int {
	return slices.IndexFunc(st.spec().Requirements, func(r Requirement) bool { return r.ID == id })
}
