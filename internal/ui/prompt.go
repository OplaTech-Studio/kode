package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/rivo/uniseg"
)

const (
	diffContextLines     = 3
	maxLCSMatrixLines    = 800
	maxRenderedDiffLines = 160
)

// Choice identifies the single-key decision selected by the user at an approval prompt.
type Choice uint8

const (
	ChoiceNo Choice = iota
	ChoiceYes
	ChoiceAutoEdit
	ChoicePersist

	choiceView Choice = 0xff // [v]iew: show everything, then ask again
)

// ApprovalResult captures the user's approval decision and optional directional feedback.
type ApprovalResult struct {
	Approved bool
	Choice   Choice
	Feedback string
}

// EditPrompt describes a pending edit_file or write_file operation requiring user review.
type EditPrompt struct {
	AgentName  string
	IsSubagent bool
	// NoAutoEdit hides "[a]ccept edits this session": the write must be approved every time, as a
	// MEMORY.md pin is (it becomes the system prompt of every later session).
	NoAutoEdit bool
	Operation  string
	Path       string
	OldContent string
	NewContent string
}

// ShellPrompt describes a pending shell command requiring user review.
type ShellPrompt struct {
	AgentName        string
	IsSubagent       bool
	Command          string
	Reason           string
	PersistPrefixes  []string
	CanPersistPrefix bool
}

// ExternalReadPrompt describes a request to read a directory outside the active worktree.
type ExternalReadPrompt struct {
	AgentName  string
	TargetPath string
	Directory  string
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

// LanguageServerPrompt describes the first start of a language server that can
// run code from the repository, asking whether this project is trusted for them.
type LanguageServerPrompt struct {
	Server       string
	Binary       string
	WorktreeRoot string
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
	// stops and its status lines wait while a prompt is open.
	Activity *Activity
}

// Prompter serializes permission prompts across concurrent agents onto a single
// inline terminal stream, rendering TermSafe diffs/commands and reading 1-key
// responses from the shared Editor input reader.
type Prompter struct {
	editor         *Editor
	out            io.Writer
	styles         Styles
	nonInteractive bool
	activity       *Activity
	queueMu        sync.Mutex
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
	return &Prompter{
		editor:         ed,
		out:            out,
		styles:         styles,
		nonInteractive: opts.NonInteractive,
		activity:       opts.Activity,
	}
}

// CanAnswer reports whether a person at a terminal can answer approval prompts.
func (p *Prompter) CanAnswer() bool {
	return p != nil && !p.nonInteractive && p.editor != nil && p.editor.tty.IsTerminal()
}

// ApproveEdit renders a unified diff and asks [y]es / [a]ccept edits this session / [n]o
// (hiding [a] for sub-agents). A diff cut at maxRenderedDiffLines adds [v]iew,
// which pages through the whole diff. Choosing [n] or Esc prompts for optional
// 1-line feedback; Ctrl+C rejects and returns ErrInputInterrupted.
func (p *Prompter) ApproveEdit(ctx context.Context, req EditPrompt) (ApprovalResult, error) {
	if !p.CanAnswer() {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	op := strings.TrimSpace(req.Operation)
	if op == "" {
		op = "edit_file"
	}
	header := p.styles.Bold(fmt.Sprintf("  %s%s %s", formatAgentTag(req.AgentName), op, req.Path)) + "\n"
	lines, hidden := diffLines(req.Path, req.OldContent, req.NewContent, maxRenderedDiffLines)
	p.show(header + indentLines(renderDiff(lines, hidden, p.styles), "  ") + "\n")

	allowed := map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}
	options := []string{"[y]es"}
	if !req.IsSubagent && !req.NoAutoEdit {
		allowed['a'] = ChoiceAutoEdit
		options = append(options, "[a]ccept edits this session")
	}
	if hidden > 0 {
		allowed['v'] = choiceView
		options = append(options, "[v]iew full diff")
	}
	options = append(options, "[n]o")

	// The header above names the file; the question does not repeat it.
	question := p.question(editQuestion(op) + " " + strings.Join(options, " / ") + ":")
	return p.decide(ctx, question, allowed, func() error {
		all, _ := diffLines(req.Path, req.OldContent, req.NewContent, -1)
		if err := p.page(ctx, p.diffRows(all)); err != nil {
			return err
		}
		p.show(header)
		return nil
	})
}

// editQuestion asks for an edit_file or write_file operation, or a MEMORY.md pin.
func editQuestion(op string) string {
	switch op {
	case "write_file":
		return "write this file?"
	case "pin to":
		return "pin this line?"
	}
	return "apply this edit?"
}

// show prints what an approval asks about. In fullscreen the view jumps to
// the bottom first and the block counts as a new message, so the command or
// diff is on screen with its question.
func (p *Prompter) show(block string) {
	p.editor.screen.jumpToBottom()
	markBlock(p.out, false)
	_, _ = io.WriteString(p.out, block)
}

// question lays out an approval question in bold, wrapped at word boundaries
// within the terminal width with every row indented two columns; the key the
// user presses is echoed after it.
func (p *Prompter) question(text string) string {
	rows := wrapWords(text, p.cols()-1-2)
	for i, r := range rows {
		rows[i] = "  " + p.styles.Bold(r)
	}
	return strings.Join(rows, "\r\n") + " "
}

// ApproveShell shows the command in a frame and asks [y]es / [p]ersist / [n]o
// (hiding [p] when the command uses substitution/redirection or originates
// from a sub-agent). Every line is prefixed and newlines are marked; blank runs
// and long commands collapse around their first and last lines, which always
// stay next to the question, and [v]iew pages through the whole command.
func (p *Prompter) ApproveShell(ctx context.Context, req ShellPrompt) (ApprovalResult, error) {
	if !p.CanAnswer() {
		return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	lines := strings.Split(req.Command, "\n")
	cols := p.cols()
	frame, hidden := commandFrame(lines, cols, p.styles)
	var block strings.Builder
	head := "  " + formatAgentTag(req.AgentName) + "bash"
	if len(lines) > 1 {
		head += " · " + countLines(len(lines))
	}
	block.WriteString(p.styles.Bold(head))
	block.WriteByte('\n')
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		block.WriteString("  " + p.styles.Dim("reason: "+reason))
		block.WriteByte('\n')
	}
	block.WriteString(frame)
	show := func() { p.show(block.String()) }
	show()

	allowed := map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}
	options := []string{"[y]es"}
	if req.CanPersistPrefix && !req.IsSubagent && len(req.PersistPrefixes) > 0 {
		allowed['p'] = ChoicePersist
		options = append(options, fmt.Sprintf("[p]ersist (%s)", strings.Join(req.PersistPrefixes, ", ")))
	}
	if hidden {
		allowed['v'] = choiceView
		options = append(options, "[v]iew")
	}
	options = append(options, "[n]o")

	what := "run command?"
	if len(lines) > 1 {
		what = fmt.Sprintf("run this %d-line command?", len(lines))
	}
	question := p.question(what + " " + strings.Join(options, " / ") + ":")
	return p.decide(ctx, question, allowed, func() error {
		if err := p.page(ctx, fullCommandRows(lines, cols, p.styles)); err != nil {
			return err
		}
		show()
		return nil
	})
}

// decide asks question until the answer is not [v]iew, running view for each
// [v]. A rejection asks for optional feedback.
func (p *Prompter) decide(ctx context.Context, question string, allowed map[byte]Choice, view func() error) (ApprovalResult, error) {
	for {
		choice, err := p.editor.readSingleKeyChoice(ctx, question, allowed, true)
		if err == nil && choice == choiceView {
			err = view()
			if err == nil {
				continue
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return ApprovalResult{Approved: false, Choice: ChoiceNo}, nil
			}
			return ApprovalResult{Approved: false, Choice: ChoiceNo}, err
		}
		if choice != ChoiceNo {
			return ApprovalResult{Approved: true, Choice: choice}, nil
		}
		feedback, fbErr := p.readOptionalFeedbackLocked(ctx)
		if fbErr != nil {
			return ApprovalResult{Approved: false, Choice: ChoiceNo}, fbErr
		}
		return ApprovalResult{Approved: false, Choice: ChoiceNo, Feedback: feedback}, nil
	}
}

// ApproveExternalRead asks whether a file outside the workspace may be read:
// [f]ile reads just this file once, [d]irectory grants the directory read-only
// for the session, [n]o refuses. The narrower [f] is listed first.
func (p *Prompter) ApproveExternalRead(ctx context.Context, req ExternalReadPrompt) (ReadScope, error) {
	if !p.CanAnswer() {
		return ReadDenied, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	var block strings.Builder
	block.WriteString(p.styles.Bold(fmt.Sprintf("  %sread external path: %s", formatAgentTag(req.AgentName), req.TargetPath)))
	block.WriteByte('\n')
	block.WriteString("  " + p.styles.Dim("[d] grants read-only access to "+req.Directory+" for this session"))
	block.WriteByte('\n')
	p.show(block.String())

	question := p.question("allow external read? [f]ile only / [d]irectory / [n]o:")
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'f': ChoiceYes,
		'd': ChoicePersist,
		'n': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return ReadDenied, nil
		}
		return ReadDenied, err
	}
	switch choice {
	case ChoiceYes:
		return ReadFileOnly, nil
	case ChoicePersist:
		return ReadDirectory, nil
	}
	return ReadDenied, nil
}

// ApproveProjectHooks displays all post-edit hooks from project .kode.yaml and asks for trust.
func (p *Prompter) ApproveProjectHooks(ctx context.Context, req ProjectHooksPrompt) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	var block strings.Builder
	block.WriteString(p.styles.Bold("  project .kode.yaml defines post-edit hooks in " + req.WorktreeRoot))
	block.WriteByte('\n')
	for _, h := range req.Hooks {
		block.WriteString("    " + p.styles.Plain(h))
		block.WriteByte('\n')
	}
	p.show(block.String())

	question := p.question("trust and run these project hooks (sandboxed)? [y]es / [n]o:")
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return choice == ChoiceYes, nil
}

// ApproveLanguageServers asks whether this project may start language servers
// that can run code from the repository. It answers false when no one can answer.
func (p *Prompter) ApproveLanguageServers(ctx context.Context, req LanguageServerPrompt) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	var block strings.Builder
	block.WriteString(p.styles.Bold("  start language server " + TermSafe(req.Server) + " in " + TermSafe(req.WorktreeRoot)))
	block.WriteByte('\n')
	block.WriteString("    binary: " + p.styles.Plain(TermSafe(req.Binary)))
	block.WriteByte('\n')
	block.WriteString("    " + p.styles.Dim("it may run code from this repository outside the sandbox: build scripts, plugins, or build settings such as .cargo/config.toml and rust-toolchain.toml"))
	block.WriteByte('\n')
	p.show(block.String())

	question := p.question("trust this project to run language servers? [y]es / [n]o:")
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return choice == ChoiceYes, nil
}

// ApproveRemoteRepo asks whether to associate WorktreeRoot with RemoteRepoKey on
// kode server (persisted in remote.yaml once confirmed).
func (p *Prompter) ApproveRemoteRepo(ctx context.Context, req RemoteRepoPrompt) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	serverLabel := req.RemoteURL
	if u, err := url.Parse(serverLabel); err == nil && u.Host != "" {
		serverLabel = u.Redacted()
	}
	var block strings.Builder
	block.WriteString(p.styles.Bold("  remote memory sync for " + TermSafe(req.WorktreeRoot)))
	block.WriteByte('\n')
	block.WriteString("    server:          " + p.styles.Plain(TermSafe(serverLabel)))
	block.WriteByte('\n')
	block.WriteString("    remote_repo_key: " + p.styles.Plain(TermSafe(req.RemoteRepoKey)))
	block.WriteByte('\n')
	if strings.TrimSpace(req.PreviousKey) != "" {
		block.WriteString("    " + p.styles.Warn("repository key changed from "+TermSafe(req.PreviousKey)))
		block.WriteByte('\n')
		if n := req.PendingForPreviousKey; n > 0 {
			block.WriteString("    " + p.styles.Dim(fmt.Sprintf("%d queued memory %s belong to %s and will not be sent to the new key",
				n, plural(n, "write", "writes"), TermSafe(req.PreviousKey))))
			block.WriteByte('\n')
		}
	}
	p.show(block.String())

	question := p.question("trust and sync memory with this remote_repo_key? [y]es / [n]o:")
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return choice == ChoiceYes, nil
}

// ApproveCodeUpload asks whether the source code of WorktreeRoot may be uploaded
// to the server for remote semantic_search. It answers false when no one can answer.
func (p *Prompter) ApproveCodeUpload(ctx context.Context, req CodeUploadPrompt) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	host := req.RemoteURL
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	var block strings.Builder
	block.WriteString(p.styles.Bold("  upload source code to " + TermSafe(host) + " for " + TermSafe(req.RemoteRepoKey)))
	block.WriteByte('\n')
	block.WriteString("    worktree: " + p.styles.Plain(TermSafe(req.WorktreeRoot)))
	block.WriteByte('\n')
	block.WriteString("    " + p.styles.Dim("code chunks of indexed files are sent so semantic_search can run on the server"))
	block.WriteByte('\n')
	block.WriteString("    " + p.styles.Dim("never sent: secret files (.env*, keys, credentials, keystores, tfstate, kubeconfig, ...) and git-ignored files; credentials inside code are redacted"))
	block.WriteByte('\n')
	p.show(block.String())

	question := p.question("upload this repository's source code? [y]es / [n]o:")
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return choice == ChoiceYes, nil
}

// ApproveDropRemotePending asks whether to drop the memory writes still queued for
// req.PreviousKey after the repository key changed. Keeping them leaves them bound to the old
// key: they are never sent to the new key's project. Without a terminal to ask, they are kept.
func (p *Prompter) ApproveDropRemotePending(ctx context.Context, req RemoteRepoPrompt) (bool, error) {
	if !p.CanAnswer() || req.PendingForPreviousKey <= 0 {
		return false, nil
	}

	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	n := req.PendingForPreviousKey
	question := p.question(fmt.Sprintf("[d]rop / [k]eep the %d queued %s for %s?",
		n, plural(n, "write", "writes"), TermSafe(req.PreviousKey)))
	choice, err := p.editor.readSingleKeyChoice(ctx, question, map[byte]Choice{
		'd': ChoiceYes,
		'k': ChoiceNo,
	}, true)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return choice == ChoiceYes, nil
}

// Confirm asks question with [y]es / [n]o. Esc, Ctrl+D or no one to answer
// mean no; Ctrl+C returns ErrInputInterrupted. The caller escapes question.
func (p *Prompter) Confirm(ctx context.Context, question string) (bool, error) {
	if !p.CanAnswer() {
		return false, nil
	}
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()

	choice, err := p.editor.readSingleKeyChoice(ctx, p.question(question+" [y]es / [n]o:"), map[byte]Choice{
		'y': ChoiceYes,
		'n': ChoiceNo,
	}, true)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	return err == nil && choice == ChoiceYes, err
}

// AskLine reads one line for label, offering def for an empty answer. ok is
// false when the user cancelled with Esc or Ctrl+D or no one can answer;
// Ctrl+C returns ErrInputInterrupted. The caller escapes label.
func (p *Prompter) AskLine(ctx context.Context, label, def string) (val string, ok bool, err error) {
	if !p.CanAnswer() {
		return "", false, nil
	}
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	defer p.activity.hold()()
	return p.readWithDefault(ctx, label, def)
}

func (p *Prompter) readOptionalFeedbackLocked(ctx context.Context) (string, error) {
	prompt := "  " + p.styles.Dim("feedback (optional, enter to skip): ")
	line, err := p.editor.readTransientLine(ctx, prompt)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (p *Prompter) cols() int {
	cols, _, _ := p.editor.tty.Size()
	if cols < 20 {
		return defaultTermWidth
	}
	return cols
}

// page prints rows a screen at a time; space or Enter shows the next screen,
// q or Esc stops. Rows must already fit the terminal width.
func (p *Prompter) page(ctx context.Context, rows []string) error {
	_, height, _ := p.editor.tty.Size()
	per := max(5, height-2)
	for start := 0; start < len(rows); start += per {
		end := min(len(rows), start+per)
		_, _ = io.WriteString(p.out, strings.Join(rows[start:end], "\n")+"\n")
		if end == len(rows) {
			return nil
		}
		prompt := "  " + p.styles.Dim(fmt.Sprintf("-- rows %d-%d of %d · [space] more / [q] back --", start+1, end, len(rows))) + " "
		choice, err := p.editor.readSingleKeyChoice(ctx, prompt, map[byte]Choice{
			' ': ChoiceYes, '\r': ChoiceYes, '\n': ChoiceYes, 'q': ChoiceNo, 0x1b: ChoiceNo,
		}, false)
		if err != nil {
			return err
		}
		if choice == ChoiceNo {
			return nil
		}
	}
	return nil
}

// diffRows wraps every diff line to the terminal width for the pager.
func (p *Prompter) diffRows(lines []diffOp) []string {
	width := p.cols() - 3
	var rows []string
	for _, l := range lines {
		for _, seg := range wrapCells(TermSafe(l.text), width) {
			rows = append(rows, "  "+styleDiffLine(diffOp{kind: l.kind, text: seg}, p.styles))
		}
	}
	return rows
}

const (
	frameMaxItems   = 20 // longer commands collapse to their first and last frameEdgeItems
	frameEdgeItems  = 8
	frameBlankRun   = 3 // this many blank lines in a row collapse to one marker
	framePrefixCols = 4 // "  │ "
)

// frameItem is one row of a command frame: a line, or a marker standing for hidden lines.
type frameItem struct {
	text   string
	hidden int
	blank  bool
}

// commandFrame renders lines as framed rows that fit cols and reports whether
// anything was collapsed or cut, which is when [v]iew is worth offering.
func commandFrame(lines []string, cols int, styles Styles) (string, bool) {
	var items []frameItem
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j-i >= frameBlankRun {
			items = append(items, frameItem{hidden: j - i, blank: true})
			i = j
			continue
		}
		items = append(items, frameItem{text: lines[i]})
		i++
	}
	hidden := len(items) < len(lines)
	if len(items) > frameMaxItems {
		n := 0
		for _, it := range items[frameEdgeItems : len(items)-frameEdgeItems] {
			n += max(1, it.hidden)
		}
		items = slices.Concat(items[:frameEdgeItems], []frameItem{{hidden: n}}, items[len(items)-frameEdgeItems:])
		hidden = true
	}

	width := cols - framePrefixCols - 2 // room for the newline mark and a spare column
	bar := styles.Dim("│ ")
	var b strings.Builder
	for i, it := range items {
		b.WriteString("  " + bar)
		switch {
		case it.blank:
			b.WriteString(styles.Dim(fmt.Sprintf("… %d blank lines …", it.hidden)))
		case it.hidden > 0:
			b.WriteString(styles.Dim(fmt.Sprintf("… %d lines hidden …", it.hidden)))
		default:
			head, tail, cut := elideMiddle(TermSafe(expandTabs(it.text)), width)
			b.WriteString(styles.Plain(head))
			if cut > 0 {
				b.WriteString(styles.Dim(fmt.Sprintf(" …%d chars… ", cut)))
				b.WriteString(styles.Plain(tail))
				hidden = true
			}
		}
		if i < len(items)-1 && !it.blank && it.hidden == 0 {
			b.WriteString(styles.Dim("⏎"))
		}
		b.WriteByte('\n')
	}
	return b.String(), hidden
}

// fullCommandRows renders every line of the command, wrapped to cols, for the pager.
func fullCommandRows(lines []string, cols int, styles Styles) []string {
	width := cols - framePrefixCols - 2
	var rows []string
	for i, line := range lines {
		segs := wrapCells(TermSafe(expandTabs(line)), width)
		for j, seg := range segs {
			bar := "│ "
			if j > 0 {
				bar = "┆ "
			}
			row := "  " + styles.Dim(bar) + styles.Plain(seg)
			if j == len(segs)-1 && i < len(lines)-1 {
				row += styles.Dim("⏎")
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func countLines(n int) string {
	if n == 1 {
		return "1 line"
	}
	return fmt.Sprintf("%d lines", n)
}

func expandTabs(s string) string {
	return strings.ReplaceAll(s, "\t", strings.Repeat(" ", tabVisualSpaces))
}

// elideMiddle fits s into maxCols cells by cutting its middle, so both the
// start and the end of a long line stay visible. It returns the kept head and
// tail and how many cells were cut (0 when s fits).
func elideMiddle(s string, maxCols int) (head, tail string, cut int) {
	total := uniseg.StringWidth(s)
	if total <= maxCols {
		return s, "", 0
	}
	keep := max(2, maxCols-18) // the marker " …N chars… " takes up to 18 cells
	head = truncateCells(s, keep/2)
	tail = lastCells(s, keep-keep/2)
	return head, tail, total - uniseg.StringWidth(head) - uniseg.StringWidth(tail)
}

// lastCells returns the longest suffix of s that fits in maxCols cells.
func lastCells(s string, maxCols int) string {
	clusters := splitGraphemes(s)
	used, i := 0, len(clusters)
	for i > 0 {
		w := max(1, uniseg.StringWidth(clusters[i-1]))
		if used+w > maxCols {
			break
		}
		used += w
		i--
	}
	return strings.Join(clusters[i:], "")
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

func formatAgentTag(agentName string) string {
	name := strings.TrimSpace(agentName)
	if name == "" || name == "main" {
		return ""
	}
	return "[agent: " + name + "] "
}

func indentLines(s, prefix string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

type diffOpKind uint8

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
	diffMeta // file and hunk headers
)

type diffOp struct {
	kind diffOpKind
	text string
}

// UnifiedDiff renders a sanitized unified diff (with +/- ANSI styling when
// enabled), cut after maxRenderedDiffLines body lines.
func UnifiedDiff(relPath, oldContent, newContent string, styles Styles) string {
	lines, hidden := diffLines(relPath, oldContent, newContent, maxRenderedDiffLines)
	return renderDiff(lines, hidden, styles)
}

// diffLines returns the diff as unstyled lines (headers carry diffMeta) with
// at most limit body lines, and how many body lines were left out. A negative
// limit keeps every line.
func diffLines(relPath, oldContent, newContent string, limit int) ([]diffOp, int) {
	if oldContent == newContent {
		return []diffOp{{kind: diffMeta, text: "(no content changes)"}}, 0
	}

	oldLines := splitDiffLines(oldContent)
	newLines := splitDiffLines(newContent)

	var out []diffOp
	if len(oldLines) == 0 && oldContent == "" {
		out = append(out, diffOp{kind: diffMeta, text: "--- /dev/null"})
	} else {
		out = append(out, diffOp{kind: diffMeta, text: "--- a/" + relPath})
	}
	out = append(out, diffOp{kind: diffMeta, text: "+++ b/" + relPath})

	ops := computeDiffOps(oldLines, newLines)
	hunks := buildDiffHunks(ops, diffContextLines)

	renderedBody := 0
	truncated := 0
	for _, h := range hunks {
		out = append(out, diffOp{kind: diffMeta, text: fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.oldStart, h.oldCount, h.newStart, h.newCount)})
		for _, op := range h.ops {
			if limit >= 0 && renderedBody >= limit {
				truncated++
				continue
			}
			renderedBody++
			prefix := " "
			switch op.kind {
			case diffDelete:
				prefix = "-"
			case diffInsert:
				prefix = "+"
			}
			out = append(out, diffOp{kind: op.kind, text: prefix + op.text})
		}
	}
	return out, truncated
}

func renderDiff(lines []diffOp, hidden int, styles Styles) string {
	out := make([]string, 0, len(lines)+1)
	for _, l := range lines {
		out = append(out, styleDiffLine(l, styles))
	}
	if hidden > 0 {
		out = append(out, styles.Dim(fmt.Sprintf("... (%d more diff lines)", hidden)))
	}
	return strings.Join(out, "\n")
}

func styleDiffLine(l diffOp, styles Styles) string {
	switch l.kind {
	case diffMeta:
		return styles.Dim(l.text)
	case diffDelete:
		return styles.DiffDel(l.text)
	case diffInsert:
		return styles.DiffAdd(l.text)
	}
	return styles.Plain(l.text)
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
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
