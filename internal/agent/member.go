package agent

import (
	"cmp"
	"context"
	"errors"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// MemberSpec is an agent that stays after its answer, to be told more: a member
// of a team.
type MemberSpec struct {
	Name string
	// Once says that it is asked one thing only and then has ended.
	Once bool
	// Def is how it works: a definition of the user's or one made for it.
	Def    CustomAgent
	Bounds Bounds
	// Worktree gives it a git worktree of its own, or the one at Reopen.
	Worktree bool
	Reopen   string
	// Tools adds the tools that members of a team have.
	Tools func(ToolExecutor) ToolExecutor
	// History is the conversation it goes on with, "" of a new one.
	History []llm.Message
	// Used are the tokens that it has sent and got in another process, for its progress.
	Used int
	// OnUsage is told what each request used and cost.
	OnUsage func(usage llm.TokenUsage, costUSD float64)
	// OnStep is called before each request of a turn. History has the steps so
	// far then, for a process that may be killed before the turn ends.
	OnStep func(m *Member)
}

// Member is an open MemberSpec. One goroutine uses it.
type Member struct {
	s       *SubagentExecutor
	spec    MemberSpec
	place   taskPlace
	loop    *Loop
	session *Session
	changed changedFiles
	carry   any // see SubagentScope.Carry
}

// OpenMember prepares a member; ctx ends its worktree's helpers, not its turns.
func (s *SubagentExecutor) OpenMember(ctx context.Context, spec MemberSpec) (*Member, error) {
	m := &Member{s: s, spec: spec}
	var auth *Authorizer
	readOnly := spec.Def.ReadOnly
	if parent := s.opts.ParentAuthorizer; parent != nil {
		readOnly = readOnly || parent.WithBounds(spec.Bounds).Mode() == ModePlan
		auth = parent.NarrowChild(readOnly, nil).WithBounds(spec.Bounds)
	}
	place, refused := s.openTaskPlace(ctx, &taskRun{name: spec.Name, isolated: spec.Worktree, worktree: spec.Reopen}, auth)
	if refused != "" {
		return nil, errors.New(refused)
	}
	m.place = place
	setup, refused := s.setUpTask(&spec.Def, place, readOnly, auth)
	if refused != "" {
		m.Close(false, "")
		return nil, errors.New(refused)
	}
	if spec.Tools != nil {
		setup.exec = spec.Tools(setup.exec)
	}
	prefix, err := CapturePrefixSnapshot(s.customPrefix(spec.Def, setup.exec, readOnly, place.dir, place.skills))
	if err == nil {
		m.session, err = NewSession(SessionOptions{PrebuiltSnapshot: &prefix, Keeper: place.keeper})
	}
	if err != nil {
		m.Close(false, "")
		return nil, err
	}
	m.session.setHistory(spec.History)
	parent, _ := toolEventFrom(ctx)
	m.loop = NewLoop(LoopOptions{
		AgentName:          spec.Name,
		IsSubagent:         true,
		UseFastModel:       setup.fast,
		ModelChoice:        setup.model,
		MaxSteps:           setup.steps,
		BudgetNotices:      true,
		MaxTurnInputTokens: s.opts.MaxTurnInputTokens,
		Session:            m.session,
		DisableAutoRecall:  true,
		Router:             s.opts.Router,
		Executor:           setup.exec,
		LifecycleHooks:     s.opts.LifecycleHooks,
		ScopeContext: s.bindScope(SubagentScope{
			Name: spec.Name, Parent: cmp.Or(parent.AgentName, "main"), IsSubagent: true, ReadOnly: readOnly, Authorizer: place.auth,
			OnFileChange: m.changed.add, Carry: &m.carry,
		}),
	})
	return m, nil
}

// OfMembers is what the requests of members are counted as.
const OfMembers = "the members of a team"

// Run has the member answer prompt. take returns what others tell it meanwhile.
// The progress goes to the hooks of the session's sub-agents.
func (m *Member) Run(ctx context.Context, prompt string, take func() []string) (TurnOutcome, error) {
	progress := m.s.opts.Hooks
	progress.OnUsage = m.spec.OnUsage
	r := newChildReport(ToolEvent{AgentName: "main", ToolName: "team", Summary: m.spec.Name}, childStart{m.spec.Name, prompt, true}, progress)
	r.total = m.spec.Used // its progress is that of all its work
	defer func() { m.spec.Used = r.total }()
	hooks := r.hooks(progress)
	hooks.TakeMail = take
	if m.spec.OnStep != nil {
		hooks.BeforeStep = func() bool { m.spec.OnStep(m); return false }
	}
	if len(m.session.History()) == 0 {
		prompt += m.place.note
	}
	out, err := m.loop.RunTurn(llm.ForPart(unwatched(ctx), OfMembers), prompt, hooks)
	r.finish(childOutcome{TurnOutcome: out}, err, !m.spec.Once)
	return out, err
}

// History is its conversation, for it to be saved.
func (m *Member) History() []llm.Message { return m.session.History() }

// Changed are the files that it changed with its file tools.
func (m *Member) Changed() []string { return m.changed.list() }

// Prefix is the frozen part of its requests, for it to be saved.
func (m *Member) Prefix() PrefixSnapshot { return m.session.Prefix() }

// Close ends the tools of its worktree. over says that it does not come back,
// which the hooks of the session's sub-agents are told, with why it ended if it was
// not done. A worktree with anything in it stays.
func (m *Member) Close(over bool, failure string) {
	_ = m.place.close(m.changed.list())
	if report := m.s.opts.Hooks.OnSubagent; over && report != nil {
		report(SubagentEvent{Kind: SubagentFinished, Name: m.spec.Name, Background: true, Failure: failure})
	}
}
