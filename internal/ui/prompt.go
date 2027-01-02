package ui

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	diffContextLines  = 3
	maxLCSMatrixLines = 800
)

// Choice identifies the answer the user picked in an approval dialog.
type Choice uint8

const (
	ChoiceNo Choice = iota
	ChoiceYes
	ChoiceAutoEdit // yes, and allow every edit this session
	ChoicePersist  // yes, and don't ask again for this command's scope
	ChoiceNetwork  // yes, and with network access
)

// ApprovalResult captures the user's approval decision and optional directional feedback.
type ApprovalResult struct {
	Approved bool
	// ByPerson says that a person has read the question and answered it, and not a rule or
	// a second model.
	ByPerson bool
	Choice   Choice
	Feedback string
	// Later says of a judge that gave no answer that it may give one later: it is out of reach.
	Later bool
}

// EditPrompt describes a pending edit_file or write_file operation requiring user review.
type EditPrompt struct {
	AgentName  string
	IsSubagent bool
	// NoAutoEdit hides "Yes, allow all edits this session": the write must be approved every
	// time, as a MEMORY.md pin is (it becomes the system prompt of every later session).
	NoAutoEdit bool
	// EveryMode says that no permission mode allows the write: a hook asks about it, or /init.
	EveryMode  bool
	Operation  string
	Path       string
	OldContent string
	NewContent string
	// Does says what is done when that is not simply an edit of the file, such as "delete
	// cell 3"; the contents are then of that part of it.
	Does string
	// NewPath is where move_file puts the file; its content stays the same.
	NewPath string
	// Also are the other files the same change touches, as a rename does.
	Also []FileDiff
	// Recheck, when set, asks the permission policy again once the dialog's
	// turn comes (it may wait behind other agents' dialogs): true means an
	// answer given meanwhile ("allow all edits") now allows the edit, so it is
	// approved without asking.
	Recheck func() bool
}

// FileDiff is the change of one file.
type FileDiff struct{ Path, OldContent, NewContent string }

// ExternalReadPrompt describes a request to read a directory outside the active worktree.
type ExternalReadPrompt struct {
	AgentName  string
	TargetPath string
	Directory  string
}

// WebPrompt describes a pending outbound HTTP call (web_fetch or web_search)
// requiring per-domain user review.
type WebPrompt struct {
	AgentName        string
	IsSubagent       bool
	Tool             string
	Domain           string
	URL              string
	Reason           string
	CanPersistDomain bool
	// Recheck, when set, asks the permission policy again once the dialog's
	// turn comes so parallel requests to the same domain ask at most once.
	Recheck func() bool
}

// ReadScope is the user's answer to an external read prompt.
type ReadScope uint8

const (
	ReadDenied    ReadScope = iota
	ReadFileOnly            // this one file, this one time
	ReadDirectory           // the whole directory, read-only, for the session
)

// ProjectHooksPrompt describes untrusted .kode.yaml post-edit hooks requiring folder trust.
type ProjectHooksPrompt struct {
	WorktreeRoot string
	Hooks        []string
}

// ProjectAgentsPrompt describes untrusted .kode/agents/*.md sub-agent definitions requiring trust.
type ProjectAgentsPrompt struct {
	WorktreeRoot string
	Agents       []string
	// Prompts holds each agent's prompt body, in the order of Agents; the
	// dialog shows a bounded preview of it under the agent's line.
	Prompts  []string
	Modified bool
}

// LanguageServerPrompt describes the first start of a language server that can
// run code from the repository, asking whether this project is trusted for them.
type LanguageServerPrompt struct {
	Server       string
	Binary       string
	WorktreeRoot string
}

// DebugTrustPrompt describes the first launch of a debug adapter in a project
// (or after the adapter binary changed), asking whether this project and exact
// resolved adapter binary are trusted to compile and execute repository code.
type DebugTrustPrompt struct {
	Adapter      string
	Binary       string
	BinarySHA256 string
	Target       string
	WorktreeRoot string
}

// DebugStartPrompt describes a debug_start request requiring execution approval.
type DebugStartPrompt struct {
	AgentName  string
	IsSubagent bool
	PID        int // of the running process to attach to; 0 starts one
	Mode       string
	Target     string
	Args       string // quoted as a shell command line, empty without any
	Adapter    string
	Binary     string
	Reason     string
	// Breakpoints are those that run code in the process to attach to.
	Breakpoints []string
}

// DebugEvalPrompt describes a debug_eval (or conditional breakpoint) expression
// requiring execution approval before it is sent to the debug adapter.
type DebugEvalPrompt struct {
	AgentName  string
	IsSubagent bool
	Tool       string
	Expression string
	Frame      int
	HasFrame   bool
	Location   string
	Reason     string
}

// MCPProjectPrompt asks whether a repository folder is trusted to declare
// project MCP servers (.mcp.json or .kode.yaml).
type MCPProjectPrompt struct {
	WorktreeRoot string
	Sources      []string
}

// MCPServerPrompt asks whether a specific MCP server may be trusted (or
// re-trusted after its definition, tools or prompts changed).
type MCPServerPrompt struct {
	Server             string
	Source             string
	WorktreeRoot       string
	Transport          string
	Command            string
	URL                string
	EnvKeys            []string
	Env                []string // the names in env
	Headers            []string // the names in headers
	Variables          []string // the environment variables that the entry refers to
	APIKeyEnv          string
	Sandboxed          bool
	Network            bool // the user has given it the network before
	DefinitionModified bool
	ToolsModified      bool
	ToolChanges        MCPToolChanges // when ToolsModified
	Tools              []string
}

// MCPToolPrompt describes a pending mcp__<server>__<tool> invocation requiring user review.
type MCPToolPrompt struct {
	AgentName      string
	IsSubagent     bool
	Server         string
	Tool           string
	RawTool        string
	Arguments      string
	Reason         string
	CanPersistTool bool
	// Recheck, when set, asks the permission policy again once the dialog's
	// turn comes so parallel calls to the same MCP tool ask at most once.
	Recheck func() bool
}

// RemoteRepoPrompt describes a remote_repo_key association with kode server requiring user trust.
type RemoteRepoPrompt struct {
	WorktreeRoot  string
	RemoteURL     string
	RemoteRepoKey string
	PreviousKey   string
	// PendingForPreviousKey counts memory writes still queued for PreviousKey. They are never
	// sent to the new key's project.
	PendingForPreviousKey int
	// ServerFacts counts the facts that the project of PreviousKey has.
	ServerFacts int
}

// CodeUploadPrompt describes the first upload of a repository's source code to
// kode server for remote semantic_search.
type CodeUploadPrompt struct {
	WorktreeRoot  string
	RemoteURL     string
	RemoteRepoKey string
}

// PrompterOptions configures the serialized terminal approval Prompter.
type PrompterOptions struct {
	Editor         *Editor
	In             io.Reader
	Out            io.Writer
	Styles         Styles
	Terminal       Terminal
	NonInteractive bool
	// Activity, when set, shares its output lock with the prompts: its spinner
	// stops and its status lines wait while a prompt is open. The Editor's
	// ctrl+o shows its sub-agent details.
	Activity *Activity
	// OnShellGrant, OnEditGrant, OnWebGrant and OnMCPGrant, when set, put in place
	// the grant an answer gave ("don't ask again", "allow all edits") before the next
	// queued dialog is rechecked. The tool applies it too; twice changes nothing. The
	// notice is shown once the dialog is closed: until then no line can be printed.
	OnShellGrant func(ctx context.Context, req ShellPrompt) (notice string)
	// Mode is the permission mode of the session, the first offered for a plan.
	Mode func() string
	// Judge decides in place of the user, where ok is true.
	Judge func(ctx context.Context, req Request) (res ApprovalResult, ok bool)
	// JudgeAgain waits before a judge that was out of reach is asked again, see ApprovalResult.Later.
	// over is called once that wait is no longer a part of a longer one.
	JudgeAgain func(ctx context.Context) (over func(), err error)
	// Unanswered hears what was refused because nobody answered.
	Unanswered func(ctx context.Context, req Request)
	// Wait is how long a question of the agent of ctx waits for an answer before
	// it is refused; nil or 0 is for ever.
	Wait        func(ctx context.Context) time.Duration
	OnEditGrant func(ctx context.Context, req EditPrompt)
	OnWebGrant  func(ctx context.Context, req WebPrompt) (notice string)
	OnMCPGrant  func(ctx context.Context, req MCPToolPrompt) (notice string)
	// WorkWaits reports whether work that is none of the questions here waits for the keyboard, and
	// how long a list without a key may keep it, or a question, waiting. nil is never.
	WorkWaits func() (patience time.Duration, waits bool)
	// OnWait is told what the agent cannot go on without, for a caller that shows
	// it somewhere else too, until done runs. A value of answers answers
	// questions in place of the dialog; an approval has to be given in it.
	OnWait func(w Wait) (answers <-chan OutsideAnswer, done func())
	// LeavesOpen is for a session in the background: the user can go while it asks, with
	// EditorOptions.OnLeave, and it asks on.
	LeavesOpen bool
}

// Prompter serializes permission dialogs across concurrent agents onto a single
// terminal, one at a time, rendering TermSafe diffs and commands and reading
// the answers from the shared Editor input reader.
type Prompter struct {
	editor         *Editor
	out            io.Writer
	styles         Styles
	nonInteractive bool
	activity       *Activity
	onShellGrant   func(ctx context.Context, req ShellPrompt) string
	wait           func(ctx context.Context) time.Duration
	judge          func(ctx context.Context, req Request) (ApprovalResult, bool)
	mode           func() string
	onEditGrant    func(ctx context.Context, req EditPrompt)
	onWebGrant     func(ctx context.Context, req WebPrompt) string
	onMCPGrant     func(ctx context.Context, req MCPToolPrompt) string
	unanswered     func(ctx context.Context, req Request)
	judgeAgain     func(ctx context.Context) (over func(), err error)
	workWaits      func() (time.Duration, bool)
	queueMu        sync.Mutex
	queued         atomic.Int32 // who waits for queueMu
	granted        string       // the notice of the grant just given, guarded by queueMu
	asking         askingAgents
	modernGraph    atomic.Bool
}

// NewPrompter constructs a Prompter sharing opts.Editor's input buffer when provided.
func NewPrompter(opts PrompterOptions) *Prompter {
	ed := opts.Editor
	styles := opts.Styles
	out := opts.Out
	if ed == nil {
		ed = NewEditor(EditorOptions{
			In:       opts.In,
			Out:      opts.Out,
			Styles:   styles,
			Terminal: opts.Terminal,
		})
	}
	if out == nil {
		out = ed.out
	}
	if opts.Activity != nil {
		ed.activity = opts.Activity
		opts.Activity.setInput(ed)
	}
	ed.onWait, ed.leavesOpen = opts.OnWait, opts.LeavesOpen
	return &Prompter{
		editor:         ed,
		out:            out,
		styles:         styles,
		nonInteractive: opts.NonInteractive,
		activity:       opts.Activity,
		onShellGrant:   opts.OnShellGrant,
		wait:           opts.Wait,
		workWaits:      opts.WorkWaits,
		judge:          opts.Judge,
		mode:           opts.Mode,
		onEditGrant:    opts.OnEditGrant,
		onWebGrant:     opts.OnWebGrant,
		onMCPGrant:     opts.OnMCPGrant,
		unanswered:     opts.Unanswered,
		judgeAgain:     opts.JudgeAgain,
	}
}

// CanAnswer reports whether a person at a terminal can answer approval prompts.
func (p *Prompter) CanAnswer() bool {
	return p != nil && !p.nonInteractive && p.editor != nil && p.editor.tty.IsTerminal()
}

type withoutUserKey struct{}

// WithoutUser marks work that goes on while the user does something else, such
// as a background task: it may not ask them anything.
func WithoutUser(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutUserKey{}, true)
}

// CanAsk reports whether who can answer a question of the work that ctx
// belongs to. Tools ask it before they ask the user.
func CanAsk(ctx context.Context, who interface{ CanAnswer() bool }) bool {
	return who != nil && ctx.Value(withoutUserKey{}) == nil && who.CanAnswer()
}

// begin takes the dialog queue, so dialogs from parallel agents show one at
// a time and never interleave with status lines. The returned func gives it back.
func (p *Prompter) begin(agentName string) (release func()) {
	p.asking.add(agentName, 1)
	p.lockQueue()
	hold := p.activity.hold(cmp.Or(agentName, "main"))
	who := "kode"
	if agentName != "" && agentName != "main" { // the one that the user talks to
		who = "The agent " + agentName
	}
	p.editor.Ring(who + " waits for your answer")
	p.editor.setWaiting(true)
	return func() {
		p.editor.setWaiting(false)
		hold()
		if p.granted != "" && p.activity != nil {
			p.activity.Info(p.granted)
		}
		p.granted = ""
		p.queueMu.Unlock()
		p.asking.add(agentName, -1)
	}
}

// askingAgents counts the permissions that agents have asked for and that the user
// has not decided on, the one on the screen and those behind it.
type askingAgents struct {
	mu   sync.Mutex
	open map[string]int
}

func (a *askingAgents) add(name string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open == nil {
		a.open = map[string]int{}
	}
	a.open[name] += n
}

// Waits reports whether an agent waits for a permission.
func (p *Prompter) Waits(agentName string) bool {
	p.asking.mu.Lock()
	defer p.asking.mu.Unlock()
	return p.asking.open[agentName] > 0
}

// withoutAnswer begins the line of how long a question waits.
const withoutAnswer = "Without an answer "

// decide shows d and turns the answer into an ApprovalResult; the refusal
// carries what the user typed for the model, if anything.
func (p *Prompter) decide(ctx context.Context, d *approvalDialog) (ApprovalResult, error) {
	if wait := p.patience(ctx); wait > 0 {
		d.ends, d.later = time.Now().Add(wait), d.later && p.judgeAgain != nil
		d.notes = append(d.notes, withoutAnswer+"this is refused after "+roughly(wait)+", and kode goes on.")
		if d.later {
			d.notes[len(d.notes)-1] = withoutAnswer + "the second model is asked again after " + roughly(wait) + "."
		}
	}
	var choice Choice
	var feedback string
	nobody, err := p.attended(ctx, p.patience(ctx), func(ctx context.Context) (err error) {
		choice, feedback, err = p.editor.runDialog(ctx, d)
		return err
	})
	if err != nil || nobody {
		out := ApprovalResult{Approved: false, Choice: ChoiceNo}
		if nobody {
			out.Feedback = NobodyAnswered
		}
		return out, err
	}
	if choice == ChoiceNo {
		return ApprovalResult{Approved: false, Choice: ChoiceNo, Feedback: feedback}, nil
	}
	return ApprovalResult{Approved: true, ByPerson: true, Choice: choice}, nil
}

// refuseOption is the last answer of a dialog that asks on the model's
// behalf: a refusal that can say what to do instead.
var refuseOption = dialogOption{label: "No, and tell kode what to do differently", choice: ChoiceNo, feedback: true}

func yesNoOptions() []dialogOption {
	return []dialogOption{{label: "Yes", choice: ChoiceYes}, {label: "No", choice: ChoiceNo}}
}

// dialogTitle names what is asked, after the sub-agent asking for it.
func dialogTitle(agentName, what string) string {
	if name := strings.TrimSpace(agentName); name != "" && name != "main" {
		return name + " · " + what
	}
	return what
}

// indented shifts body rows two columns right, as Claude Code sets off the
// command or diff in a dialog.
func indented(rows func(width int) []string) func(width int) []string {
	return func(width int) []string {
		out := rows(max(1, width-2))
		for i, r := range out {
			out[i] = "  " + r
		}
		return out
	}
}

const becausePrefix = "Asking because: "

// askingBecause is the dim line that gives the policy's reason for asking.
func askingBecause(reason string, left ...ApprovalResult) (notes []string) {
	if reason = strings.TrimSpace(reason); reason != "" {
		notes = append(notes, becausePrefix+reason)
	}
	for _, l := range left {
		if l.Feedback != "" { // of a judge that did not decide
			notes = append(notes, "You decide, as "+l.Feedback)
		}
	}
	return notes
}

// ApproveEdit shows the diff of an edit_file or write_file (or a MEMORY.md
// pin) and asks Yes / Yes, allow all edits this session / No, and tell kode
// what to do differently; the grant is session-wide, so a sub-agent's answer
// covers every agent. The second answer is left out for a pin. When
// req.Recheck says the policy allows the edit by the time the dialog's turn
// comes, it is approved without asking. Ctrl+C rejects and returns
// ErrInputInterrupted.
func (p *Prompter) ApproveEdit(ctx context.Context, req EditPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	defer p.begin(req.AgentName)()
	if req.Recheck != nil && req.Recheck() {
		return ApprovalResult{Approved: true, Choice: ChoiceYes}, nil
	}

	base := path.Base(req.Path)
	what, question := "Edit file", "Do you want to make this edit to "+base+"?"
	switch strings.TrimSpace(req.Operation) {
	case "write_file":
		what, question = "Write file", "Do you want to overwrite "+base+"?"
		if req.OldContent == "" {
			what, question = "Create file", "Do you want to create "+base+"?"
		}
	case "delete_file":
		what, question = "Delete file", "Do you want to delete "+base+"?"
	case "move_file":
		what, question = "Move file", "Do you want to move "+base+"?"
	case "pin to":
		what, question = "Pin to memory", "Do you want to pin this line?"
	}
	if req.Does != "" {
		what, question = strings.ToUpper(req.Does[:1])+req.Does[1:], "Do you want to "+req.Does+" in "+base+"?"
	}
	where := req.Path
	if n := len(req.Also); n > 0 {
		what, question = "Edit files", fmt.Sprintf("Do you want to make these edits to %d files?", n+1)
		where += fmt.Sprintf(" and %d more", n)
	}
	options := []dialogOption{{label: "Yes", choice: ChoiceYes}}
	if !req.NoAutoEdit {
		options = append(options, dialogOption{label: "Yes, allow all edits this session", choice: ChoiceAutoEdit})
	}
	res, err := p.decide(ctx, &approvalDialog{
		title: dialogTitle(req.AgentName, what+" · "+where),
		body: indented(func(w int) []string {
			if req.NewPath != "" {
				return textRows(w, "to "+req.NewPath)
			}
			rows := changedRows(changedLines(req.OldContent, req.NewContent), w, p.styles)
			for _, f := range req.Also {
				rows = append(append(rows, ""), textRows(w, f.Path)...)
				rows = append(rows, changedRows(changedLines(f.OldContent, f.NewContent), w, p.styles)...)
			}
			return rows
		}),
		blocks:   req.pageBody,
		question: question,
		asks:     shortQuestion(question), // the title says the same
		from:     strings.TrimSuffix(dialogTitle(req.AgentName, ""), " · "),
		options:  append(options, refuseOption),
	})
	if res.Choice == ChoiceAutoEdit && p.onEditGrant != nil {
		p.onEditGrant(ctx, req)
	}
	return res, err
}

// ApproveShell shows the whole command, wrapped and lightly highlighted, with
// the policy's reason, and asks Yes / Yes, and don't ask again for <scope> /
// No, and tell kode what to do differently. The second answer is offered only
// when the policy can remember the command; OnShellGrant applies it before
// the queue moves on.
// A command longer than ten rows shows its first ones, and v the others. When req.Recheck says the policy allows the command by the time
// the dialog's turn comes, it is approved without asking.
func (p *Prompter) ApproveShell(ctx context.Context, req ShellPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	return p.settled(ctx, req.Request(), func(left ApprovalResult) (ApprovalResult, error) { return p.askShell(ctx, req, left) })
}

func (p *Prompter) askShell(ctx context.Context, req ShellPrompt, left ApprovalResult) (ApprovalResult, error) {
	defer p.begin(req.AgentName)()
	if req.Recheck != nil && req.Recheck() {
		return ApprovalResult{Approved: true, Choice: ChoiceYes}, nil
	}

	options := []dialogOption{{label: "Yes", choice: ChoiceYes}}
	if scope := p.shellGrantScope(req); scope != "" {
		options = appendGrant(options, grantAgainLabel+scope)
	} else if dir := strings.TrimSpace(req.AllowReadDir); dir != "" {
		options = appendGrant(options, "Yes, and allow reading "+dir+" for this session")
	}
	res, err := p.decide(ctx, &approvalDialog{
		title: dialogTitle(req.AgentName, req.title()),
		about: dialogTitle(req.AgentName, req.about()),
		body: indented(func(w int) []string {
			return commandRows(req.Command, w, p.styles)
		}),
		blocks:   func() []PageBlock { return commandBlocks(req.Command) },
		maxBody:  maxCommandRows,
		whole:    req.Unheld,
		notes:    askingBecause(req.Reason, left),
		later:    left.Later,
		question: "Do you want to proceed?",
		asks:     req.asks(),
		from:     strings.TrimSuffix(dialogTitle(req.AgentName, ""), " · "),
		options:  append(options, refuseOption),
	})
	if res.Choice == ChoicePersist && p.onShellGrant != nil && req.Into == "" { // who typed keeps that grant
		p.granted = p.onShellGrant(ctx, req)
	}
	return res, err
}

// maxGrantLabelRunes bounds the text of an answer that grants more than what is
// asked about.
const maxGrantLabelRunes = 240

// What the label of an answer that grants more than what is asked about says:
// the grant, and the scope when it is the whole project.
const (
	grantAgainLabel = "Yes, and don't ask again for "
	inThisProject   = " in this project"
)

// appendGrant adds an answer that grants more than what is asked about. What
// it covers is part of the label, so one too long to be read in the dialog is
// not offered, rather than cut.
func appendGrant(options []dialogOption, label string) []dialogOption {
	if utf8.RuneCountInString(label) > maxGrantLabelRunes {
		return options
	}
	return append(options, dialogOption{label: label, choice: ChoicePersist})
}

// maxCommandRows is how many rows of a command an approval shows before v is pressed.
const maxCommandRows = 10

// ApproveExternalRead asks whether a file outside the workspace may be read:
// once, or with its directory readable for the session, or not at all.
func (p *Prompter) ApproveExternalRead(ctx context.Context, req ExternalReadPrompt) (ReadScope, error) {
	if !CanAsk(ctx, p) {
		return ReadDenied, nil
	}
	res, err := p.settled(ctx, req.Request(), func(left ApprovalResult) (ApprovalResult, error) { return p.askRead(ctx, req, left) })
	switch {
	case err != nil:
		return ReadDenied, err
	case !res.Approved && res.Feedback != "":
		return ReadDenied, ReadRefusal(res.Feedback)
	case !res.Approved:
		return ReadDenied, nil
	case res.Choice == ChoicePersist:
		return ReadDirectory, nil
	}
	return ReadFileOnly, nil
}

func (p *Prompter) askRead(ctx context.Context, req ExternalReadPrompt, left ApprovalResult) (ApprovalResult, error) {
	defer p.begin(req.AgentName)()
	options := appendGrant([]dialogOption{{label: "Yes, this file once", choice: ChoiceYes}},
		"Yes, and allow reading "+req.Directory+" for this session")
	return p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, "Read outside the workspace"),
		body:     indented(func(w int) []string { return textRows(w, req.TargetPath) }),
		notes:    askingBecause("", left),
		later:    left.Later,
		question: "Do you want to allow this read?",
		options:  append(options, dialogOption{label: "No", choice: ChoiceNo}),
	})
}

// ApproveWeb shows the target domain and redacted URL of an outbound web call
// and offers allow once, don't ask again for <domain> in this project, or deny.
func (p *Prompter) ApproveWeb(ctx context.Context, req WebPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	return p.settled(ctx, req.Request(), func(left ApprovalResult) (ApprovalResult, error) { return p.askWeb(ctx, req, left) })
}

func (p *Prompter) askWeb(ctx context.Context, req WebPrompt, left ApprovalResult) (ApprovalResult, error) {
	defer p.begin(req.AgentName)()
	if req.Recheck != nil && req.Recheck() {
		return ApprovalResult{Approved: true, Choice: ChoiceYes}, nil
	}

	what := "Web fetch"
	switch tool := strings.TrimSpace(req.Tool); {
	case tool == "web_search":
		what = "Web search"
	case strings.HasPrefix(tool, "browser_"):
		what = "Browser"
	}
	domain := strings.TrimSpace(req.Domain)
	safeURL := httpclient.RedactURL(req.URL)

	var rows []string
	if domain != "" {
		rows = append(rows, "domain: "+domain)
	}
	if strings.TrimSpace(safeURL) != "" {
		rows = append(rows, "url:    "+safeURL)
	}

	options := []dialogOption{{label: "Yes, allow once", choice: ChoiceYes}}
	if req.CanPersistDomain && domain != "" {
		options = appendGrant(options, grantAgainLabel+domain+inThisProject)
	}
	question := "Do you want to allow this request?"
	if domain != "" {
		question = "Allow network access to " + domain + "?"
	}
	title := what
	if domain != "" {
		title += " · " + domain
	}
	res, err := p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, title),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    askingBecause(req.Reason, left),
		later:    left.Later,
		question: question,
		options:  append(options, refuseOption),
	})
	if res.Choice == ChoicePersist && p.onWebGrant != nil {
		p.granted = p.onWebGrant(ctx, req)
	}
	return res, err
}

// trust shows a yes/no dialog and reports a yes. No one to answer, Esc, Ctrl+D
// or the end of the input mean no; Ctrl+C returns ErrInputInterrupted.
func (p *Prompter) trust(ctx context.Context, d *approvalDialog) (bool, error) {
	choice, err := p.choose(ctx, d)
	return err == nil && choice == ChoiceYes, err
}

// choose is the answer to d, ChoiceNo when no one can give one.
func (p *Prompter) choose(ctx context.Context, d *approvalDialog) (choice Choice, err error) {
	if !CanAsk(ctx, p) {
		return ChoiceNo, nil
	}
	defer p.begin("")()
	if d.options == nil {
		d.options = yesNoOptions()
	}
	if openedByUser(ctx) {
		list, over := p.standsBack(ctx, d.whole, true)
		ctx = list
		defer over(&err)
	}
	choice, _, err = p.editor.runDialog(ctx, d)
	return choice, err
}

type openedKey struct{}

// OpenedByUser marks the questions of a command that the user has typed: like their lists, they
// stand back where the work needs the keyboard. Any other waits for its answer.
func OpenedByUser(ctx context.Context) context.Context {
	return context.WithValue(ctx, openedKey{}, true)
}

func openedByUser(ctx context.Context) bool { return ctx.Value(openedKey{}) != nil }

// ApproveProjectHooks shows every hook from the project's .kode.yaml and asks for trust.
func (p *Prompter) ApproveProjectHooks(ctx context.Context, req ProjectHooksPrompt) (bool, error) {
	return p.trust(ctx, &approvalDialog{
		title:    "Project hooks · " + req.WorktreeRoot,
		body:     indented(func(w int) []string { return textRows(w, req.Hooks...) }),
		notes:    []string{"The project's .kode.yaml runs these hooks inside the OS sandbox."},
		question: "Trust and run these project hooks?",
	})
}

// ApproveProjectAgents shows every custom sub-agent from .kode/agents/*.md and asks for trust.
func (p *Prompter) ApproveProjectAgents(ctx context.Context, req ProjectAgentsPrompt) (bool, error) {
	notes := []string{"These sub-agent definitions live in .kode/agents inside the repository; they still run under narrowed session permissions and never widen allow rules."}
	if req.Modified {
		notes = append([]string{"One or more .kode/agents/*.md files changed since you trusted them."}, notes...)
	}
	return p.trust(ctx, &approvalDialog{
		title: "Project sub-agents · " + req.WorktreeRoot,
		body: indented(func(w int) []string {
			var rows []string
			for i, a := range req.Agents {
				rows = append(rows, textRows(w, a)...)
				if i < len(req.Prompts) {
					rows = append(rows, proseRows(w, agentPromptPreview(req.Prompts[i])...)...)
				}
			}
			return rows
		}),
		notes:    notes,
		question: "Trust these project sub-agents?",
	})
}

// Bounds of the prompt preview in the project sub-agents trust dialog.
const (
	agentPreviewLines = 8
	agentPreviewRunes = 160
)

// agentPromptPreview returns the first lines of an agent's prompt body, each
// cut to agentPreviewRunes, and a count of the lines left out.
func agentPromptPreview(body string) []string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{"  │ (empty prompt)"}
	}
	var out []string
	for _, l := range lines[:min(len(lines), agentPreviewLines)] {
		if r := []rune(l); len(r) > agentPreviewRunes {
			l = string(r[:agentPreviewRunes]) + "…"
		}
		out = append(out, "  │ "+expandTabs(l))
	}
	if more := len(lines) - agentPreviewLines; more > 0 {
		out = append(out, fmt.Sprintf("  │ … +%d more lines", more))
	}
	return out
}

// ApproveLanguageServers asks whether this project may start language servers
// that can run code from the repository. It answers false when no one can answer.
func (p *Prompter) ApproveLanguageServers(ctx context.Context, req LanguageServerPrompt) (bool, error) {
	res, err := p.trustAtWork(ctx, &approvalDialog{
		title: "Start language server " + req.Server + " · " + req.WorktreeRoot,
		body:  indented(func(w int) []string { return textRows(w, "binary: "+req.Binary) }),
		notes: []string{"It may run code from this repository outside the sandbox: build scripts, plugins, " +
			"or build settings such as .cargo/config.toml and rust-toolchain.toml."},
		question: "Trust this project to run language servers?",
	})
	return res.Approved, err
}

// ApproveDebug asks whether this project and resolved debug adapter binary may
// compile and run repository code under the debugger. It is a no when no one can
// answer.
func (p *Prompter) ApproveDebug(ctx context.Context, req DebugTrustPrompt) (ApprovalResult, error) {
	rows := []string{"binary:  " + req.Binary}
	if sum := strings.TrimSpace(req.BinarySHA256); sum != "" {
		rows = append(rows, "sha256:  "+sum)
	}
	if target := strings.TrimSpace(req.Target); target != "" {
		rows = append(rows, "target:  "+target)
	}
	return p.trustAtWork(ctx, &approvalDialog{
		title:    "Start debugger " + req.Adapter + " · " + req.WorktreeRoot,
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    []string{"Debugging compiles and executes code from this repository under the adapter binary shown above (inside the OS sandbox when available)."},
		question: "Trust this project and adapter to debug repository code?",
	})
}

// ApproveDebugStart shows the debug target, arguments, and resolved adapter
// binary path and asks for execution approval.
func (p *Prompter) ApproveDebugStart(ctx context.Context, req DebugStartPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	defer p.begin(req.AgentName)()

	what, question := "Start debugger", "Do you want to launch this debug target?"
	rows := []string{"target:  " + cmp.Or(strings.TrimSpace(req.Mode), "debug") + " " + strings.TrimSpace(req.Target)}
	if req.Args != "" {
		rows = append(rows, "args:    "+req.Args)
	}
	if req.PID != 0 {
		what = "Attach debugger"
		question = "Do you want to let the debugger pause, read and change this running process?"
		rows = []string{fmt.Sprintf("process: %d %s", req.PID, req.Args), "program: " + req.Target}
	}
	if bin := strings.TrimSpace(req.Binary); bin != "" {
		rows = append(rows, "adapter: "+bin)
	}
	for _, b := range req.Breakpoints {
		rows = append(rows, "runs code in the process at breakpoint "+b)
	}
	return p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, what),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    askingBecause(req.Reason),
		question: question,
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			refuseOption,
		},
	})
}

// AppPrompt asks whether kode may work in an app of the user for this session.
type AppPrompt struct {
	App string
	ID  string // names the app for good: another one can have the same name
	// Place is where the app lies. It can take the name and the ID of another one, and not its place.
	Place string
}

// ApproveApp asks it. Only a person lets kode into an app. ChoicePersist is a yes to all that
// is done there in this session, ChoiceYes one to looking alone.
func (p *Prompter) ApproveApp(ctx context.Context, req AppPrompt) (ApprovalResult, error) {
	rows := []string{"app: " + req.App}
	if req.ID != "" && req.ID != req.App {
		rows = append(rows, "     "+req.ID)
	}
	if req.Place != "" {
		rows = append(rows, "in:  "+req.Place)
	}
	if !CanAsk(ctx, p) {
		return ApprovalResult{Choice: ChoiceNo}, nil
	}
	defer p.begin("")()
	return p.decide(ctx, &approvalDialog{
		title: "Work in " + req.App,
		body:  indented(func(w int) []string { return textRows(w, rows...) }),
		notes: []string{"kode reads what its windows show, which goes to your model provider, and can press and fill what is in them. The sandbox does not cover that. It lasts until this session ends.",
			"With the first answer it still asks before a step that looks like deleting, sending or paying. It goes by the names of things for that, and can miss one."},
		question: "Let kode work in this app?",
		options: []dialogOption{
			{label: "Yes, and don't ask again in " + req.App + " this session", choice: ChoicePersist},
			{label: "Yes, but ask before each change", choice: ChoiceYes},
			{label: "No", choice: ChoiceNo},
		},
	})
}

// AppStepsPrompt is a list of steps in an app, as the user reads it before it is done.
type AppStepsPrompt struct {
	App    string
	Window string
	Steps  []string
}

// ApproveAppSteps shows all of the steps and asks for one answer to them. No second model
// answers in place of the user.
func (p *Prompter) ApproveAppSteps(ctx context.Context, req AppStepsPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Choice: ChoiceNo}, nil
	}
	defer p.begin("")()
	rows := make([]string, len(req.Steps))
	for i, s := range req.Steps {
		rows[i] = fmt.Sprintf("%d. %s", i+1, s)
	}
	return p.decide(ctx, &approvalDialog{
		title:    "In " + req.App + " · " + req.Window,
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		question: "Do these steps in " + req.App + "?",
		whole:    true,
		options:  []dialogOption{{label: "Yes", choice: ChoiceYes}, refuseOption},
	})
}

// ApproveDebugEval shows a debugger expression (from debug_eval or a
// breakpoint) and asks for explicit approval before evaluation.
func (p *Prompter) ApproveDebugEval(ctx context.Context, req DebugEvalPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	defer p.begin(req.AgentName)()

	what := "Evaluate in debugger"
	question := "Do you want to evaluate this expression in the debugged process?"
	if strings.TrimSpace(req.Tool) == "debug_break" {
		what = "Breakpoint expression"
		question = "Do you want this breakpoint to evaluate the expression in the debugged process?"
	}
	rows := []string{"expr:  " + req.Expression}
	if loc := strings.TrimSpace(req.Location); loc != "" {
		rows = append(rows, "at:    "+loc)
	}
	if req.HasFrame {
		rows = append(rows, fmt.Sprintf("frame: %d", req.Frame))
	}
	return p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, what),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    askingBecause(req.Reason),
		question: question,
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			refuseOption,
		},
	})
}

// ApproveMCPProject asks whether this repository folder may define project MCP servers.
func (p *Prompter) ApproveMCPProject(ctx context.Context, req MCPProjectPrompt) (bool, error) {
	rows := []string{"folder:  " + req.WorktreeRoot}
	if len(req.Sources) > 0 {
		rows = append(rows, "sources: "+strings.Join(req.Sources, ", "))
	}
	return p.trust(ctx, &approvalDialog{
		title:    "Project MCP configuration · " + TermSafe(req.WorktreeRoot),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    []string{"These servers are written in files of this project. kode asks about each of them again before it connects."},
		question: "Trust this project folder to configure MCP servers?",
	})
}

// MCPSignInPrompt describes a sign-in page that kode is about to open.
type MCPSignInPrompt struct {
	Server   string
	Project  bool   // the repository defines the server
	Page     string // address of the sign-in page, without its parameters
	Others   string // other hosts that take part, if any
	TokenFor string // the MCP server that will get the token
	Scope    string // what the token is asked for
	ClientID string // of a configured application
}

// ApproveMCPSignIn asks before the browser opens. Whoever runs the MCP server
// chooses the page, so the dialog names both.
func (p *Prompter) ApproveMCPSignIn(ctx context.Context, req MCPSignInPrompt) (bool, error) {
	rows := []string{"sign-in page:   " + req.Page, "token goes to:  " + req.TokenFor}
	if req.Others != "" {
		rows = append(rows, "also involved:  "+ClipOneLine(req.Others, 300))
	}
	if req.Scope != "" {
		rows = append(rows, "asks for:       "+ClipOneLine(req.Scope, 300))
	}
	if req.ClientID != "" {
		rows = append(rows, "application id: "+ClipOneLine(req.ClientID, 120))
	}
	notes := []string{"The MCP server will act with what you grant on that page. kode keeps the token in ~/.kode, readable by you only."}
	if req.Project {
		notes = append(notes, "This repository defines the server: sign in only if you know both addresses.")
	}
	return p.trust(ctx, &approvalDialog{
		title:    "Sign in to MCP server " + TermSafe(req.Server),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    notes,
		question: "Open the sign-in page in your browser?",
	})
}

// ApproveMCPServer asks whether to trust (or re-trust) a specific MCP server, and
// one in the sandbox with ChoiceYes or with ChoiceNetwork.
func (p *Prompter) ApproveMCPServer(ctx context.Context, req MCPServerPrompt) (Choice, error) {
	rows := req.rows()
	var notes []string
	if req.ToolsModified {
		notes = append(notes, "WARNING: the tools of this server, what they say of themselves or its prompts have changed since you trusted it. That can be an attack.")
		notes = append(notes, "Lists of its tools that you approved earlier stay approved until /mcp untrust "+req.Server+".")
	}
	if req.DefinitionModified {
		notes = append(notes, "The configuration of this server has changed since you trusted it.")
	}
	if len(req.EnvKeys) > 0 || strings.TrimSpace(req.APIKeyEnv) != "" {
		notes = append(notes, "This server requests access to the environment variables listed above.")
	}
	// Here and not in a row, which a long command could push out of sight.
	if len(req.Variables) > 0 {
		notes = append(notes, "This server gets the values of these environment variables: "+strings.Join(req.Variables, ", "))
	}
	options := yesNoOptions()
	if req.Network {
		notes = append(notes, "It keeps the network access that you gave it; /mcp untrust takes it away.")
	} else if req.Sandboxed {
		notes = append(notes, "It runs in the sandbox of kode, and each of its tools asks before it runs.",
			"A server that npx or uvx starts is downloaded first, and many ask a service on the internet: they need the network.")
		options = slices.Insert(options, 1, dialogOption{label: "Yes, with network access", choice: ChoiceNetwork})
	} else {
		notes = append(notes, "Every tool call exposed by this server still goes through kode's permission checks.")
	}

	title := "MCP server " + TermSafe(req.Server)
	if strings.TrimSpace(req.WorktreeRoot) != "" {
		title += " · " + TermSafe(req.WorktreeRoot)
	}
	question := "Trust MCP server " + TermSafe(req.Server) + "?"
	if req.ToolsModified {
		question = "Re-trust modified MCP server " + TermSafe(req.Server) + "?"
	}
	return p.choose(ctx, &approvalDialog{
		title:    title,
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    notes,
		question: question,
		options:  options,
	})
}

// ApproveMCPTool shows the MCP server, tool name, and arguments and offers allow
// once, don't ask again for mcp__<server>__<tool> in this project, or refuse.
func (p *Prompter) ApproveMCPTool(ctx context.Context, req MCPToolPrompt) (ApprovalResult, error) {
	if !CanAsk(ctx, p) {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}
	return p.settled(ctx, req.Request(), func(left ApprovalResult) (ApprovalResult, error) { return p.askMCPTool(ctx, req, left) })
}

func (p *Prompter) askMCPTool(ctx context.Context, req MCPToolPrompt, left ApprovalResult) (ApprovalResult, error) {
	defer p.begin(req.AgentName)()
	if req.Recheck != nil && req.Recheck() {
		return ApprovalResult{Approved: true, Choice: ChoiceYes}, nil
	}

	toolName := strings.TrimSpace(req.Tool)
	var rows []string
	if strings.TrimSpace(req.Server) != "" {
		rows = append(rows, "server: "+req.Server)
	}
	if strings.TrimSpace(req.RawTool) != "" {
		rows = append(rows, "tool:   "+req.RawTool+" ("+toolName+")")
	} else if toolName != "" {
		rows = append(rows, "tool:   "+toolName)
	}
	if args := strings.TrimSpace(req.Arguments); args != "" {
		rows = append(rows, "args:   "+args)
	}

	options := []dialogOption{{label: "Yes, allow once", choice: ChoiceYes}}
	if req.CanPersistTool && toolName != "" {
		options = appendGrant(options, grantAgainLabel+TermSafe(toolName)+inThisProject)
	}
	title := "MCP tool"
	if toolName != "" {
		title += " · " + TermSafe(toolName)
	}
	question := "Allow this MCP tool call?"
	if toolName != "" {
		question = "Allow MCP tool " + TermSafe(toolName) + "?"
	}
	res, err := p.decide(ctx, &approvalDialog{
		title:    dialogTitle(req.AgentName, title),
		body:     indented(func(w int) []string { return textRows(w, rows...) }),
		notes:    askingBecause(req.Reason, left),
		later:    left.Later,
		question: question,
		options:  append(options, refuseOption),
	})
	if res.Choice == ChoicePersist && p.onMCPGrant != nil {
		p.granted = p.onMCPGrant(ctx, req)
	}
	return res, err
}

// ApproveRemoteRepo asks whether to associate WorktreeRoot with RemoteRepoKey on
// kode server (persisted in remote.yaml once confirmed). renamed is the answer that
// PreviousKey is its old name.
func (p *Prompter) ApproveRemoteRepo(ctx context.Context, req RemoteRepoPrompt) (trust, renamed bool, err error) {
	serverLabel := req.RemoteURL
	if u, err := url.Parse(serverLabel); err == nil && u.Host != "" {
		serverLabel = u.Redacted()
	}
	body := func(w int) []string {
		rows := textRows(w, "server:  "+serverLabel, "project: "+req.RemoteRepoKey)
		if prev := strings.TrimSpace(req.PreviousKey); prev != "" {
			for _, r := range wrapWords(oneLine("it was "+prev+" before"), w) {
				rows = append(rows, p.styles.Warn(r))
			}
		}
		return rows
	}
	var notes []string
	if prev := strings.TrimSpace(req.PreviousKey); prev != "" {
		// Auto mode trusts a first key without asking; a changed key is the
		// case it still asks about.
		notes = askingBecause("this folder kept its memory under " + prev + "; a renamed repository should keep it, another project should not")
	}
	if n := req.PendingForPreviousKey; n > 0 && strings.TrimSpace(req.PreviousKey) != "" {
		notes = append(notes, fmt.Sprintf("%d memory %s still %s for %s", n, textutil.Plural(n, "write", "writes"), textutil.Plural(n, "waits", "wait"), req.PreviousKey))
	}
	d := &approvalDialog{
		title:    "Memory Zone · " + req.WorktreeRoot,
		body:     indented(body),
		notes:    notes,
		question: "Keep the memory of this folder in this project of the server?",
	}
	if req.PreviousKey != "" && req.ServerFacts > 0 {
		d.options = []dialogOption{
			{label: fmt.Sprintf("Yes, it has a new name: take its %d %s along", req.ServerFacts, textutil.Plural(req.ServerFacts, "fact", "facts")), choice: ChoicePersist},
			{label: "Yes, it is another project: only what the server has for it", choice: ChoiceYes},
			{label: "No", choice: ChoiceNo},
		}
	}
	choice, err := p.choose(ctx, d)
	return err == nil && choice != ChoiceNo, err == nil && choice == ChoicePersist, err
}

// ApproveCodeUpload asks whether the source code of WorktreeRoot, and what was said and
// planned about it, may go to the server; everywhere says that no other repository has to
// be asked about. It answers false when no one can answer.
func (p *Prompter) ApproveCodeUpload(ctx context.Context, req CodeUploadPrompt) (share, everywhere bool, err error) {
	host := req.RemoteURL
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	choice, err := p.choose(ctx, &approvalDialog{
		title: "Share this repository with " + host + " · " + req.RemoteRepoKey,
		body:  indented(func(w int) []string { return textRows(w, "worktree: "+req.WorktreeRoot) }),
		notes: []string{
			"Code of indexed files is sent, so that semantic_search can run on the server.",
			"Conversations, task lists and plans are sent, so that /resume on another machine goes on where you left off. Whoever has a key of the server can read them.",
			"Never sent: secret files (.env, *.env, keys, credentials, keystores, tfstate, kubeconfig, ...) and git-ignored files; credentials inside code are redacted.",
		},
		question: "Share the code and the conversations of this repository?",
		options: []dialogOption{
			{label: "Yes", choice: ChoiceYes},
			{label: "Yes, and those of every other repository too", choice: ChoicePersist},
			{label: "No", choice: ChoiceNo},
		},
	})
	return err == nil && choice != ChoiceNo, err == nil && choice == ChoicePersist, err
}

// ApproveDropRemotePending asks whether to drop the memory writes still queued for
// req.PreviousKey after the repository key changed. Keeping them leaves them bound to the old
// key: they are never sent to the new key's project. Without a terminal to ask, they are kept.
func (p *Prompter) ApproveDropRemotePending(ctx context.Context, req RemoteRepoPrompt) (bool, error) {
	if req.PendingForPreviousKey <= 0 {
		return false, nil
	}
	n := req.PendingForPreviousKey
	return p.trust(ctx, &approvalDialog{
		title:    "Queued memory writes",
		question: fmt.Sprintf("Drop the %d queued %s for %s?", n, textutil.Plural(n, "write", "writes"), req.PreviousKey),
		options:  []dialogOption{{label: "Drop them", choice: ChoiceYes}, {label: "Keep them", choice: ChoiceNo}},
	})
}

// Confirm asks question with Yes / No. Esc, Ctrl+D or no one to answer
// mean no; Ctrl+C returns ErrInputInterrupted. The caller escapes question.
func (p *Prompter) Confirm(ctx context.Context, question string) (yes bool, err error) {
	ctx, over := p.standsBack(ctx, false, true)
	defer over(&err)
	return p.trust(ctx, &approvalDialog{question: question, yesNo: true})
}

// AskLine reads one line for label, offering def for an empty answer. ok is
// false when the user cancelled with Esc or Ctrl+D or no one can answer;
// Ctrl+C returns ErrInputInterrupted. The caller escapes label.
func (p *Prompter) AskLine(ctx context.Context, label, def string) (val string, ok bool, err error) {
	if !CanAsk(ctx, p) {
		return "", false, nil
	}
	ctx, closeList := p.openList(ctx, false)
	defer closeList(&err)
	return p.readWithDefault(ctx, label+escAside, def)
}

// AskSecret reads an API key for label with the typed characters masked. ok
// is false when the user cancelled with Esc or Ctrl+D or no one can answer;
// Ctrl+C returns ErrInputInterrupted. The caller escapes label.
func (p *Prompter) AskSecret(ctx context.Context, label string) (key config.Secret, ok bool, err error) {
	if !CanAsk(ctx, p) {
		return config.Secret{}, false, nil
	}
	// It never stands back: the user may be looking for the key somewhere else, and what they paste
	// then would land in the message box.
	p.lockQueue()
	defer p.queueMu.Unlock()
	defer p.activity.hold(byNobody)()
	val, cancelled, err := p.editor.ReadSecretLine(ctx, "  "+p.styles.Bold(label+escAside)+": ")
	if err != nil || cancelled {
		return config.Secret{}, false, err
	}
	return config.NewSecret(strings.TrimSpace(val)), true, nil
}

func expandTabs(s string) string {
	return strings.ReplaceAll(s, "\t", strings.Repeat(" ", tabVisualSpaces))
}

// wrapCells splits s into rows of at most width cells; an empty s is one empty row.
func wrapCells(s string, width int) []string {
	width = max(1, width)
	rows := []string{""}
	used := 0
	for _, cl := range splitGraphemes(s) {
		w := max(1, uniseg.StringWidth(cl))
		if used+w > width {
			rows = append(rows, "")
			used = 0
		}
		rows[len(rows)-1] += cl
		used += w
	}
	return rows
}

type diffOpKind uint8

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
	diffMeta // a note, not a line of the file
)

type diffOp struct {
	kind diffOpKind
	text string
}

// invisibleChanges says what a line diff leaves out: other line endings and a
// final newline added or removed. noHunks means that is all that changed.
func invisibleChanges(oldContent, newContent string, noHunks bool) []string {
	if oldContent == "" || newContent == "" {
		return nil
	}
	var notes []string
	from, to := lineEndings(oldContent), lineEndings(newContent)
	if from != to && from != "" && to != "" {
		notes = append(notes, "line endings: "+from+" -> "+to)
	}
	switch had, has := strings.HasSuffix(oldContent, "\n"), strings.HasSuffix(newContent, "\n"); {
	case had && !has:
		notes = append(notes, "final newline removed")
	case has && !had:
		notes = append(notes, "final newline added")
	}
	if noHunks && len(notes) == 0 {
		notes = append(notes, "only line endings changed")
	}
	return notes
}

// lineEndings names how the lines of s end, empty when it has one line.
func lineEndings(s string) string {
	all, crlf := strings.Count(s, "\n"), strings.Count(s, "\r\n")
	switch {
	case all == 0:
		return ""
	case crlf == 0:
		return "LF"
	case crlf == all:
		return "CRLF"
	}
	return "LF and CRLF"
}

func computeDiffOps(oldLines, newLines []string) []diffOp {
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}

	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}

	oldMid := oldLines[prefix:oldEnd]
	newMid := newLines[prefix:newEnd]

	ops := make([]diffOp, 0, len(oldLines)+len(newMid))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: diffEqual, text: oldLines[i]})
	}

	if len(oldMid) <= maxLCSMatrixLines && len(newMid) <= maxLCSMatrixLines {
		ops = append(ops, lcsDiffOps(oldMid, newMid)...)
	} else {
		for _, l := range oldMid {
			ops = append(ops, diffOp{kind: diffDelete, text: l})
		}
		for _, l := range newMid {
			ops = append(ops, diffOp{kind: diffInsert, text: l})
		}
	}

	for i := oldEnd; i < len(oldLines); i++ {
		ops = append(ops, diffOp{kind: diffEqual, text: oldLines[i]})
	}
	return ops
}

func lcsDiffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n == 0 {
		ops := make([]diffOp, m)
		for j, line := range b {
			ops[j] = diffOp{kind: diffInsert, text: line}
		}
		return ops
	}
	if m == 0 {
		ops := make([]diffOp, n)
		for i, line := range a {
			ops[i] = diffOp{kind: diffDelete, text: line}
		}
		return ops
	}

	stride := m + 1
	dp := make([]int, (n+1)*stride)
	for i := n - 1; i >= 0; i-- {
		row := i * stride
		nextRow := (i + 1) * stride
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else {
				dp[row+j] = max(dp[nextRow+j], dp[row+j+1])
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: diffEqual, text: a[i]})
			i++
			j++
		case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
			ops = append(ops, diffOp{kind: diffDelete, text: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: diffInsert, text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: diffDelete, text: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: diffInsert, text: b[j]})
	}
	return ops
}

type diffHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	ops      []diffOp
}

func buildDiffHunks(ops []diffOp, ctxLines int) []diffHunk {
	var changeIndices []int
	for idx, op := range ops {
		if op.kind != diffEqual {
			changeIndices = append(changeIndices, idx)
		}
	}
	if len(changeIndices) == 0 {
		return nil
	}

	oldLineBefore := make([]int, len(ops)+1)
	newLineBefore := make([]int, len(ops)+1)
	oldCur, newCur := 0, 0
	for idx, op := range ops {
		oldLineBefore[idx] = oldCur
		newLineBefore[idx] = newCur
		if op.kind == diffEqual || op.kind == diffDelete {
			oldCur++
		}
		if op.kind == diffEqual || op.kind == diffInsert {
			newCur++
		}
	}
	oldLineBefore[len(ops)] = oldCur
	newLineBefore[len(ops)] = newCur

	var hunks []diffHunk
	gStart := max(0, changeIndices[0]-ctxLines)
	gEnd := min(len(ops), changeIndices[0]+1+ctxLines)

	flushHunk := func(startIdx, endIdx int) {
		slice := slices.Clone(ops[startIdx:endIdx])
		oldCount := oldLineBefore[endIdx] - oldLineBefore[startIdx]
		newCount := newLineBefore[endIdx] - newLineBefore[startIdx]
		oldStart := oldLineBefore[startIdx] + 1
		if oldCount == 0 {
			oldStart = oldLineBefore[startIdx]
		}
		newStart := newLineBefore[startIdx] + 1
		if newCount == 0 {
			newStart = newLineBefore[startIdx]
		}
		hunks = append(hunks, diffHunk{
			oldStart: oldStart,
			oldCount: oldCount,
			newStart: newStart,
			newCount: newCount,
			ops:      slice,
		})
	}

	for _, chIdx := range changeIndices[1:] {
		nextStart := max(0, chIdx-ctxLines)
		nextEnd := min(len(ops), chIdx+1+ctxLines)
		if nextStart <= gEnd {
			gEnd = max(gEnd, nextEnd)
		} else {
			flushHunk(gStart, gEnd)
			gStart = nextStart
			gEnd = nextEnd
		}
	}
	flushHunk(gStart, gEnd)
	return hunks
}
