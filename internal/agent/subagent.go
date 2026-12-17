package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	defaultExploreMaxSteps = 10
	defaultTaskMaxSteps    = 25
	maxExploreSummaryBytes = 16 << 10

	exploreSystemPrompt = `You are kode's read-only codebase explorer running in an isolated sub-agent context.
Investigate the user's query using read-only search and file tools, then return a concise, high-density technical summary citing exact file paths, line numbers, and symbol names.
Do not propose conversational filler and never use emojis.`

	taskSystemPrompt = `You are a focused kode task sub-agent operating with an isolated read-hash table and narrowed permissions.
Read every target file before editing it, complete the assigned task accurately, and return a concise plain-text summary of changes and verification results without emojis.`
)

// SubagentScope describes the isolated runtime identity and narrowed Authorizer
// bound to a spawned sub-agent's execution context.
type SubagentScope struct {
	Name       string
	IsSubagent bool
	ReadOnly   bool
	Authorizer *Authorizer
}

// WorktreeFactory provisions an isolated workspace ToolExecutor (e.g. a detached
// git worktree with its own *os.Root and ReadTracker) when task is called with worktree=true.
// cleanup runs when the task ends; a non-nil error (for example a worktree kept
// because it has uncommitted changes) is appended to the task result.
// Wrap the executor with WithSkills so the task lists the worktree's own skills.
type WorktreeFactory func(ctx context.Context, agentName string, childAuth *Authorizer) (executor ToolExecutor, worktreePath string, cleanup func() error, err error)

// WithSkills attaches the skill summaries of a worktree to its executor. A
// task running there lists these in <available_skills> instead of
// SubagentOptions.SkillsLoader, so the list matches what its skill tool reads.
func WithSkills(exec ToolExecutor, loader func() []SkillSummary) ToolExecutor {
	return skillsExecutor{ToolExecutor: exec, loader: loader}
}

type skillsExecutor struct {
	ToolExecutor
	loader func() []SkillSummary
}

// skillToolName is the tool that loads a skill's instructions; explore sub-agents do not get it.
const skillToolName = "skill"

// SubagentOptions configures the built-in explore_codebase and task sub-agent tools.
type SubagentOptions struct {
	Router           LoopModelRouter
	ParentAuthorizer *Authorizer
	HomeKodeDir      string
	UserHomeDir      string
	WorktreeRoot     string
	ProjectStateDir  string
	SkillsLoader     func() []SkillSummary
	ExploreMaxSteps  int
	TaskMaxSteps     int
	ScopeBinder      func(ctx context.Context, scope SubagentScope) context.Context
	WorktreeFactory  WorktreeFactory
	Hooks            TurnHooks
}

type exploreArgs struct {
	Query string   `json:"query"`
	Paths []string `json:"paths,omitempty"`
}

type taskArgs struct {
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
	Worktree    bool   `json:"worktree,omitempty"`
}

// SubagentExecutor wraps a base ToolExecutor, adding explore_codebase (read-only,
// fast_model) and task (write-capable, isolated ReadTracker & narrowed Authorizer).
type SubagentExecutor struct {
	base    ToolExecutor
	opts    SubagentOptions
	expSeq  atomic.Uint64
	taskSeq atomic.Uint64

	snapMu      sync.Mutex
	exploreSnap *PrefixSnapshot
	taskSnap    *PrefixSnapshot
}

// NewExecutorWithSubagents decorates base with explore_codebase and task tools.
func NewExecutorWithSubagents(base ToolExecutor, opts SubagentOptions) *SubagentExecutor {
	if opts.ExploreMaxSteps <= 0 {
		opts.ExploreMaxSteps = defaultExploreMaxSteps
	}
	if opts.TaskMaxSteps <= 0 {
		opts.TaskMaxSteps = defaultTaskMaxSteps
	}
	return &SubagentExecutor{
		base: base,
		opts: opts,
	}
}

func exploreToolSpec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "explore_codebase",
		Description: "Run a read-only multi-step codebase search/reading investigation in an isolated fast-model context and return only a compact synthesis.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Specific technical question, symbol, or subsystem flow to locate and summarize."
    },
    "paths": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional starting directories or file paths to prioritize."
    }
  },
  "required": ["query"]
}`),
	}
}

func taskToolSpec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "task",
		Description: "Delegate a self-contained coding or verification sub-task to an isolated sub-agent with its own read-hash table and narrowed permissions.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "description": {
      "type": "string",
      "description": "Short 3-6 word label shown in UI prompts and status lines."
    },
    "prompt": {
      "type": "string",
      "description": "Complete task instructions, target files, and verification criteria."
    },
    "worktree": {
      "type": "boolean",
      "description": "When true, execute inside an isolated git worktree so parallel tasks do not collide logically."
    }
  },
  "required": ["description", "prompt"]
}`),
	}
}

// Specs returns all base tools plus explore_codebase and task sorted strictly by Name.
func (s *SubagentExecutor) Specs() []llm.ToolSpec {
	baseSpecs := s.base.Specs()
	out := make([]llm.ToolSpec, 0, len(baseSpecs)+2)
	out = append(out, baseSpecs...)
	out = append(out, exploreToolSpec(), taskToolSpec())
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// Risk classifies explore_codebase as ToolRiskReadOnly and task as ToolRiskSubagent.
func (s *SubagentExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	switch name {
	case "explore_codebase":
		var a exploreArgs
		_ = json.Unmarshal(args, &a)
		q := truncateStringBytes(strings.TrimSpace(a.Query), 72)
		return ToolRiskReadOnly, "explore_codebase: " + q
	case "task":
		var a taskArgs
		_ = json.Unmarshal(args, &a)
		desc := truncateStringBytes(strings.TrimSpace(a.Description), 72)
		return ToolRiskSubagent, "task: " + desc
	default:
		return s.base.Risk(name, args)
	}
}

// Execute dispatches explore_codebase, task, or underlying workspace tools.
func (s *SubagentExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	switch name {
	case "explore_codebase":
		return s.runExplore(ctx, s.base, "", args)
	case "task":
		return s.runTask(ctx, args)
	default:
		return s.base.Execute(ctx, name, args)
	}
}

// runExplore reads through base, which is the worktree's executor when the
// caller is a task running in an isolated worktree; workDir is then that
// worktree, else "".
func (s *SubagentExecutor) runExplore(ctx context.Context, base ToolExecutor, workDir string, raw json.RawMessage) (ToolResult, error) {
	var args exploreArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("explore_codebase", err), nil
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return ToolResult{Content: "explore_codebase: query is required", IsError: true}, nil
	}

	agentName := fmt.Sprintf("explore-%d", s.expSeq.Add(1))
	roExec := &readOnlyExecutor{base: base}

	snap, err := s.getOrCaptureExploreSnapshot(roExec, workDir)
	if err != nil {
		return ToolResult{}, err
	}

	sess, err := NewSession(SessionOptions{
		PrebuiltSnapshot: &snap,
	})
	if err != nil {
		return ToolResult{}, err
	}

	var childAuth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		childAuth = s.opts.ParentAuthorizer.NarrowChild(true, nil)
	}

	loop := NewLoop(LoopOptions{
		AgentName:    agentName,
		UseFastModel: true,
		MaxSteps:     s.opts.ExploreMaxSteps,
		Session:      sess,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          roExec,
		ScopeContext: func(parentCtx context.Context) context.Context {
			if s.opts.ScopeBinder == nil {
				return parentCtx
			}
			return s.opts.ScopeBinder(parentCtx, SubagentScope{
				Name:       agentName,
				IsSubagent: true,
				ReadOnly:   true,
				Authorizer: childAuth,
			})
		},
	})

	prompt := query
	if len(args.Paths) > 0 {
		prompt += "\nFocus paths: " + strings.Join(args.Paths, ", ")
	}

	out, err := s.runChild(ctx, loop, agentName, prompt)
	if err != nil {
		return ToolResult{}, err
	}

	summary := strings.TrimSpace(out.FinalMessage.Content)
	if summary == "" {
		summary = "(explore_codebase produced no output)"
	}
	if len(summary) > maxExploreSummaryBytes {
		summary = truncateStringBytes(summary, maxExploreSummaryBytes) +
			fmt.Sprintf("\n[explore_codebase summary truncated to %d KiB]", maxExploreSummaryBytes>>10)
	}
	return ToolResult{
		Content: summary,
		Summary: fmt.Sprintf("%d steps", out.Steps),
	}, nil
}

func (s *SubagentExecutor) runTask(ctx context.Context, raw json.RawMessage) (res ToolResult, err error) {
	var args taskArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("task", err), nil
	}
	desc := strings.TrimSpace(args.Description)
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return ToolResult{Content: "task: prompt is required", IsError: true}, nil
	}
	if desc == "" {
		desc = "subtask"
	}

	agentName := fmt.Sprintf("task-%d", s.taskSeq.Add(1))
	var childAuth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		childAuth = s.opts.ParentAuthorizer.NarrowChild(false, nil)
	}

	targetBase := s.base
	skillsLoader := s.opts.SkillsLoader
	worktreeNote, workDir := "", ""
	if args.Worktree {
		if s.opts.WorktreeFactory == nil {
			return ToolResult{
				Content: "task worktree isolation is unavailable in this workspace (not a git repository or worktree spawner unconfigured)",
				IsError: true,
			}, nil
		}
		wtExec, wtPath, cleanup, wtErr := s.opts.WorktreeFactory(ctx, agentName, childAuth)
		if wtErr != nil {
			return ToolResult{
				Content: fmt.Sprintf("create isolated git worktree failed: %v", wtErr),
				IsError: true,
			}, nil
		}
		if cleanup != nil {
			defer func() {
				cErr := cleanup()
				switch {
				case cErr == nil:
				case err != nil:
					err = errors.Join(err, cErr)
				default:
					res.Content += "\n[" + cErr.Error() + "]"
				}
			}()
		}
		targetBase = wtExec
		if se, ok := wtExec.(skillsExecutor); ok {
			skillsLoader = se.loader
		}
		worktreeNote, workDir = "[worktree: "+wtPath+"]\n", wtPath
	}

	// Allow explore_codebase inside task, while disallowing nested recursive task spawning.
	taskExec := &taskScopedExecutor{
		base:    targetBase,
		parent:  s,
		workDir: workDir,
	}

	snap, err := s.getOrCaptureTaskSnapshot(taskExec, args.Worktree, workDir, skillsLoader)
	if err != nil {
		return ToolResult{}, err
	}

	sess, err := NewSession(SessionOptions{
		PrebuiltSnapshot: &snap,
	})
	if err != nil {
		return ToolResult{}, err
	}

	loop := NewLoop(LoopOptions{
		AgentName:    agentName,
		UseFastModel: false,
		MaxSteps:     s.opts.TaskMaxSteps,
		Session:      sess,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          taskExec,
		ScopeContext: func(parentCtx context.Context) context.Context {
			if s.opts.ScopeBinder == nil {
				return parentCtx
			}
			return s.opts.ScopeBinder(parentCtx, SubagentScope{
				Name:       agentName,
				IsSubagent: true,
				ReadOnly:   false,
				Authorizer: childAuth,
			})
		},
	})

	fullPrompt := fmt.Sprintf("Task (%s):\n%s", desc, prompt)
	out, err := s.runChild(ctx, loop, agentName, fullPrompt)
	if err != nil {
		return ToolResult{}, err
	}

	if out.StoppedByUser {
		return ToolResult{
			Content:      worktreeNote + fmt.Sprintf("[%s stopped: user declined action]", agentName),
			Summary:      "stopped by user",
			IsError:      true,
			UserRejected: true,
		}, nil
	}

	reply := strings.TrimSpace(out.FinalMessage.Content)
	if reply == "" {
		reply = "(task completed with no summary text)"
	}
	return ToolResult{
		Content: worktreeNote + reply,
		Summary: fmt.Sprintf("%s (%d steps)", agentName, out.Steps),
	}, nil
}

// runChild runs a sub-agent's turn with the parent's progress hooks and
// reports its start, running token total and end through OnSubagent, naming the
// tool call that started it.
func (s *SubagentExecutor) runChild(ctx context.Context, loop *Loop, name, prompt string) (TurnOutcome, error) {
	report := s.opts.Hooks.OnSubagent
	parent, _ := toolEventFrom(ctx)
	hooks := TurnHooks{
		OnToolStart:    s.opts.Hooks.OnToolStart,
		OnToolDone:     s.opts.Hooks.OnToolDone,
		OnBudgetAction: s.opts.Hooks.OnBudgetAction,
	}
	if report == nil {
		return loop.RunTurn(ctx, prompt, hooks)
	}
	report(SubagentEvent{Kind: SubagentStarted, Name: name, Parent: parent})
	// The loop calls OnUsage on its own goroutine before RunTurn returns, so
	// total needs no lock.
	total := 0
	hooks.OnUsage = func(u llm.TokenUsage) {
		total += max(0, u.InputTokens) + max(0, u.OutputTokens)
		report(SubagentEvent{Kind: SubagentProgress, Name: name, Parent: parent, Tokens: total})
	}
	out, err := loop.RunTurn(ctx, prompt, hooks)
	ev := SubagentEvent{Kind: SubagentFinished, Name: name, Parent: parent, Err: err, StoppedByUser: out.StoppedByUser, Tokens: total}
	if err == nil && !out.StoppedByUser {
		ev.Final = strings.TrimSpace(out.FinalMessage.Content)
	}
	report(ev)
	return out, err
}

// getOrCaptureExploreSnapshot shares one snapshot between explorers of the
// main workspace; one in a task's worktree (workDir set) gets its own, which
// names that worktree.
func (s *SubagentExecutor) getOrCaptureExploreSnapshot(roExec ToolExecutor, workDir string) (PrefixSnapshot, error) {
	opts := PrefixOptions{
		BaseSystemPrompt: exploreSystemPrompt,
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		WorkingDir:       workDir,
		Tools:            roExec.Specs(),
	}
	if workDir != "" {
		return CapturePrefixSnapshot(opts)
	}
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.exploreSnap != nil {
		return *s.exploreSnap, nil
	}
	snap, err := CapturePrefixSnapshot(opts)
	if err != nil {
		return PrefixSnapshot{}, err
	}
	s.exploreSnap = &snap
	return snap, nil
}

// getOrCaptureTaskSnapshot shares one snapshot between tasks in the main
// workspace; a task in its own worktree, workDir, gets its own.
func (s *SubagentExecutor) getOrCaptureTaskSnapshot(taskExec ToolExecutor, isolatedWorktree bool, workDir string, skillsLoader func() []SkillSummary) (PrefixSnapshot, error) {
	if isolatedWorktree {
		return CapturePrefixSnapshot(PrefixOptions{
			BaseSystemPrompt: taskSystemPrompt,
			HomeKodeDir:      s.opts.HomeKodeDir,
			UserHomeDir:      s.opts.UserHomeDir,
			WorktreeRoot:     s.opts.WorktreeRoot,
			WorkingDir:       workDir,
			ProjectStateDir:  s.opts.ProjectStateDir,
			Tools:            taskExec.Specs(),
			SkillsLoader:     skillsLoader,
		})
	}
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.taskSnap != nil {
		return *s.taskSnap, nil
	}
	snap, err := CapturePrefixSnapshot(PrefixOptions{
		BaseSystemPrompt: taskSystemPrompt,
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ProjectStateDir:  s.opts.ProjectStateDir,
		Tools:            taskExec.Specs(),
		SkillsLoader:     s.opts.SkillsLoader,
	})
	if err != nil {
		return PrefixSnapshot{}, err
	}
	s.taskSnap = &snap
	return snap, nil
}

// readOnlyExecutor strictly filters Specs() and Execute() to ToolRiskReadOnly tools,
// preventing explore_codebase from ever invoking file edits, shell commands, or sub-agents.
// It also drops the skill tool: the explore prompt carries no <available_skills>,
// and skill instructions direct work an explorer does not do.
type readOnlyExecutor struct {
	base ToolExecutor
}

func (r *readOnlyExecutor) Specs() []llm.ToolSpec {
	all := r.base.Specs()
	out := make([]llm.ToolSpec, 0, len(all))
	for _, sp := range all {
		risk, _ := r.base.Risk(sp.Name, nil)
		if risk == ToolRiskReadOnly && !readOnlyExcludedTool(sp.Name) {
			out = append(out, sp)
		}
	}
	return out
}

func readOnlyExcludedTool(name string) bool {
	switch name {
	case "explore_codebase", "task", skillToolName, "ask_user", "web_fetch", "web_search", "bash_output", "bash_kill":
		return true
	default:
		return false
	}
}

func (r *readOnlyExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	return r.base.Risk(name, args)
}

func (r *readOnlyExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if readOnlyExcludedTool(name) {
		return ToolResult{
			Content: fmt.Sprintf("tool %q is forbidden in read-only explore_codebase sub-agent", name),
			IsError: true,
		}, nil
	}
	risk, _ := r.base.Risk(name, args)
	if risk != ToolRiskReadOnly {
		return ToolResult{
			Content: fmt.Sprintf("tool %q is forbidden in read-only explore_codebase sub-agent", name),
			IsError: true,
		}, nil
	}
	return r.base.Execute(ctx, name, args)
}

type taskScopedExecutor struct {
	base    ToolExecutor
	parent  *SubagentExecutor
	workDir string // the task's own worktree, or ""
}

func (t *taskScopedExecutor) Specs() []llm.ToolSpec {
	baseSpecs := t.base.Specs()
	out := make([]llm.ToolSpec, 0, len(baseSpecs)+1)
	for _, sp := range baseSpecs {
		if sp.Name == "task" || sp.Name == "ask_user" {
			continue
		}
		out = append(out, sp)
	}
	out = append(out, exploreToolSpec())
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

func (t *taskScopedExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	if name == "explore_codebase" {
		return t.parent.Risk(name, args)
	}
	return t.base.Risk(name, args)
}

func (t *taskScopedExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if name == "task" {
		return ToolResult{
			Content: "nested task sub-agents are disabled; execute the task directly with available tools",
			IsError: true,
		}, nil
	}
	if name == "explore_codebase" {
		return t.parent.runExplore(ctx, t.base, t.workDir, args)
	}
	return t.base.Execute(ctx, name, args)
}
