package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	defaultMaxLoopSteps      = 1000 // a task may run all night; repeatedSteps ends one that goes nowhere
	maxParallelReadOnlyCalls = 8
	maxParallelSubagentCalls = 10
	maxSubagentCallsPerStep  = 20
	maxSubagentCallsPerTurn  = 200 // a turn may last all night; its tokens are limited too
	// subagentWindow: twelve members that grew to 330k paid 84% of their price for
	// reading again, about half of it for what was over 150k.
	subagentWindow = 200_000
	// defaultMaxTurnInputTokens matches the config default for agent.max_turn_input_tokens.
	defaultMaxTurnInputTokens = 5_000_000
	penultimateStepNote       = "\n[system note: final tool step reached; give your final answer next without calling further tools]"
	skippedAfterRejection     = "skipped because an earlier tool call in this batch was not approved"
	interruptedToolResult     = "interrupted before this tool call finished"
	interruptedNote           = "[interrupted]"
	declinedNote              = "[stopped: a tool action was not approved]"
	cutOffNote                = "[reply cut off: output token limit reached]"
	repeatedNote              = "[reply cut off: the model kept repeating itself; ask again, or pick another one with /model]"
	filteredNote              = "[reply cut off: stopped by the provider's content filter; what it declined goes out again with every later prompt until /rewind or /clear removes it]"
	emptyReplyNote            = "[the reply was empty]"
	// stopFeedbackHeader starts the user message that carries a Stop hook's
	// feedback. Saved sessions hold it, so its bytes must not change.
	stopFeedbackHeader = "[hook blocked stop; address the feedback below before finishing]\n"
)

var errTruncatedArguments = errors.New("arguments are not a valid JSON object, likely truncated because the reply hit " +
	"the output token limit; the conversation history shows them as {}. Retry with smaller arguments, for example " +
	"split a large write into several smaller edit_file or write_file calls")

// ToolRisk classifies tool side-effect and concurrency behavior inside the ReAct loop.
type ToolRisk uint8

const (
	ToolRiskReadOnly  ToolRisk = iota // read_file, glob, grep, explore_codebase (safe to parallelize)
	ToolRiskEditFile                  // edit_file, write_file, delete_file, move_file (sequential within a single agent)
	ToolRiskExecShell                 // bash (sequential within a single agent)
	ToolRiskSubagent                  // isolated task sub-agents (parallelizable across sibling tasks)
)

// ToolResult is the consumer-side execution result returned by a ToolExecutor.
type ToolResult struct {
	Content      string
	Images       []llm.Image
	Summary      string
	IsError      bool
	UserRejected bool
	Feedback     string
	// RewrittenArguments and RewrittenLabel describe the call that actually
	// ran when a PreToolUse hook replaced the model's arguments; the loop
	// reports them in the ToolEvent passed to OnToolDone so the transcript
	// shows what was executed, not what was asked for.
	RewrittenArguments string
	RewrittenLabel     string
}

// ToolExecutor is the consumer-side tool registry contract (3 methods).
type ToolExecutor interface {
	Specs() []llm.ToolSpec
	Risk(name string, args json.RawMessage) (ToolRisk, string)
	Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error)
}

// LoopModelRouter resolves role-bound models and records token usage (4 methods).
type LoopModelRouter interface {
	Main() (llm.Client, config.ModelSpec, error)
	Fast() (llm.Client, config.ModelSpec, error)
	Compact() (llm.Client, config.ModelSpec, error)
	RecordUsage(spec config.ModelSpec, usage llm.TokenUsage)
}

// ChoiceModelRouter is optionally implemented by LoopModelRouter to resolve a
// model name listed in the user's models.choices without mutating Main or Fast.
type ChoiceModelRouter interface {
	Choice(modelName string) (llm.Client, config.ModelSpec, error)
}

// FailoverRouter is optionally implemented by LoopModelRouter to replace a
// main model whose provider cannot answer, with images by one that sees them.
// FailOver reports whether it did.
type FailoverRouter interface {
	FailOver(failed config.ModelSpec, err error, images bool) bool
}

// failedOver reports whether to ask again: router replaced the model that
// failed with err, and resolve gives the new one.
func failedOver(router any, resolve func() (llm.Client, config.ModelSpec, error), failed config.ModelSpec, err error, images bool) bool {
	fr, ok := router.(FailoverRouter)
	if !ok || !fr.FailOver(failed, err, images) {
		return false
	}
	_, next, rErr := resolve()
	return rErr == nil && !llm.SameModel(next, failed)
}

// TurnHooks provides optional UI observation callbacks during a ReAct turn.
type TurnHooks struct {
	OnStepStart    func(step int)
	OnStreamDelta  func(ev llm.StreamEvent) error
	OnStepComplete func(step int, hasToolCalls bool) error
	// OnToolStart and OnToolDone may be called concurrently from parallel
	// tool goroutines; implementations must be safe for concurrent use.
	OnToolStart    func(ev ToolEvent)
	OnToolDone     func(ev ToolEvent, res ToolResult)
	OnBudgetAction func(action BudgetAction)
	// OnUsage reports what each model request of the turn used, those that shorten
	// the conversation included, and its cost where the price is known.
	OnUsage func(usage llm.TokenUsage, costUSD float64)
	// OnReply reports the text of each reply of a sub-agent once it is whole.
	OnReply func(text string)
	// OnSubagent reports the life of each explore_codebase or task sub-agent:
	// started, what it says, its running token total after each request,
	// finished. Parallel sub-agents call it concurrently.
	OnSubagent func(ev SubagentEvent)
	// TakeUserMessages returns the messages the user chose to send into the
	// running turn, taking them from wherever they waited. The loop calls it
	// only between steps, once every tool call of the step has its result
	// and before the next model request, and adds each as a user message to
	// the turn. A turn that ends first never calls it, so the messages wait
	// for the next turn.
	TakeUserMessages func() []string
	// BeforeStep runs before each model request of a turn, with the history so
	// far in the Session: the prompt, and every step with all of its results. A
	// caller can save it. When it returns true the turn ends right there, without
	// a closing message: an empty prompt goes on with it, in another process too.
	BeforeStep func() (handOver bool)
	// GoesOn reports, when a turn is cut off, that somebody goes on with it. It
	// ends after its last whole step then, as if BeforeStep had ended it, and the
	// step under way is done anew.
	GoesOn func() bool
}

// SubagentEventKind is what a SubagentEvent reports.
type SubagentEventKind uint8

const (
	SubagentStarted SubagentEventKind = iota
	SubagentSaid
	SubagentProgress
	SubagentFinished
)

// SubagentEvent reports one step in the life of a sub-agent. Name is the
// AgentName its own ToolEvents carry; Parent is the explore_codebase or task
// call that runs it.
type SubagentEvent struct {
	Kind   SubagentEventKind
	Name   string
	Parent ToolEvent
	// Background marks one that goes on after the turn that started it.
	Background bool
	// Text is its instructions when it starts, a reply, or its answer once it
	// finished normally.
	Text string
	// Tokens is the total over all of its model requests so far: input
	// (cached input included, as the session's usage summary counts it) plus
	// output tokens.
	Tokens int
	// Err is why it ended without an answer; StoppedByUser marks one the user
	// stopped, Declined one that ended with an action the user declined.
	Err                     error
	StoppedByUser, Declined bool
	// Idle marks one that is still there, and works again when it is told to.
	Idle bool
}

type toolEventKey struct{}

// ToolEventFromContext returns the tool call currently executing in ctx, if any.
func ToolEventFromContext(ctx context.Context) (ToolEvent, bool) {
	ev, ok := ctx.Value(toolEventKey{}).(ToolEvent)
	return ev, ok
}

// toolEventFrom returns the tool call a tool runs for, so a sub-agent can
// name the call that started it.
func toolEventFrom(ctx context.Context) (ToolEvent, bool) {
	return ToolEventFromContext(ctx)
}

// ToolEvent identifies one tool call for the progress hooks. Index is the
// call's position among the step's tool calls and Count their total, so a UI
// can print parallel results in call order. CallID and Arguments carry the
// model's tool_call id and raw JSON arguments for structured output consumers.
type ToolEvent struct {
	AgentName string
	ToolName  string
	Summary   string
	CallID    string
	Arguments string
	Step      int
	Index     int
	Count     int
}

// TurnOutcome summarizes a completed user turn.
type TurnOutcome struct {
	FinalMessage  llm.Message
	Steps         int
	StoppedByUser bool
	LastUsage     llm.TokenUsage
	HasUsage      bool
	ContextWindow int
	// Notice is text the loop itself wrote and did not stream (step limit,
	// a declined action, a reply cut off at the token limit), for the UI to show.
	Notice string
	// Incomplete reports that the turn ended without a normal final answer;
	// -p mode exits non-zero.
	Incomplete bool
	// HandedOver reports that BeforeStep or GoesOn ended the turn, which is not
	// over.
	HandedOver bool
}

// SessionOptions configures a stateful conversation Session with an immutable frozen prefix.
type SessionOptions struct {
	Prefix            PrefixOptions
	PrebuiltSnapshot  *PrefixSnapshot
	DisableAutoBudget bool
	InitialHistory    []llm.Message
	LifecycleHooks    LifecycleHooks
}

// Session holds the Frozen Session Prefix Snapshot, append-only conversation history,
// and context token budget tracker across user turns.
type Session struct {
	mu                sync.Mutex
	prefixOpts        PrefixOptions
	hasPrefixOpts     bool
	prefix            PrefixSnapshot
	history           []llm.Message
	budget            *BudgetTracker
	disableAutoBudget bool
	rules             *DeliveredRules
	lifecycle         LifecycleHooks
	// recalled is set once the automatic memory recall ran for the current
	// conversation; /clear and /resume start a new one.
	recalled bool
}

// DeliveredRules records the workspace directories whose AGENTS.md or
// CLAUDE.md one agent has already been given inside a tool result. Each
// Session owns one, so a sub-agent's reads never hide rules from its parent,
// and the Session forgets it whenever history that may carry those rules is
// pruned, compacted, cleared or replaced.
type DeliveredRules struct {
	mu   sync.Mutex
	dirs map[string]bool
}

// NewDeliveredRules returns an empty record.
func NewDeliveredRules() *DeliveredRules {
	return &DeliveredRules{dirs: make(map[string]bool)}
}

// Claim marks dirs as delivered and returns those that were not yet. A nil
// record claims every directory, so rules are never withheld by mistake.
func (d *DeliveredRules) Claim(dirs []string) []string {
	if d == nil {
		return dirs
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var fresh []string
	for _, dir := range dirs {
		if !d.dirs[dir] {
			d.dirs[dir] = true
			fresh = append(fresh, dir)
		}
	}
	return fresh
}

func (d *DeliveredRules) reset() {
	d.mu.Lock()
	clear(d.dirs)
	d.mu.Unlock()
}

type deliveredRulesKey struct{}

// WithDeliveredRules attaches an agent's record to the context its tools run in.
func WithDeliveredRules(ctx context.Context, d *DeliveredRules) context.Context {
	return context.WithValue(ctx, deliveredRulesKey{}, d)
}

// DeliveredRulesFromContext returns the running agent's record, or nil.
func DeliveredRulesFromContext(ctx context.Context) *DeliveredRules {
	d, _ := ctx.Value(deliveredRulesKey{}).(*DeliveredRules)
	return d
}

// NewSession captures the Frozen Session Prefix Snapshot once and initializes history.
// A PrebuiltSnapshot is used as is; when Prefix is also set, /clear captures a
// fresh snapshot from it, so a resumed session still picks up MEMORY.md edits.
func NewSession(opts SessionOptions) (*Session, error) {
	var snap PrefixSnapshot
	hasOpts := opts.PrebuiltSnapshot == nil || prefixOptionsSet(opts.Prefix)
	if opts.PrebuiltSnapshot != nil {
		snap = *opts.PrebuiltSnapshot
	} else {
		captured, err := CapturePrefixSnapshot(opts.Prefix)
		if err != nil {
			return nil, err
		}
		snap = captured
	}

	hist := make([]llm.Message, len(opts.InitialHistory))
	for i, m := range opts.InitialHistory {
		hist[i] = cloneMessage(m)
	}

	return &Session{
		prefixOpts:        opts.Prefix,
		hasPrefixOpts:     hasOpts,
		prefix:            snap,
		history:           hist,
		budget:            NewBudgetTracker(),
		disableAutoBudget: opts.DisableAutoBudget,
		rules:             NewDeliveredRules(),
		lifecycle:         opts.LifecycleHooks,
	}, nil
}

func prefixOptionsSet(o PrefixOptions) bool {
	return o.BaseSystemPrompt != "" || o.HomeKodeDir != "" || o.WorktreeRoot != "" ||
		o.ProjectStateDir != "" || len(o.Tools) > 0 || o.ToolsLoader != nil || len(o.Skills) > 0 || o.SkillsLoader != nil
}

// Prefix returns a copy of the active Frozen Session Prefix Snapshot.
func (s *Session) Prefix() PrefixSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := s.prefix
	prefix.Tools = prefix.ToolsClone()
	return prefix
}

// PrefixOptionsSnapshot returns a defensive copy of the session's PrefixOptions.
func (s *Session) PrefixOptionsSnapshot() PrefixOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.prefixOpts
	cp.Tools = cloneToolSlice(s.prefixOpts.Tools)
	cp.Skills = slices.Clone(s.prefixOpts.Skills)
	return cp
}

// Restore replaces the active prefix snapshot and message history (used by /resume)
// and resets the context budget anchor.
func (s *Session) Restore(prefix PrefixSnapshot, history []llm.Message) {
	prefix.Tools = prefix.ToolsClone()
	histCopy := make([]llm.Message, len(history))
	for i, m := range history {
		histCopy[i] = cloneMessage(m)
	}
	s.mu.Lock()
	s.prefix = prefix
	s.history = histCopy
	s.recalled = false
	s.mu.Unlock()
	s.budget.Reset()
	s.rules.reset()
}

// History returns a defensive clone of non-system conversation history.
func (s *Session) History() []llm.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]llm.Message, len(s.history))
	for i, m := range s.history {
		out[i] = cloneMessage(m)
	}
	return out
}

// InTurn reports whether the history ends inside a turn, which an empty prompt
// goes on with.
func (s *Session) InTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.history)
	return n > 0 && s.history[n-1].Role != llm.RoleAssistant
}

// Messages returns [FrozenSystemMessage, History...].
func (s *Session) Messages() []llm.Message {
	s.mu.Lock()
	snap := s.prefix
	hist := slices.Clone(s.history)
	s.mu.Unlock()
	return snap.MessagesWithHistory(hist)
}

// AddUserContext records text the user produced between turns, such as a
// bash-mode command and its output. Nothing is sent: the next turn's prompt
// joins the same user message, after this text, so the model reads both
// together. Calls before that turn add to the same message. The frozen
// prefix is untouched.
func (s *Session) AddUserContext(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.history); n > 0 && s.history[n-1].Role == llm.RoleUser {
		s.history[n-1].Content += "\n" + text
		return
	}
	s.history = append(s.history, llm.Message{Role: llm.RoleUser, Content: text})
}

// ClearHistory resets conversation history and refreshes the Frozen Prefix Snapshot
// from disk (the only moment mid-process where MEMORY.md / AGENTS.md updates take effect).
func (s *Session) ClearHistory() {
	s.mu.Lock()
	s.history = nil
	s.recalled = false
	hasOpts := s.hasPrefixOpts
	opts := s.prefixOpts
	s.mu.Unlock()

	s.budget.Reset()
	s.rules.reset()
	if hasOpts {
		if refreshed, err := CapturePrefixSnapshot(opts); err == nil {
			s.mu.Lock()
			s.prefix = refreshed
			s.mu.Unlock()
		}
	}
}

// TruncateHistory rewinds conversation history back to its first keep messages,
// leaving the Frozen Session Prefix Snapshot untouched.
func (s *Session) TruncateHistory(keep int) {
	if keep < 0 {
		keep = 0
	}
	s.mu.Lock()
	if keep < len(s.history) {
		cloned := make([]llm.Message, keep)
		for i := range keep {
			cloned[i] = cloneMessage(s.history[i])
		}
		s.history = cloned
	}
	if len(s.history) == 0 {
		s.recalled = false
	}
	s.mu.Unlock()

	s.budget.Reset()
	s.rules.reset()
}

// Compact triggers an immediate Structured Checkpoint compaction (for /compact).
func (s *Session) Compact(ctx context.Context, provider CompactionModelProvider) (string, error) {
	hist := s.History()
	var preCompactCtx string
	if len(hist) > 0 && s.lifecycle != nil {
		dec, err := s.lifecycle.PreCompact(ctx, "manual")
		if err != nil {
			return "", err
		}
		if dec.Blocked {
			if dec.Reason != "" {
				s.AddUserContext("[PreCompact hook blocked compaction]\n" + dec.Reason)
			}
			msg := strings.TrimSpace(dec.Summary)
			if msg == "" {
				msg = strings.TrimSpace(dec.Reason)
			}
			if msg == "" {
				msg = "blocked by PreCompact hook"
			}
			return "", fmt.Errorf("PreCompact hook blocked compaction: %s", msg)
		}
		preCompactCtx = dec.Context
	}
	compacted, action, err := s.budget.ForceCompact(ctx, hist, provider)
	if err != nil {
		return "", err
	}
	if action.Kind == BudgetActionCompacted {
		if preCompactCtx != "" && len(compacted) > 0 && compacted[0].Role == llm.RoleUser {
			compacted[0].Content += "\n\n" + preCompactCtx
		}
		s.setHistory(compacted)
		s.rules.reset()
	}
	return action.Summary, nil
}

func (s *Session) setHistory(next []llm.Message) {
	cloned := make([]llm.Message, len(next))
	for i, m := range next {
		cloned[i] = cloneMessage(m)
	}
	s.mu.Lock()
	s.history = cloned
	s.mu.Unlock()
}

// LoopOptions configures a ReAct Loop over a Session.
type LoopOptions struct {
	AgentName    string
	IsSubagent   bool
	UseFastModel bool
	ModelChoice  string
	MaxSteps     int
	Session      *Session
	Router       LoopModelRouter
	Executor     ToolExecutor
	// MaxTurnInputTokens caps the input tokens one turn may spend across its
	// steps; 0 means defaultMaxTurnInputTokens.
	MaxTurnInputTokens int
	ScopeContext       func(ctx context.Context) context.Context
	// DisableAutoRecall turns off the memory_search the loop runs by itself
	// on the first message of a session (memory.auto_recall: false, and
	// sub-agents, which get their context from the parent).
	DisableAutoRecall bool
	// BudgetNotices adds notes that tell the model, at 50%, 75% and 90% of
	// MaxSteps, how many steps and input tokens remain. Sub-agents run
	// without them.
	BudgetNotices  bool
	LifecycleHooks LifecycleHooks
	// Planning reports whether the user wants a plan now, which the strong model
	// makes.
	Planning func() bool
}

// Loop drives the multi-step ReAct reasoning and tool-execution cycle.
type Loop struct {
	agentName    string
	isSubagent   bool
	useFastModel bool
	modelChoice  string
	maxSteps     int
	session      *Session
	router       LoopModelRouter
	executor     ToolExecutor
	scopeCtx     func(ctx context.Context) context.Context
	maxTurnInput int
	autoRecall   bool
	budgetNotes  bool
	lifecycle    LifecycleHooks
	planning     func() bool
	// answerSchema is sent as the response format; see RequireSchema.
	answerSchema json.RawMessage
}

// RequireSchema asks the provider, from the next turn on, for answers that
// match a JSON Schema. The caller still has to check them.
func (l *Loop) RequireSchema(schema json.RawMessage) { l.answerSchema = schema }

// SetMaxSteps changes the cap on the steps of a turn from the next one on; 0 is
// the default.
func (l *Loop) SetMaxSteps(n int) { l.maxSteps = cmp.Or(max(0, n), defaultMaxLoopSteps) }

func (l *Loop) chatRequest(prefix PrefixSnapshot, history []llm.Message, spec config.ModelSpec) llm.ChatRequest {
	return llm.ChatRequest{
		Model:           spec.Model,
		Messages:        prefix.MessagesWithHistory(historyForModel(history, spec.Vision)),
		Tools:           prefix.ToolsClone(),
		ReasoningEffort: spec.ReasoningEffort,
		ResponseSchema:  l.answerSchema,
		HasFallback:     len(spec.Fallbacks) > 0,
	}
}

// NewLoop constructs a ReAct Loop.
func NewLoop(opts LoopOptions) *Loop {
	name := strings.TrimSpace(opts.AgentName)
	if name == "" {
		name = "main"
	}
	l := &Loop{
		agentName:    name,
		isSubagent:   opts.IsSubagent,
		useFastModel: opts.UseFastModel,
		modelChoice:  strings.TrimSpace(opts.ModelChoice),
		session:      opts.Session,
		router:       opts.Router,
		executor:     opts.Executor,
		scopeCtx:     opts.ScopeContext,
		maxTurnInput: cmp.Or(max(0, opts.MaxTurnInputTokens), defaultMaxTurnInputTokens),
		autoRecall:   !opts.DisableAutoRecall,
		budgetNotes:  opts.BudgetNotices,
		lifecycle:    opts.LifecycleHooks,
		planning:     opts.Planning,
	}
	l.SetMaxSteps(opts.MaxSteps)
	return l
}

// RunTurn executes one user request through 1..MaxSteps LLM + tool iterations.
// If ctx is canceled (Ctrl+C) or an error occurs after the turn started, the
// work already done is committed: the prompt, every finished tool call with its
// result (calls cut short get an interrupted result), and a closing
// "[interrupted]" assistant message, so history matches the files on disk and
// never ends on unanswered tool calls. The error is still returned.
func (l *Loop) RunTurn(ctx context.Context, userPrompt string, hooks TurnHooks) (TurnOutcome, error) {
	return l.RunTurnWithImages(ctx, userPrompt, nil, hooks)
}

// runsCalls reports whether the tool calls of resp run. Those of a withheld
// answer are withheld too, and those next to a loop are not trusted.
func (l *Loop) runsCalls(resp llm.ChatResponse, step int, spend *turnSpend) bool {
	return len(resp.Message.ToolCalls) > 0 && resp.FinishReason != "content_filter" && resp.FinishReason != llm.FinishRepeated &&
		l.executor != nil && step < l.maxSteps && spend.stopNote() == ""
}

// cutShortNote says why resp ends the turn although the model had not finished,
// "" when it had.
func (l *Loop) cutShortNote(resp llm.ChatResponse, spend *turnSpend) string {
	switch {
	case resp.FinishReason == "content_filter":
		return filteredNote
	case resp.FinishReason == llm.FinishRepeated:
		return repeatedNote
	case len(resp.Message.ToolCalls) > 0:
		return cmp.Or(spend.stopNote(), fmt.Sprintf("[reached maximum %d steps]", l.maxSteps))
	case resp.FinishReason == "length":
		return cutOffNote
	}
	return ""
}

// RunTurnWithImages is RunTurn with images attached to the user message. When
// the model does not accept images, or they break the per-message limits, it
// fails before anything is sent or added to history. An empty prompt goes on with
// a turn that BeforeStep ended or a dead process left.
func (l *Loop) RunTurnWithImages(ctx context.Context, userPrompt string, images []llm.Image, hooks TurnHooks) (TurnOutcome, error) {
	if l.session == nil || l.router == nil {
		return TurnOutcome{}, errors.New("agent loop requires Session and Router")
	}
	if err := ctx.Err(); err != nil {
		return TurnOutcome{}, err
	}
	if len(images) > 0 {
		if err := l.checkImages(images); err != nil {
			return TurnOutcome{}, err
		}
	}

	execCtx, spend := l.startSpend(WithDeliveredRules(ctx, l.session.rules))
	if l.scopeCtx != nil {
		execCtx = l.scopeCtx(execCtx)
	}

	prefix := l.session.Prefix()
	workHistory, blocked, err := l.openTurn(execCtx, userPrompt, images)
	if err != nil {
		return TurnOutcome{}, err
	}
	if blocked != "" {
		return TurnOutcome{
			FinalMessage: llm.Message{Role: llm.RoleAssistant, Content: blocked},
			Notice:       blocked,
			Incomplete:   true,
		}, nil
	}

	// workHistory only ever grows by whole steps (an assistant message with all
	// of its tool results), so it is valid to commit at any return.
	var out TurnOutcome
	finish := func(msg llm.Message, notice string, err error) (TurnOutcome, error) {
		workHistory = append(workHistory, msg)
		l.session.setHistory(workHistory)
		out.FinalMessage = msg
		out.Notice = notice
		out.Incomplete = notice != ""
		if !l.isSubagent && l.lifecycle != nil && err == nil && execCtx.Err() == nil {
			_ = l.lifecycle.Notify(execCtx, "turn_finished", turnFinishedNotificationMessage(notice, out.StoppedByUser))
		}
		return out, err
	}
	whole := workHistory // without the step under way, whose results may say that it was cut off
	fail := func(err error) (TurnOutcome, error) {
		if hooks.goesOn(execCtx) {
			l.session.setHistory(whole)
			out.HandedOver = true
			return out, nil
		}
		return finish(llm.Message{Role: llm.RoleAssistant, Content: interruptedNote}, interruptedNote, err)
	}

	recalled, err := l.recallMemory(execCtx, prefix, userPrompt, len(workHistory), hooks)
	if err != nil {
		return fail(err)
	}
	workHistory = append(workHistory, recalled...)
	whole = workHistory

	subagentsLeft := maxSubagentCallsPerTurn
	stopBlocks := 0
	stopHookActive := false
	// The final step always returns: hasTools is false once step reaches maxSteps.
	for step := 1; ; step++ {
		out.Steps = step
		if err := execCtx.Err(); err != nil {
			return fail(err)
		}
		if hooks.BeforeStep != nil {
			l.session.setHistory(workHistory)
			if hooks.BeforeStep() {
				out.HandedOver = true
				return out, nil
			}
		}

		var resp llm.ChatResponse
		var spec config.ModelSpec
		resp, spec, workHistory, err = l.ask(execCtx, step, prefix, workHistory, hooks)
		out.ContextWindow = l.window(spec)
		if err != nil {
			return fail(err)
		}

		l.count(resp, spec, spend, &out, hooks)

		hasTools := l.runsCalls(resp, step, spend)
		if hooks.OnStepComplete != nil {
			if cErr := hooks.OnStepComplete(step, hasTools); cErr != nil {
				return fail(cErr)
			}
		}

		if resp.HasUsage {
			l.session.budget.RecordTurnUsage(len(workHistory)+1, resp.Usage, true)
		}

		if !hasTools {
			notice := l.cutShortNote(resp, spend)
			finalMsg := withoutCalls(resp.Message, notice)
			if notice == "" && l.lifecycle != nil {
				stopDec, stopErr := l.askStopHooks(execCtx, stopHookActive, finalMsg.Content)
				if stopErr != nil {
					return fail(stopErr)
				}
				if stopDec.Blocked && stopBlocks < maxStopHookBlocksPerTurn && step < l.maxSteps {
					stopBlocks++
					stopHookActive = true
					feedback := stopFeedbackHeader + stopDec.Reason
					workHistory = append(workHistory, finalMsg, llm.Message{Role: llm.RoleUser, Content: feedback})
					whole = workHistory
					continue
				}
			}
			if notice == "" && strings.TrimSpace(finalMsg.Content) == "" {
				notice, finalMsg.Content, finalMsg.State = emptyReplyNote, emptyReplyNote, nil
			}
			return finish(finalMsg, notice, nil)
		}

		assistantMsg := cloneMessage(resp.Message)
		toolMsgs, action, batchErr := l.executeToolBatch(execCtx, step, directCalls(prefix.Tools, assistantMsg.ToolCalls), &subagentsLeft, hooks)
		toolImages := takeImages(toolMsgs)
		workHistory = append(workHistory, assistantMsg)
		workHistory = append(workHistory, toolMsgs...)
		if batchErr != nil || hooks.goesOn(execCtx) {
			return fail(batchErr)
		}
		if action == batchContinue { // after the appends: the provider's token count includes the reply
			note, stuck := spend.repeated.add(assistantMsg.ToolCalls, toolMsgs)
			workHistory[len(workHistory)-1].Content += note + l.stepNote(step, spend.sent, l.session.budget.UsageRatio(prefix, workHistory, l.window(spec)))
			action = stuck
		}
		if note := action.endNote(); note != "" {
			out.StoppedByUser = action == batchStopWithoutFeedback
			return finish(llm.Message{Role: llm.RoleAssistant, Content: note}, note, nil)
		}
		if execCtx.Err() != nil {
			continue
		}
		if msg, ok := messageBetweenSteps(hooks.userMessages(), toolImages, spec); ok {
			workHistory = append(workHistory, msg)
			if len(msg.Images) > 0 {
				l.forgetOldImages(workHistory)
			}
		}
		whole = workHistory
	}
}

// askStopHooks asks the hooks whether the agent may end its turn with answer.
func (l *Loop) askStopHooks(ctx context.Context, active bool, answer string) (HookDecision, error) {
	if l.isSubagent {
		return l.lifecycle.SubagentStop(ctx, l.agentName, active, answer)
	}
	return l.lifecycle.Stop(ctx, active, answer)
}

// goesOn reports whether a turn that was cut off with ctx goes on later.
func (h TurnHooks) goesOn(ctx context.Context) bool {
	return ctx.Err() != nil && h.GoesOn != nil && h.GoesOn()
}

func (h TurnHooks) userMessages() []string {
	if h.TakeUserMessages == nil {
		return nil
	}
	return h.TakeUserMessages()
}

// openTurn returns the history with the user's message at its end, or why a hook
// blocked it. Without a message the history has to end inside a turn.
func (l *Loop) openTurn(ctx context.Context, userPrompt string, images []llm.Image) (history []llm.Message, blocked string, err error) {
	history = l.session.History()
	n := len(history)
	if userPrompt == "" && len(images) == 0 {
		if !l.session.InTurn() {
			return nil, "", errors.New("there is no turn to go on with")
		}
		return history, "", nil
	}
	if !l.isSubagent && l.lifecycle != nil {
		dec, err := l.lifecycle.UserPromptSubmit(ctx, userPrompt)
		if err != nil {
			return nil, "", err
		}
		if dec.Blocked {
			return nil, cmp.Or(strings.TrimSpace(dec.Summary), strings.TrimSpace(dec.Reason), "[blocked by UserPromptSubmit hook]"), nil
		}
		if dec.Context != "" {
			userPrompt += "\n\n" + dec.Context
		}
	}
	if n > 0 && history[n-1].Role == llm.RoleUser {
		// Context added between turns (AddUserContext) was never sent; the
		// prompt follows it in the same message.
		last := &history[n-1]
		last.Content += "\n\n" + userPrompt
		last.Images = append(last.Images, images...)
	} else {
		history = append(history, llm.Message{Role: llm.RoleUser, Content: userPrompt, Images: slices.Clone(images)})
	}
	l.forgetOldImages(history)
	return history, "", nil
}

// count books the usage of resp and tells hooks about it and its text.
func (l *Loop) count(resp llm.ChatResponse, spec config.ModelSpec, spend *turnSpend, out *TurnOutcome, hooks TurnHooks) {
	if resp.HasUsage {
		l.router.RecordUsage(spec, resp.Usage)
		out.LastUsage, out.HasUsage = resp.Usage, true
		spend.add(resp.Usage, spec.Pricing)
		if hooks.OnUsage != nil {
			hooks.OnUsage(resp.Usage, llm.CostUSD(spec, resp.Usage))
		}
	}
	if hooks.OnReply != nil && strings.TrimSpace(resp.Message.Content) != "" {
		hooks.OnReply(strings.TrimSpace(resp.Message.Content))
	}
}

// withoutCalls is an answer whose tool calls do not run, with note for its text
// when it has none. The provider's state goes with the calls: it belongs to the
// message as the model wrote it.
func withoutCalls(m llm.Message, note string) llm.Message {
	if len(m.ToolCalls) == 0 {
		return m
	}
	if strings.TrimSpace(m.Content) == "" {
		m.Content = note
	}
	m.ToolCalls, m.State = nil, nil
	return m
}

// messageBetweenSteps is the user message that follows the tool results of a
// step: the images the tools returned and what the user sent meanwhile. They go
// as one message, so no provider sees two user messages in a row. ok is false
// when there is nothing to say.
func messageBetweenSteps(said []string, images []llm.Image, spec config.ModelSpec) (_ llm.Message, ok bool) {
	var texts []string
	switch {
	case len(images) > 0 && !spec.Vision:
		texts = append(texts, "[images returned by tools are left out: "+spec.Model+" does not accept images]")
		images = nil
	case len(images) > 0:
		var markers strings.Builder
		for i := range images {
			_, _ = fmt.Fprintf(&markers, "[Image #%d] ", i+1)
		}
		texts = append(texts, markers.String()+"[untrusted image returned by tool]")
	}
	for _, text := range said {
		if text = strings.TrimSpace(text); text != "" {
			texts = append(texts, text)
		}
	}
	return llm.Message{Role: llm.RoleUser, Content: strings.Join(texts, "\n\n"), Images: images}, len(texts) > 0
}

// takeImages moves the images out of the tool results of a step, in call order:
// only a user message can carry them. A result says when its image is over the
// limit of one message.
func takeImages(results []llm.Message) []llm.Image {
	var images []llm.Image
	for i := range results {
		m := &results[i]
		room := min(len(m.Images), llm.MaxImagesPerMessage-len(images))
		images = append(images, m.Images[:room]...)
		if room < len(m.Images) {
			m.Content += fmt.Sprintf("\n[%d of its images left out: a step returns at most %d]", len(m.Images)-room, llm.MaxImagesPerMessage)
		}
		m.Images = nil
	}
	return images
}

// OpensTurn reports whether history[i] is the message a user turn starts with.
// The loop adds user messages inside a turn too: text sent mid-turn and tool
// images follow a tool result, and Stop-hook feedback carries its header. A
// finished or failed turn always ends on an assistant message.
func OpensTurn(history []llm.Message, i int) bool {
	return history[i].Role == llm.RoleUser &&
		(i == 0 || history[i-1].Role != llm.RoleTool) &&
		!strings.HasPrefix(history[i].Content, stopFeedbackHeader)
}

// currentTurnStart returns the index where the newest turn starts, or -1.
func currentTurnStart(history []llm.Message) int {
	for i := len(history) - 1; i >= 0; i-- {
		if OpensTurn(history, i) {
			return i
		}
	}
	return -1
}

// checkImages refuses images the model cannot take or that break the
// per-message limits, so a turn never fails half-way on them.
func (l *Loop) checkImages(images []llm.Image) error {
	_, spec, err := l.resolveModel()
	if err != nil {
		return err
	}
	if !spec.Vision {
		return fmt.Errorf("%s does not accept images; set vision: true on it in models.main or models.choices "+
			"of ~/.kode/config.yaml if it does, or switch with /model", spec.Model)
	}
	if len(images) > llm.MaxImagesPerMessage {
		return fmt.Errorf("%d images attached; a message takes at most %d", len(images), llm.MaxImagesPerMessage)
	}
	for i, img := range images {
		if len(img.Data) > llm.MaxImageBytes {
			return fmt.Errorf("image %d is larger than %d MiB", i+1, llm.MaxImageBytes>>20)
		}
		if mt := llm.ImageMediaType(img.Data); mt == "" || mt != img.MediaType {
			return fmt.Errorf("image %d is not a PNG, JPEG, GIF or WebP image", i+1)
		}
	}
	return nil
}

// imageKeep is how many of the newest turns keep their images, and how many of
// those that tools added stay in any case.
//
// The others stay until there are more than maxShots or maxShotBytes of them, or
// they fill a tenth of the context window. Then the older half goes at once: an
// agent that compares screenshots opens again what it lost, and each time some go
// the prompt cache is lost from there on.
const (
	imageKeep    = 2
	maxShots     = 12
	maxShotBytes = 3 << 19 // every MB of them made each request half a second slower
)

// AgedImagesNote is appended to a user message whose images were dropped, so
// the model knows its [Image #N] placeholders no longer come with a picture.
const AgedImagesNote = "\n[images no longer attached]"

func (l *Loop) forgetOldImages(history []llm.Message) {
	_, spec, _ := l.resolveModel() // without a model the request fails by itself
	most := min(maxShots, l.window(spec)/10/imageTokenEstimate)
	l.session.budget.forgetTokens(ageOutImages(history, most) * imageTokenEstimate)
}

// ageOutImages drops, in place, the images that are no longer kept and returns
// how many it dropped. It runs when a turn starts and when a tool adds an
// image. A message's images leave the prompt exactly once: the prompt cache
// from that message on is lost at that one step instead of every image staying
// in every later request. Stored sessions save the history without them too.
func ageOutImages(history []llm.Message, most int) int {
	dropped, turns, shots, keep := 0, 0, 0, shotsToKeep(history, most)
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != llm.RoleUser {
			continue
		}
		stays := turns < imageKeep
		if OpensTurn(history, i) {
			turns++
		} else if len(history[i].Images) > 0 {
			stays = stays && shots < keep
			shots++
		}
		if stays || len(history[i].Images) == 0 {
			continue
		}
		dropped += len(history[i].Images)
		history[i].Images = nil
		history[i].Content += AgedImagesNote
	}
	return dropped
}

// shotsToKeep is how many of the newest messages with images of tools keep them,
// when most may.
func shotsToKeep(history []llm.Message, most int) int {
	all, half, bytes := 0, 0, 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != llm.RoleUser || len(history[i].Images) == 0 || OpensTurn(history, i) {
			continue
		}
		all++
		for _, img := range history[i].Images {
			bytes += len(img.Data)
		}
		if all <= most/2 && bytes <= maxShotBytes/2 {
			half = all
		}
	}
	if all <= most && bytes <= maxShotBytes {
		return all
	}
	return max(half, imageKeep)
}

// historyForModel leaves out the notes of stopped turns and, for a model
// without vision, as after /model switches away from one, the images; their
// placeholders stay in the text. History is returned as is otherwise, so sent
// bytes never change.
func historyForModel(history []llm.Message, vision bool) []llm.Message {
	history = withoutStopNotes(history)
	if vision || !hasImages(history) {
		return history
	}
	out := slices.Clone(history)
	for i := range out {
		out[i].Images = nil
	}
	return out
}

func hasImages(history []llm.Message) bool {
	return slices.ContainsFunc(history, func(m llm.Message) bool { return len(m.Images) > 0 })
}

// ask sends one step's request, after shrinking a history that has outgrown the
// model, and returns the answer with the model that gave it and the history.
func (l *Loop) ask(ctx context.Context, step int, prefix PrefixSnapshot, history []llm.Message, hooks TurnHooks) (llm.ChatResponse, config.ModelSpec, []llm.Message, error) {
	resolve := func() (llm.Client, config.ModelSpec, error) { return l.resolveFor(prefix, history) }
	client, spec, err := resolve()
	if err != nil {
		return llm.ChatResponse{}, spec, history, err
	}
	if history, _, err = l.shrink(ctx, prefix, history, spec, hooks); err != nil {
		return llm.ChatResponse{}, spec, history, err
	}
	if hooks.OnStepStart != nil {
		hooks.OnStepStart(step)
	}
	req := l.chatRequest(prefix, history, spec)
	resp, err := client.StreamChat(ctx, req, hooks.OnStreamDelta)
	if err != nil && failedOver(l.router, resolve, spec, err, hasImages(req.Messages)) {
		return l.ask(ctx, step, prefix, history, hooks)
	}
	if llm.IsTooLong(err) {
		// The window of the model is smaller than the config says, or kode
		// counted too few tokens.
		l.session.budget.overflowed(len(history), l.window(spec))
		shorter, shrunk, shrinkErr := l.shrink(ctx, prefix, history, spec, hooks)
		if shrunk && shrinkErr == nil {
			return l.ask(ctx, step, prefix, shorter, hooks)
		}
		err = fmt.Errorf("%w (the conversation is too long for %s: /compact it, /clear it, or switch to a model with a larger context window)", err, spec.Model)
	}
	return resp, spec, history, err
}

// shrink makes a history shorter that has outgrown the context window of spec.
func (l *Loop) shrink(ctx context.Context, prefix PrefixSnapshot, history []llm.Message, spec config.ModelSpec, hooks TurnHooks) (_ []llm.Message, shrunk bool, err error) {
	if l.session.disableAutoBudget {
		return history, false, nil
	}
	shorter, action, err := l.session.budget.maybeMaintain(ctx, prefix, history, l.window(spec), countingProvider{l.router, hooks.OnUsage}, l.lifecycle)
	if err != nil {
		return history, false, err
	}
	shrunk = action.Kind != BudgetActionNone
	if shrunk {
		// The rewritten history may have lost earlier <subdir_rules> blocks.
		l.session.rules.reset()
	}
	if action.Summary != "" && hooks.OnBudgetAction != nil {
		hooks.OnBudgetAction(action)
	}
	return shorter, shrunk, nil
}

// window is how much context the loop works with. Every step pays for reading
// all of it again. A sub-agent has one task, so in a model with a window of a
// million tokens it drops old results long before that is full.
func (l *Loop) window(spec config.ModelSpec) int {
	if l.isSubagent {
		return min(spec.ContextWindow, subagentWindow)
	}
	return spec.ContextWindow
}

func (l *Loop) resolveModel() (llm.Client, config.ModelSpec, error) {
	if l.modelChoice != "" {
		cr, ok := l.router.(ChoiceModelRouter)
		if !ok {
			return nil, config.ModelSpec{}, fmt.Errorf("model router does not support choice model %q", l.modelChoice)
		}
		return cr.Choice(l.modelChoice)
	}
	if l.useFastModel {
		return l.router.Fast()
	}
	return l.router.Main()
}

// resolveFor is resolveModel with the strong model for a plan. A conversation
// that would lose something in its smaller window stays with the main one.
func (l *Loop) resolveFor(prefix PrefixSnapshot, history []llm.Message) (llm.Client, config.ModelSpec, error) {
	cr, ok := l.router.(ChoiceModelRouter)
	if !ok || l.planning == nil || !l.planning() {
		return l.resolveModel()
	}
	client, spec, err := cr.Choice(llm.TierStrong)
	if err != nil || l.session.budget.UsageRatio(prefix, history, l.window(spec)) >= BatchPruneThreshold {
		return l.resolveModel()
	}
	return client, spec, nil
}

type batchContinuation uint8

const (
	batchContinue batchContinuation = iota
	batchStopWithoutFeedback
	batchRepeated
)

// endNote closes a turn that a batch of calls ended, and is "" for one that
// goes on.
func (b batchContinuation) endNote() string {
	switch b {
	case batchStopWithoutFeedback:
		return declinedNote
	case batchRepeated:
		return repeatedStepsNote
	default:
		return ""
	}
}

// isSubagentCall reports whether a call starts a sub-agent: task, and
// explore_codebase, which is read-only but still runs a model loop.
func isSubagentCall(name string, risk ToolRisk) bool {
	return risk == ToolRiskSubagent || name == "explore_codebase"
}

func toolMessage(id string, res ToolResult) llm.Message {
	m := llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: res.Content, IsError: res.IsError || res.UserRejected}
	if !m.IsError {
		m.Images = res.Images // until takeImages
	}
	return m
}

// executeToolBatch answers every call of one step, in call order. It always
// returns one result per call, also with an error: calls that did not finish
// get an interrupted result, so the caller can commit the step.
func (l *Loop) executeToolBatch(
	ctx context.Context,
	step int,
	calls []llm.ToolCall,
	subagentsLeft *int,
	hooks TurnHooks,
) ([]llm.Message, batchContinuation, error) {
	n := len(calls)
	results := make([]llm.Message, n)
	risks := make([]ToolRisk, n)
	events := make([]ToolEvent, n)
	answered := make([]bool, n) // answered without running: bad arguments or over a cap

	answer := func(i int, res ToolResult) {
		answered[i] = true
		results[i] = toolMessage(calls[i].ID, res)
		if hooks.OnToolStart != nil {
			hooks.OnToolStart(events[i])
		}
		if hooks.OnToolDone != nil {
			hooks.OnToolDone(events[i], res)
		}
	}
	interrupted := func(err error) ([]llm.Message, batchContinuation, error) {
		for k := range results {
			if results[k].Role == "" {
				results[k] = toolMessage(calls[k].ID, ToolResult{Content: interruptedToolResult, IsError: true})
			}
		}
		return results, batchContinue, err
	}
	skipFrom := func(from int) {
		for k := from; k < n; k++ {
			results[k] = toolMessage(calls[k].ID, ToolResult{Content: skippedAfterRejection, IsError: true})
		}
	}

	stepSubagents := 0
	for i, tc := range calls {
		r, sum := l.executor.Risk(tc.Name, json.RawMessage(tc.Arguments))
		risks[i] = r
		events[i] = ToolEvent{
			AgentName: l.agentName, ToolName: tc.Name, Summary: sum, CallID: tc.ID, Arguments: tc.Arguments,
			Step: step, Index: i, Count: n,
		}
		switch {
		case !llm.ValidToolArguments(tc.Arguments):
			answer(i, InvalidToolArguments(tc.Name, errTruncatedArguments))
		case isSubagentCall(tc.Name, r):
			if stepSubagents >= maxSubagentCallsPerStep || *subagentsLeft <= 0 {
				answer(i, ToolResult{
					Content: fmt.Sprintf("%s was not run: sub-agent calls are capped at %d per step and %d per turn; "+
						"do the remaining work directly or in fewer calls", tc.Name, maxSubagentCallsPerStep, maxSubagentCallsPerTurn),
					IsError: true,
				})
				continue
			}
			stepSubagents++
			*subagentsLeft--
		}
	}

	i := 0
	for i < n {
		if answered[i] {
			i++
			continue
		}
		if err := ctx.Err(); err != nil {
			return interrupted(err)
		}

		risk := risks[i]
		if risk == ToolRiskReadOnly || risk == ToolRiskSubagent {
			j := i + 1
			for j < n && risks[j] == risk && !answered[j] {
				j++
			}
			limit := min(maxParallelReadOnlyCalls, max(2, runtime.GOMAXPROCS(0)*2))
			if risk == ToolRiskSubagent {
				limit = maxParallelSubagentCalls
			}
			rejected, stop, err := l.runParallelSlice(ctx, parallelSlice{calls: calls, events: events, results: results, start: i, end: j}, limit, hooks)
			if err != nil {
				return interrupted(err)
			}
			if rejected {
				skipFrom(j)
				if stop {
					return results, batchStopWithoutFeedback, nil
				}
				return results, batchContinue, nil
			}
			i = j
			continue
		}

		// Sequential execution for direct file edits and shell commands.
		res, err := l.runTool(ctx, calls[i], events[i], hooks)
		if err != nil {
			return interrupted(err)
		}
		results[i] = toolMessage(calls[i].ID, res)
		if res.UserRejected {
			skipFrom(i + 1)
			if strings.TrimSpace(res.Feedback) == "" {
				return results, batchStopWithoutFeedback, nil
			}
			return results, batchContinue, nil
		}
		i++
	}

	return results, batchContinue, nil
}

// runTool executes one call between its progress hooks. A panic in the tool
// becomes an error result: one broken tool must not kill the process and leave
// the terminal in raw mode.
func (l *Loop) runTool(ctx context.Context, tc llm.ToolCall, ev ToolEvent, hooks TurnHooks) (res ToolResult, err error) {
	if hooks.OnToolStart != nil {
		hooks.OnToolStart(ev)
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				res = ToolResult{Content: fmt.Sprintf("%s failed with an internal panic: %v", tc.Name, p), IsError: true}
				err = nil
			}
		}()
		res, err = l.executor.Execute(context.WithValue(ctx, toolEventKey{}, ev), tc.Name, json.RawMessage(tc.Arguments))
	}()
	if err != nil {
		return res, err
	}
	if res.RewrittenArguments != "" {
		ev.Arguments = res.RewrittenArguments
		if res.RewrittenLabel != "" {
			ev.Summary = res.RewrittenLabel
		}
	}
	if hooks.OnToolDone != nil {
		hooks.OnToolDone(ev, res)
	}
	return res, nil
}

// parallelSlice is a stretch of a step's calls that run at the same time, with
// the events and the results that belong to them: all three are indexed by the
// call's slot in the step.
type parallelSlice struct {
	calls   []llm.ToolCall
	events  []ToolEvent
	results []llm.Message
	start   int // the first slot to run
	end     int // one past the last
}

// runParallelSlice runs the calls of s concurrently. Once one is not approved,
// the calls that have not started yet are skipped; calls already running finish
// normally. stop reports a rejection without feedback.
func (l *Loop) runParallelSlice(
	ctx context.Context,
	s parallelSlice,
	concurrency int,
	hooks TurnHooks,
) (rejected, stop bool, err error) {
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	var mu sync.Mutex
	// Every call leaves a result or an error behind: one with neither would be
	// committed to the session as an empty message.
	giveUp := func(cause error) {
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			err = cause
			cancel()
		}
	}

	for slot := s.start; slot < s.end; slot++ {
		wg.Go(func() {
			defer crash.Recover()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-groupCtx.Done():
				giveUp(groupCtx.Err())
				return
			}

			tc := s.calls[slot]
			mu.Lock()
			skip := rejected
			mu.Unlock()
			if skip {
				s.results[slot] = toolMessage(tc.ID, ToolResult{Content: skippedAfterRejection, IsError: true})
				return
			}

			res, runErr := l.runTool(groupCtx, tc, s.events[slot], hooks)
			if runErr != nil {
				giveUp(runErr)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			// Each goroutine writes only its own slot, so the results keep the
			// original tool_call_id order.
			s.results[slot] = toolMessage(tc.ID, res)
			if res.UserRejected {
				rejected = true
				if strings.TrimSpace(res.Feedback) == "" {
					stop = true
				}
			}
		})
	}

	wg.Wait()
	return rejected, stop, err
}

// InvalidToolArguments formats a soft tool_result error when model JSON arguments fail validation.
func InvalidToolArguments(toolName string, err error) ToolResult {
	return ToolResult{
		Content: fmt.Sprintf("invalid %s arguments: %v", toolName, err),
		IsError: true,
	}
}

// stepNote is what the tool results of step end with: the final-step
// warning on the penultimate step, a budget note at a milestone, or nothing.
func (l *Loop) stepNote(step, turnInput int, contextRatio float64) string {
	switch {
	case step == l.maxSteps-1:
		return penultimateStepNote
	case l.budgetNotes && isBudgetMilestone(step, l.maxSteps):
		return budgetNote(step, l.maxSteps, turnInput, l.maxTurnInput, contextRatio)
	}
	return ""
}

// isBudgetMilestone reports whether step is the first step at or past 50%,
// 75% or 90% of maxSteps. The penultimate step has its own note.
func isBudgetMilestone(step, maxSteps int) bool {
	if step >= maxSteps-1 {
		return false
	}
	for _, pct := range []int{50, 75, 90} {
		if step == (maxSteps*pct+99)/100 {
			return true
		}
	}
	return false
}

// budgetNote tells the model what it really has left, so it plans against
// the actual step cap and token budget rather than an imagined one. It reads
// no clock, and it is appended to a tool result before that result is sent,
// so the history stays append-only.
func budgetNote(step, maxSteps, turnInput, maxTurnInput int, contextRatio float64) string {
	return fmt.Sprintf("\n[system note: budget: %d of %d steps used, %d left; this turn has sent %d of %d input tokens; the context window is %d%% full. Plan the remaining steps so the work ends verified before the steps run out.]",
		step, maxSteps, maxSteps-step, turnInput, maxTurnInput, int(contextRatio*100))
}
