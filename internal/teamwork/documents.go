package teamwork

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// document writes the documents of the run. They are made from the database
// and can be made again, so a failure is told and stops nothing.
func (s *session) document(st *state) {
	if s.written == nil {
		s.written = map[string]string{}
	}
	if err := writeDocuments(filepath.Join(s.opts.Dir, s.id), st, s.written); err != nil {
		s.tell("The documents of the teamwork run could not be written: " + err.Error())
	}
}

// writeDocuments writes the documents of a run that are not in written yet, or
// not like this. Each is replaced as a whole, so a reader never sees half of
// one. They are not synced: after a power cut the database has everything.
func writeDocuments(dir string, st *state, written map[string]string) error {
	for name, text := range st.documents() {
		if old, ok := written[name]; ok && old == text {
			continue
		}
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(file+".tmp", []byte(text), 0o600); err != nil {
			return err
		}
		if err := os.Rename(file+".tmp", file); err != nil {
			return err
		}
		written[name] = text
	}
	return nil
}

// documents renders everything a person can read, by path.
func (st *state) documents() map[string]string {
	docs := map[string]string{"progress.md": st.progress(), "decisions.md": "# Decisions\n\n" + list(st.notesOf(eventDecision, "*"))}
	if st.SpecVersion > 0 {
		docs["request.md"] = fmt.Sprintf("Version %d, approved by the user.\n\n%s", st.SpecVersion, st.spec().Text)
	}
	if len(st.milestones) > 0 {
		docs["plan.md"] = st.planDocument()
	}
	for _, m := range st.milestones {
		docs["milestones/"+m.ID+".md"] = st.milestoneDocument(m)
		if m.Handoff != nil {
			docs["handoffs/"+m.ID+".md"] = "# Handoff of milestone " + m.ID + "\n\n" + m.Handoff.markdown()
		}
	}
	for _, e := range st.evidence {
		name := "evidence/" + e.Milestone + ".md"
		if e.Milestone == "" {
			name = "evidence/final-audit.md"
		}
		docs[name] += e.markdown()
	}
	if _, audited := st.lastGate("", RoleSuccessAuditor, st.AuditRound); st.State.ended() || audited {
		docs["final-report.md"] = st.report()
	}
	return docs
}

func (e evidence) markdown() string {
	if e.Command == "" {
		return fmt.Sprintf("# Round %d\n\nSeen by kode at %s. Changed files:\n\n%s\n", e.Round, stamp(e.At), list(strings.Split(e.Output, "\n")))
	}
	text := fmt.Sprintf("## %s\n\nAt %s: %s\n\n%s\n", e.Command, stamp(e.At), e.outcome(), indent(e.Output))
	if e.Accepted != "" {
		text += "Accepted by the user: " + e.Accepted + "\n\n"
	}
	return text
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// indent makes a text a Markdown code block, whatever fences it holds.
func indent(s string) string {
	return "    " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n    ") + "\n"
}

func (h *handoff) markdown() string {
	var p prompt
	p.say("- Specification: version %d", h.SpecVersion)
	p.say("- Files are in: %s\n", h.Location)
	p.say("Milestones passed:\n\n%s", list(h.Passed))
	p.say("Changed files:\n\n%s", list(h.Files))
	p.say("Evidence:\n\n%s", list(h.Evidence))
	p.say("Decisions:\n\n%s", list(h.Decisions))
	p.say("Risks and open points:\n\n%s", list(h.Risks))
	if h.Next != "" {
		p.say("What comes next:\n\n%s", h.Next)
	}
	return p.String()
}

// handoffs are the documents of all passed milestones.
func (st *state) handoffs() string {
	var p prompt
	for _, m := range st.passed() {
		if m.Handoff != nil {
			p.say("# Milestone %s: %s\n\n%s", m.ID, m.Goal, m.Handoff.markdown())
		}
	}
	return p.String()
}

func (st *state) planDocument() string {
	var p prompt
	p.say("# Plan\n")
	for _, m := range st.milestones {
		p.say("## %s: %s\n", m.ID, m.Goal)
		p.say("- State: %s\n- Specification: version %d\n- Depends on: %s\n- Requirements: %s", m.State, m.SpecVersion, words(m.DependsOn), words(m.Requirements))
		p.say("- Verified by:\n%s", indent(list(st.commandsOf(m))))
		for _, t := range st.tasksOf(m, 0) {
			p.say("- Task %s, %s: owns %s, depends on %s", t.ID, t.Plan.Title, words(t.Plan.Owned), words(t.Plan.DependsOn))
		}
		p.say("")
	}
	return p.String()
}

func words(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func (st *state) progress() string {
	var p prompt
	usage, prompts := st.usage()
	p.say("# Progress\n\nThe run %s is %s. %s\n", st.ID, st.State, st.Reason)
	p.say("- Goal: %s\n- Used: %.2f of %.2f USD, %d of %d tokens, %.0f of %d minutes, %d of %d messages\n",
		st.Goal, usage.CostUSD, st.Limits.USD, usage.Counted(), st.Limits.Tokens, st.Active.Minutes(), st.Limits.Minutes, prompts, st.Limits.Messages)
	if choices := st.choices(); len(choices) > 0 {
		p.say("You can now:\n")
		for _, c := range choices {
			p.say("- %s", c)
		}
		p.say("")
	}
	for _, m := range st.milestones {
		p.say("- %s %s (round %d): %s", m.ID, m.State, m.Round, m.Goal)
		for _, t := range st.tasksOf(m, -1) {
			p.say("  - %s %s: %s", t.ID, t.State, t.Plan.Title)
		}
	}
	return p.String()
}

func (st *state) milestoneDocument(m milestone) string {
	var p prompt
	p.say("# Milestone %s: %s\n\nState: %s, after %s. %s\n", m.ID, m.Goal, m.State, count(m.Round, repairRoundUnit), m.Reason)
	p.say("## Tasks\n")
	for _, t := range st.tasksOf(m, -1) {
		p.say("### %s: %s\n\n- State: %s %s\n- Owns: %s", t.ID, t.Plan.Title, t.State, t.Reason, words(t.owned()))
		if t.Result != nil {
			p.say("- Changed: %s\n- Its worker says: %s", words(t.Files), t.Result.Summary)
		}
		p.say("")
	}
	p.say("## Reviews\n")
	for _, g := range st.gates {
		if g.Milestone != m.ID {
			continue
		}
		p.say("### Round %d, %s: %s\n\nLooked at:\n\n%s\nFindings:\n", g.Round, g.Name, g.verdict(), list(g.Answer.Checked))
		texts := make([]string, 0, len(g.Answer.Findings))
		for _, f := range g.Answer.Findings {
			texts = append(texts, f.Severity+": "+f.String())
		}
		p.say("%s", list(texts))
	}
	return p.String()
}

func (g gate) verdict() string {
	switch {
	case g.Passed:
		return "passed"
	case g.Accepted != "":
		return "failed, " + acceptance(g.Accepted)
	}
	return "failed"
}

// report is the final report. It is written from the state alone, so it says
// what is open whether or not somebody would like it.
func (st *state) report() string {
	var p prompt
	outcome := map[RunState]string{RunCompleted: "The run is completed.", RunCancelled: "The run was cancelled before it was completed."}[st.State]
	if outcome == "" {
		outcome = "The run is not completed."
	}
	audit, audited := st.lastGate("", RoleSuccessAuditor, st.AuditRound)
	p.say("# Final report\n\n%s %s\n", outcome, st.Reason)
	p.say("- Goal: %s\n- Specification: version %d\n- Result: %s\n", st.Goal, st.SpecVersion, cmp.Or(st.Location, "none, it never started"))
	p.say("## Requirements\n")
	verdicts := map[string]requirementVerdict{}
	for _, v := range audit.Audit.Requirements {
		verdicts[v.ID] = v
	}
	for _, r := range st.spec().Requirements {
		v, ok := verdicts[r.ID]
		switch {
		case !ok:
			p.say("- %s, NOT VERIFIED: %s", r.ID, r.Text)
		case v.Verdict == verdictMet:
			p.say("- %s, met: %s\n  Evidence: %s", r.ID, r.Text, v.Reason)
		default:
			p.say("- %s, NOT MET: %s\n  Reason: %s", r.ID, r.Text, v.Reason)
		}
	}
	if audited && audit.Accepted != "" {
		p.say("\nThe user accepted what is not met: %s", audit.Accepted)
	}
	p.say("\n## Milestones\n")
	for _, m := range st.milestones {
		p.say("- %s, %s after %s: %s %s", m.ID, m.State, count(m.Round, repairRoundUnit), m.Goal, m.Reason)
	}
	st.reportEvidence(&p)
	p.say("## Open points and risks\n")
	var open, minor []string
	for _, m := range st.passed() {
		for _, r := range st.risks(m) {
			if small, ok := strings.CutPrefix(r, minorRisk); ok {
				minor = append(minor, m.ID+", "+small)
			} else {
				open = append(open, m.ID+", "+r)
			}
		}
	}
	open = append(open, audit.Audit.Open...)
	for _, m := range st.milestones {
		if m.State != MilestonePassed {
			open = append(open, fmt.Sprintf("%s is not done", m.ID))
		}
	}
	p.say("%s", list(open))
	if len(minor) > 0 {
		p.say("Minor, from the reviews of every round, so that some may be repaired by now:\n\n%s", list(minor))
	}
	p.say("Attempts that kode blocked:\n\n%s", list(st.notesOf(eventBlocked, "*")))
	st.reportUsage(&p)
	p.say("## How to check and take over the result\n\nNothing was committed, pushed or opened as a pull request. The changes are uncommitted in %s. "+
		"Look at them there and run the commands above, then apply them with /worktrees, or throw them away.", st.Location)
	return p.String()
}

func (st *state) reportEvidence(p *prompt) {
	p.say("\n## Changes and evidence\n")
	files, final := st.files("", st.AuditRound), st.evidenceOf("", st.AuditRound)
	if len(final) == 0 {
		p.say("The combined result was not verified as a whole.\n")
		for _, m := range st.milestones {
			files = appendNew(files, st.files(m.ID, m.Round)...)
		}
	}
	p.say("Changed files:\n\n%s", list(files))
	p.say("Commands that kode ran on the combined result at the end:\n")
	ran := make([]string, 0, len(final))
	for _, e := range final {
		if e.Command != "" {
			ran = append(ran, e.Command+": "+e.outcome())
		}
	}
	p.say("%s", list(ran))
	p.say("The outputs are in evidence/, the reviews in milestones/.\n")
}

func (st *state) reportUsage(p *prompt) {
	usage, prompts := st.usage()
	rounds, tasks := 0, len(st.tasks)
	for _, m := range st.milestones {
		rounds += m.Round
	}
	p.say("## Usage\n\n- %s with %s, %s, %s", count(len(st.agents), "agent"), count(prompts, "message"), count(tasks, "task"), count(rounds, repairRoundUnit))
	p.say("- %d input tokens, of which %d cached, and %d output tokens", usage.InputTokens, usage.CachedTokens, usage.OutputTokens)
	p.say("- %.2f USD, estimated\n- %.0f minutes of work, from %s to %s\n", usage.CostUSD, st.Active.Minutes(), stamp(st.Created), stamp(st.Updated))
}
