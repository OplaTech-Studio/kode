package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	maxInputBytes    = 1 << 20 // 1 MiB cap against runaway pastes
	maxMenuVisible   = 8
	defaultTermWidth = 80
	tabVisualSpaces  = 4
	pasteStartSeq    = "\x1b[200~"
	pasteEndSeq      = "\x1b[201~"
	enablePasteANSI  = "\x1b[?2004h"
	disablePasteANSI = "\x1b[?2004l"
	// Ask the terminal to report modified keys, so Shift+Enter differs from
	// Enter: kitty's keyboard protocol (Ghostty, Kitty, WezTerm, iTerm2) and
	// xterm's modifyOtherKeys. Terminals without them ignore the requests.
	enableKeysANSI  = "\x1b[>1u\x1b[>4;1m"
	disableKeysANSI = "\x1b[<u\x1b[>4m"

	// Pastes longer than this are shown as "[Pasted text #N +M lines]" and
	// expanded on submit, as in Claude Code: redrawing a large paste on every key
	// press is slow and a paste taller than the screen cannot be redrawn in place.
	collapsePasteBytes    = 2048
	collapsePasteLines    = 8
	doubleEscRewindWindow = time.Second
)

// ErrInputInterrupted reports Ctrl+C: on an empty line in ReadLine, or at any
// approval prompt. At an approval prompt it comes with a rejected result and
// means "no, and stop": the caller should cancel the whole turn. Esc or n only
// rejects the one action and lets the turn go on.
var ErrInputInterrupted = errors.New("input interrupted")

// ErrRewindRequested reports Esc pressed twice on an empty main input box.
var ErrRewindRequested = errors.New("rewind requested")

// SlashItem describes a slash command entry displayed in the inline "/" suggestion menu.
type SlashItem struct {
	Name        string
	ArgHint     string
	Description string
	// Project marks a skill that comes from the repository, shown as
	// "(project)" in the name column.
	Project bool
}

// maxSlashNameCols caps the name column of the "/" menu and /help, so one long
// skill name or argument hint cannot push every description off screen.
const maxSlashNameCols = 30

// label is the /help name column text: "/name (project) <hint>".
func (it SlashItem) label() string {
	l := it.menuLabel()
	if it.ArgHint != "" {
		l += " " + TermSafe(it.ArgHint)
	}
	return l
}

// menuLabel is the "/" menu name column text: "/name (project)". The argument
// hint is left out there; it shows dim after the cursor once the name is typed.
func (it SlashItem) menuLabel() string {
	l := "/" + it.Name
	if it.Project {
		l += " (project)"
	}
	return TermSafe(l)
}

// slashNameCols is the name column width for labels: the widest plus a
// two-column gap, at least 18 and at most capCols.
func slashNameCols(items []SlashItem, label func(SlashItem) string, capCols int) int {
	w := 18
	for _, it := range items {
		w = max(w, uniseg.StringWidth(label(it))+2)
	}
	return max(1, min(w, capCols))
}

// FormatSlashHelp lays out items as "/name  description" rows for /help. The
// columns are aligned by display width, a label wider than the name column is
// cut with "…", and when width > 0 descriptions wrap to it, indented to the
// description column.
func FormatSlashHelp(items []SlashItem, width int) string {
	rows := make([][2]string, len(items))
	for i, it := range items {
		rows[i] = [2]string{it.label(), it.Description}
	}
	return formatHelpColumns(rows, slashNameCols(items, SlashItem.label, maxSlashNameCols), width)
}

// HelpKey is one row of the key list under /help.
type HelpKey struct{ Keys, Does string }

// HelpKeys are the editing keys, listed under /help and shown by "?" on an
// empty input.
var HelpKeys = []HelpKey{
	{Keys: "/", Does: "commands and skills"},
	{Keys: "@", Does: "mention files and directories (@file.go#L10-20 for line ranges)"},
	{Keys: "!", Does: "bash mode (run a shell command)"},
	{Keys: "tab", Does: "complete the highlighted command"},
	{Keys: "enter", Does: "send, or run the highlighted command"},
	{Keys: "shift+enter / alt+enter", Does: "new line"},
	{Keys: "\\ then enter", Does: "new line in any terminal, tmux included"},
	{Keys: "↑/↓", Does: "move in the command menu, or browse input history"},
	{Keys: "ctrl+r", Does: "search earlier prompts in this project"},
	{Keys: "ctrl+v", Does: "paste an image from the clipboard"},
	{Keys: "esc", Does: "close the command menu, or leave bash mode"},
	{Keys: "esc esc", Does: "rewind code and/or conversation (/rewind)"},
	{Keys: "shift+tab", Does: "cycle mode: default, accept edits, auto, plan (/permissions for rules)"},
	{Keys: "ctrl+o", Does: "sub-agent details: every tool call and the answer of the last sub-agents"},
	{Keys: "ctrl+t", Does: "todo list: show the session's tasks"},
	{Keys: "/artifacts", Does: "plans and documents: c comment, a approve, ctrl+g open in $EDITOR (keys in /help)"},
	{Keys: "ctrl+c", Does: "clear the input, or stop the running turn"},
	{Keys: "ctrl+l", Does: "clear the screen"},
}

// FullscreenHelpKeys follow HelpKeys while the fullscreen renderer is on; a
// row for a key HelpKeys already lists replaces that row.
var FullscreenHelpKeys = []HelpKey{
	{Keys: "ctrl+l", Does: "redraw the screen"},
	{Keys: "ctrl+o", Does: "sub-agent details: expand running sub-agents, or show the last ones"},
	{Keys: "ctrl+t", Does: "todo list: toggle the pinned task list"},
	{Keys: "ctrl+x", Does: "send the oldest queued message into the running turn (or click send now)"},
	{Keys: "wheel · pgup/pgdn", Does: "scroll the conversation"},
	{Keys: "ctrl+home / ctrl+end", Does: "jump to the top or the bottom"},
	{Keys: "drag", Does: "select and copy text; double-click a word, triple-click a line"},
	{Keys: "shift+drag", Does: "terminal selection (option+drag in iTerm2, fn+drag in Terminal.app)"},
}

// helpKeys are the keys "?" lists: HelpKeys, plus the scrolling keys in fullscreen.
func (e *Editor) helpKeys() []HelpKey {
	if e.screen.Active() {
		return slices.Concat(HelpKeys, FullscreenHelpKeys)
	}
	return HelpKeys
}

// mergeKeys lets a later row for the same keys replace an earlier one in place.
func mergeKeys(keys []HelpKey) []HelpKey {
	out := make([]HelpKey, 0, len(keys))
	for _, k := range keys {
		if i := slices.IndexFunc(out, func(o HelpKey) bool { return o.Keys == k.Keys }); i >= 0 {
			out[i] = k
			continue
		}
		out = append(out, k)
	}
	return out
}

// FormatHelp lays out the /help page: the commands, then a "keys:" list,
// both in one set of columns so the descriptions line up.
func FormatHelp(items []SlashItem, keys []HelpKey, width int) string {
	keys = mergeKeys(keys)
	nameW := slashNameCols(items, SlashItem.label, maxSlashNameCols)
	for _, k := range keys {
		nameW = max(nameW, min(uniseg.StringWidth(k.Keys)+2, maxSlashNameCols))
	}
	cmds := make([][2]string, len(items))
	for i, it := range items {
		cmds[i] = [2]string{it.label(), it.Description}
	}
	keyRows := make([][2]string, len(keys))
	for i, k := range keys {
		keyRows[i] = [2]string{k.Keys, k.Does}
	}
	return formatHelpColumns(cmds, nameW, width) + "\n\nkeys:\n" + formatHelpColumns(keyRows, nameW, width)
}

// FormatKeyList lays out keys in two columns for the "?" list, one key per
// row, cut to width.
func FormatKeyList(keys []HelpKey, width int) string {
	keys = mergeKeys(keys)
	nameW := 0
	for _, k := range keys {
		nameW = max(nameW, uniseg.StringWidth(k.Keys)+2)
	}
	lines := make([]string, len(keys))
	for i, k := range keys {
		row := "  " + k.Keys + strings.Repeat(" ", nameW-uniseg.StringWidth(k.Keys)) + k.Does
		lines[i] = ellipsize(TermSafe(row), max(1, width))
	}
	return strings.Join(lines, "\n")
}

func formatHelpColumns(rows [][2]string, nameW, width int) string {
	const indent = "  "
	descCol := len(indent) + nameW
	descW := width - descCol
	var b strings.Builder
	for i, r := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		label := ellipsize(TermSafe(r[0]), nameW-2)
		b.WriteString(indent + label + strings.Repeat(" ", nameW-uniseg.StringWidth(label)))
		desc := strings.Join(strings.Fields(TermSafe(r[1])), " ")
		if width <= 0 || descW < minMarkdownWidth {
			b.WriteString(desc)
			continue
		}
		pad := strings.Repeat(" ", descCol)
		for j, ln := range strings.Split(WrapPlainWords(desc, descW), "\n") {
			if j > 0 {
				b.WriteString("\n" + pad)
			}
			b.WriteString(ln)
		}
	}
	return b.String()
}

// Terminal abstracts TTY queries and raw-mode transitions for deterministic testing.
type Terminal interface {
	IsTerminal() bool
	MakeRaw() (restore func(), err error)
	Size() (cols, rows int, err error)
	// FlushInput discards input the terminal received that nobody has read
	// yet and reports how many bytes it dropped (best effort).
	FlushInput() int
}

// EditorOptions configures an inline line Editor.
type EditorOptions struct {
	In       io.Reader
	Out      io.Writer
	Styles   Styles
	Terminal Terminal
	Commands func() []SlashItem
	// Files returns workspace-relative file and directory paths (directories
	// suffixed with "/") for the inline "@" mention completion menu.
	Files      func() []string
	OnShiftTab func() string
	// Status returns the hint drawn at the left under the input line and the
	// tone that colors the prompt; an empty text draws no line.
	Status func() (text string, tone Tone)
	// Footer returns the right side of that line: the permission mode, drawn
	// in the tone's color, and a dim detail such as the model.
	Footer func() (mode string, tone Tone, detail string)
	// Placeholder is drawn dim in the empty input, describing the mode.
	Placeholder func() string
	// History seeds ↑/↓ and Ctrl+R with earlier prompts, oldest first.
	History []HistoryEntry
	// OnHistory is called with each prompt added to the history, so the
	// caller can keep it for later sessions.
	OnHistory func(HistoryEntry)
	ResizeCh  <-chan struct{}
	// Pet, when set, is drawn right-aligned just above the prompt while the
	// user types, and cleared from the screen when the line is submitted.
	Pet *Pet
	// PasteImage reads an image from the system clipboard for Ctrl+V; its
	// error is shown as a one-line notice under the input.
	PasteImage func(ctx context.Context) (llm.Image, error)
	// AttachPath is called when a paste is exactly one path to a .png, .jpg,
	// .jpeg, .gif or .webp file (quotes, backslash escapes and file:// already
	// removed; a leading "~/" is left for it). ok false pastes the text.
	AttachPath func(path string) (img llm.Image, ok bool)
	// Screen, when set, is the output the editor's Out writes through; it
	// lets SetFullscreen switch to the fullscreen renderer.
	Screen *Screen
	// Now overrides time.Now for double-Esc window checks in tests.
	Now func() time.Time
}

// Editor implements a minimalist raw-mode inline terminal editor supporting
// grapheme-cluster navigation (rivo/uniseg), bracketed paste, command history,
// live terminal resize reflow, and an inline "/" autocomplete menu below the cursor.
type Editor struct {
	in          io.Reader
	bufIn       *bufio.Reader
	out         io.Writer
	styles      Styles
	tty         Terminal
	commands    func() []SlashItem
	files       func() []string
	onShiftTab  func() string
	status      func() (string, Tone)
	footer      func() (string, Tone, string)
	placeholder func() string
	pet         *Pet
	resizeCh    <-chan struct{}
	now         func() time.Time

	src *ctxReader

	inputMu    sync.Mutex
	mu         sync.Mutex
	history    []historyEntry
	onHistory  func(HistoryEntry)
	pasteCount int

	pasteImage func(ctx context.Context) (llm.Image, error)
	attachPath func(path string) (llm.Image, bool)
	imageCount int
	// submittedImages are the images whose placeholders were in the last
	// submitted line, until TakeImages hands them out.
	submittedImages []llm.Image
	// submittedBash reports that the last submitted line was sent from bash
	// mode, until TakeBash hands it out.
	submittedBash bool
	// pendingNotice is shown under the next input box until a key is pressed.
	pendingNotice string

	// termMu guards rawRestore, the undo of the raw mode an open prompt set,
	// which RestoreTerminal runs after a panic without taking the other locks.
	termMu     sync.Mutex
	rawRestore func()

	// activity answers ctrl+o with sub-agent details; set by NewPrompter.
	activity *Activity

	// screen is the fullscreen renderer, nil without a terminal. While it is
	// on and no prompt reads input, a pump goroutine reads the input: the
	// mouse and scroll keys, and the keys that edit the input box, which
	// stays on screen during a turn; pumpCtx is nil while it is off.
	screen   *Screen
	pumpMu   sync.Mutex
	pumpCtx  context.Context
	pumpStop func()

	// Guarded by mu. draft is the input box the pump edits between
	// prompts, which the next ReadLine continues; queue holds the messages
	// sent from it with Enter, oldest first, which ReadLine returns before
	// reading anything new. active is the box on screen, redrawn after a
	// resize, and lastPrompt the prompt ReadLine last showed.
	draft      *editSession
	queue      []queuedLine
	active     *editSession
	lastPrompt string
}

// queuedLine is a message sent from the input box during a turn, kept as
// the box showed it, or the Ctrl+D that ends the session.
type queuedLine struct {
	text   string
	bash   bool
	pastes map[string]string
	images []attachedImage
	eof    bool
	// now marks a message the user chose to send into the running turn; it
	// goes at the turn's next step (TakeSendNow), or as the next message
	// when the turn ends first.
	now bool
}

// sendable reports whether q can go into a running turn: plain text, as a
// command, a bash-mode line or an image needs the prompt to run it.
func (q queuedLine) sendable() bool {
	text := strings.TrimSpace(q.text)
	return !q.eof && !q.bash && len(q.images) == 0 && text != "" && !strings.HasPrefix(text, "/")
}

// sendNowAction is the queued row's action; sendingNowNote replaces it once
// chosen.
const (
	sendNowAction  = "ctrl+x send now"
	sendingNowNote = "sending at the next step"
)

// queueHit is where a queued row's send-now action was drawn in the input
// box frame: frame row and columns [c0, c1), for the queue entry at index.
type queueHit struct{ row, c0, c1, index int }

// SentNow is a queued message taken into the running turn: Shown as the box
// showed it, Text with its pastes expanded, as the model gets it.
type SentNow struct{ Shown, Text string }

// TakeSendNow removes the queued messages the user chose to send now and
// returns them, oldest first. The agent loop calls it between steps; a
// message it never takes stays queued and goes as the next message.
func (e *Editor) TakeSendNow() []SentNow {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []SentNow
	kept := e.queue[:0]
	for _, q := range e.queue {
		if !q.now {
			kept = append(kept, q)
			continue
		}
		out = append(out, SentNow{Shown: q.text, Text: expandPastes(q.text, q.pastes)})
		e.recordHistoryLocked(q.text, false, q.pastes)
	}
	clear(e.queue[len(kept):])
	e.queue = kept
	if st := e.active; len(out) > 0 && st != nil && st.background && !st.done {
		st.redrawLocked(true)
	}
	return out
}

// markSendNowLocked marks the queued message at index to be sent into the
// running turn, or with index < 0 the oldest one not marked yet, and
// reports whether it marked one.
func (e *Editor) markSendNowLocked(index int) bool {
	for i := range e.queue {
		if (index < 0 || i == index) && !e.queue[i].now && e.queue[i].sendable() {
			e.queue[i].now = true
			return true
		}
	}
	return false
}

// dockPressed handles a click in the fullscreen input box at frame row and
// column: on a queued row's send-now action it marks that message.
func (e *Editor) dockPressed(row, col int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.active
	if st == nil || !st.background || st.done {
		return
	}
	for _, h := range st.queueHits {
		if h.row == row && col >= h.c0 && col < h.c1 && e.markSendNowLocked(h.index) {
			st.redrawLocked(true)
			return
		}
	}
}

// attachedImage is an image in the current edit and its "[Image #N]" placeholder.
type attachedImage struct {
	placeholder string
	image       llm.Image
}

// historyEntry is a submitted line as shown, with the pastes behind its placeholders.
type historyEntry struct {
	text   string
	bash   bool
	pastes map[string]string
}

// HistoryEntry is a prompt kept across sessions: the line as typed and the
// pasted text behind its "[Pasted text #N]" placeholders.
type HistoryEntry struct {
	Text string `json:"text"`
	// Bash marks a command sent from bash mode; recalling it switches the
	// box back to bash mode. Text is the command without a "!".
	Bash   bool              `json:"bash,omitempty"`
	Pastes map[string]string `json:"pastes,omitempty"`
}

const (
	// maxHistoryEntries bounds the prompts kept in memory for ↑/↓ and Ctrl+R.
	maxHistoryEntries = 1000
	// maxHistoryEntryBytes skips prompts whose text and pastes add up to more,
	// as the history file does, so huge pastes are not kept for the session.
	maxHistoryEntryBytes = 64 << 10
)

// ctxReader moves the blocking read of the input onto one background goroutine,
// so a ReadLine waiting for a key can return as soon as its context is canceled
// (SIGTERM at the prompt) instead of when the next byte arrives. Bytes read after
// a cancel are kept for the next ReadLine.
type ctxReader struct {
	src     io.Reader
	once    sync.Once
	reqs    chan struct{} // one request per source Read: no reading ahead
	chunks  chan []byte
	err     error // set before chunks is closed
	pending []byte
	asked   bool // a request is out and its chunk has not been received
	closed  bool // the source returned an error; err holds it
	ctx     context.Context
}

func (r *ctxReader) Read(p []byte) (int, error) {
	r.once.Do(r.start)
	if len(r.pending) == 0 {
		if r.closed {
			return 0, r.err
		}
		var done <-chan struct{}
		if r.ctx != nil {
			done = r.ctx.Done()
		}
		if !r.asked {
			r.reqs <- struct{}{}
			r.asked = true
		}
		select {
		case <-done:
			return 0, r.ctx.Err()
		case chunk, ok := <-r.chunks:
			r.asked = false
			if !ok {
				r.closed = true
				return 0, r.err
			}
			r.pending = chunk
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// waitMore reports whether input is ready to read within d: bytes already
// read, or a chunk that arrives in time. A canceled context or a closed
// source report false. Callers hold the Editor's inputMu.
func (r *ctxReader) waitMore(d time.Duration) bool {
	r.once.Do(r.start)
	if len(r.pending) > 0 {
		return true
	}
	if r.closed {
		return false
	}
	var done <-chan struct{}
	if r.ctx != nil {
		done = r.ctx.Done()
	}
	if !r.asked {
		r.reqs <- struct{}{}
		r.asked = true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case chunk, ok := <-r.chunks:
		r.asked = false
		if !ok {
			r.closed = true
			return false
		}
		r.pending = chunk
		return true
	case <-timer.C:
	case <-done:
	}
	return false
}

// discard drops the bytes read from the source that nobody consumed yet: the
// rest of the current chunk and a chunk already delivered. Callers hold the
// Editor's inputMu, which also guards every Read. The source is read only on
// request: by a prompt waiting for a key, or in fullscreen by the pump, which
// turns keys typed during a turn into the input box's text right away. Keys
// nobody has asked for yet wait in the terminal's own queue, which
// FlushInput empties.
// ponytail: a Read canceled by its context (the pump stopping for a prompt,
// SIGTERM, Ctrl+C at a prompt) leaves its request out; keys that request
// picks up later can arrive just after discard.
func (r *ctxReader) discard() []byte {
	dropped := r.pending
	r.pending = nil
	select {
	case chunk, ok := <-r.chunks:
		r.asked = false
		if !ok {
			r.closed = true
		} else {
			dropped = append(dropped, chunk...)
		}
	default:
	}
	return dropped
}

func (r *ctxReader) start() {
	r.reqs = make(chan struct{}, 1)
	r.chunks = make(chan []byte)
	go func() {
		defer crash.Recover()
		defer close(r.chunks)
		for range r.reqs {
			// Read until the source yields bytes or fails; a zero-byte read
			// without an error must not leave the request unanswered.
			for {
				buf := make([]byte, 4096)
				n, err := r.src.Read(buf)
				if n > 0 {
					r.chunks <- buf[:n]
				}
				if err != nil {
					r.err = err
					return
				}
				if n > 0 {
					break
				}
			}
		}
	}()
}

// NewEditor constructs an inline terminal Editor.
func NewEditor(opts EditorOptions) *Editor {
	in := opts.In
	if in == nil {
		in = os.Stdin
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	tty := opts.Terminal
	if tty == nil {
		tty = NewOSTerminal(in, out)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	src := &ctxReader{src: in}
	e := &Editor{
		in:          in,
		src:         src,
		bufIn:       bufio.NewReaderSize(src, 8192),
		out:         out,
		styles:      opts.Styles,
		tty:         tty,
		commands:    opts.Commands,
		files:       opts.Files,
		onShiftTab:  opts.OnShiftTab,
		status:      opts.Status,
		footer:      opts.Footer,
		placeholder: opts.Placeholder,
		onHistory:   opts.OnHistory,
		history:     seedHistory(opts.History),
		pet:         opts.Pet,
		resizeCh:    opts.ResizeCh,
		now:         nowFn,
		pasteImage:  opts.PasteImage,
		attachPath:  opts.AttachPath,
		screen:      opts.Screen,
	}
	return e
}

// rawMode switches the terminal to raw mode and remembers how to undo it, so
// RestoreTerminal can still do so when a panic ends the process.
func (e *Editor) rawMode() (func(), error) {
	restore, err := e.tty.MakeRaw()
	if err != nil {
		return nil, err
	}
	e.termMu.Lock()
	e.rawRestore = restore
	e.termMu.Unlock()
	return func() {
		e.termMu.Lock()
		e.rawRestore = nil
		e.termMu.Unlock()
		restore()
	}, nil
}

// RestoreTerminal undoes what an open prompt set up: modified-key reporting,
// bracketed paste, a hidden cursor and raw mode. It is meant for a panic on
// any goroutine, before the process ends, and takes none of the locks an edit
// holds; with no prompt open it does nothing.
func (e *Editor) RestoreTerminal() {
	e.termMu.Lock()
	restore := e.rawRestore
	e.rawRestore = nil
	e.termMu.Unlock()
	seq := ""
	if restore != nil {
		seq = disableKeysANSI + disablePasteANSI + showCursor
	}
	if e.screen != nil {
		e.screen.restore(seq, restore)
		return
	}
	if restore == nil {
		return
	}
	_, _ = io.WriteString(e.out, seq)
	restore()
}

// SetFullscreen switches the fullscreen renderer on or off. On, kode draws in
// the alternate screen and reads the mouse wheel; off, the conversation is
// printed into the normal screen. ctx bounds the background input reader.
func (e *Editor) SetFullscreen(ctx context.Context, on bool) error {
	if e.screen == nil {
		return errors.New("fullscreen needs a terminal")
	}
	if !on {
		e.pumpMu.Lock()
		e.stopPumpLocked()
		e.pumpCtx = nil
		e.pumpMu.Unlock()
		e.screen.exit()
		return nil
	}
	e.screen.setOnResize(e.redrawActive)
	e.screen.setOnDockPress(e.dockPressed)
	if err := e.screen.enter(); err != nil {
		return err
	}
	e.pumpMu.Lock()
	e.pumpCtx = ctx
	e.pumpMu.Unlock()
	e.startPump()
	return nil
}

// lockInput takes the input for a prompt, stopping the fullscreen pump first.
// pumpMu stays held until inputMu is taken, so no new pump can slip in.
func (e *Editor) lockInput() {
	e.pumpMu.Lock()
	e.stopPumpLocked()
	e.inputMu.Lock()
	e.pumpMu.Unlock()
}

// unlockInput releases the input and, in fullscreen, hands it to the pump.
func (e *Editor) unlockInput() {
	e.inputMu.Unlock()
	e.startPump()
}

func (e *Editor) stopPumpLocked() {
	if e.pumpStop != nil {
		e.pumpStop()
		e.pumpStop = nil
	}
}

// startPump reads input in the background while fullscreen is on and no
// prompt does, so the wheel scrolls and the input box takes keys during a turn.
func (e *Editor) startPump() {
	e.pumpMu.Lock()
	defer e.pumpMu.Unlock()
	if e.pumpCtx == nil || e.pumpStop != nil || e.pumpCtx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(e.pumpCtx)
	done := make(chan struct{})
	e.pumpStop = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		defer crash.Recover()
		e.inputMu.Lock()
		defer e.inputMu.Unlock()
		e.pumpInput(ctx)
	}()
}

// pumpInput edits the input box until ctx ends: keys change its text, Enter
// queues the message for when the turn is over, and mouse reports and scroll
// keys go to the screen.
func (e *Editor) pumpInput(ctx context.Context) {
	e.src.ctx = ctx
	e.mu.Lock()
	st := e.draftLocked()
	st.background = true
	e.active = st
	st.redrawLocked(true)
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.active == st {
			e.active = nil
		}
		e.mu.Unlock()
	}()
	for ctx.Err() == nil {
		ev, err := e.readInputEvent()
		if err != nil {
			return
		}
		ev = e.resolveImageEvent(ctx, st, ev)
		e.mu.Lock()
		_, _, _ = st.handleEventLocked(ev)
		e.mu.Unlock()
	}
}

// SetDraft puts text into the input box the next ReadLine opens with, as if
// it had been typed (used to hand a rewound prompt back for editing).
func (e *Editor) SetDraft(text string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.draftLocked().setEntry(text, false)
}

// draftLocked returns the input box kept between prompts, creating an empty one.
func (e *Editor) draftLocked() *editSession {
	if e.draft == nil {
		prompt := e.lastPrompt
		if prompt == "" {
			prompt = "> "
		}
		e.draft = &editSession{editor: e, prompt: prompt, historyCursor: len(e.history)}
	}
	return e.draft
}

// redrawActive draws the input box on screen again, after a resize.
func (e *Editor) redrawActive() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.active; st != nil && !st.done {
		st.redrawLocked(true)
	}
}

// RefreshFooter redraws the active editor prompt when footer metadata such as
// the running background-process count changes while the input box is open.
func (e *Editor) RefreshFooter() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.active; st != nil && !st.done {
		st.redrawLocked(true)
	}
}

// hideDock takes the input box off a fullscreen screen while a question or
// dialog has the input; the pump draws it again afterwards.
func (e *Editor) hideDock() {
	writeDock(e.out, nil, 0, 0)
}

// screenEvent hands a mouse or scroll event to the fullscreen renderer and
// reports whether it took it; with fullscreen off it takes nothing.
func (e *Editor) screenEvent(ev inputEvent) bool {
	if !e.screen.Active() {
		return false
	}
	switch ev.kind {
	case keyMouse:
		e.screen.mouse(ev.mouse)
	case keyPageUp:
		e.screen.page(-1)
	case keyPageDown:
		e.screen.page(1)
	case keyCtrlEnd:
		e.screen.jumpToBottom()
	case keyCtrlHome:
		e.screen.scrollToTop()
	default:
		return false
	}
	return true
}

// maxMouseSeqBytes bounds an SGR mouse report: "[<b;x;yM".
const maxMouseSeqBytes = 32

// escTimeout is how long a lone ESC waits for the rest of a sequence, which
// can arrive in a later read (over ssh, say); after it, ESC is the Esc key.
const escTimeout = 50 * time.Millisecond

// mouseEvent is a decoded mouse report at 1-based column x and row y: wheel
// -1 up or 1 down, or the left button's press, motion while held (drag) or
// release.
type mouseEvent struct {
	wheel                int
	press, drag, release bool
	x, y                 int
}

// parseSGRMouse decodes the "b;x;y" of an SGR report ending in final ('M'
// press, 'm' release). Motion, other buttons and horizontal wheels decode to
// an event that does nothing.
func parseSGRMouse(params string, final byte) (mouseEvent, bool) {
	f := strings.Split(params, ";")
	if len(f) != 3 {
		return mouseEvent{}, false
	}
	for _, v := range f {
		if v == "" || strings.Trim(v, "0123456789") != "" {
			return mouseEvent{}, false
		}
	}
	return mouseFromButton(atoiPrefix(f[0]), atoiPrefix(f[1]), atoiPrefix(f[2]), final == 'm'), true
}

// mouseFromButton decodes a report's button code b at x, y; release marks a
// button going up (SGR's "m", or X10's button 3).
func mouseFromButton(b, x, y int, release bool) mouseEvent {
	m := mouseEvent{x: x, y: y}
	const shift, meta, ctrl, motion, wheel = 4, 8, 16, 32, 64
	btn := b &^ (shift | meta | ctrl)
	switch {
	case btn == motion:
		m.drag = true
	case btn&motion != 0:
	case btn == wheel:
		m.wheel = -1
	case btn == wheel+1:
		m.wheel = 1
	case btn == 0:
		m.press, m.release = !release, release
	case btn == 3 && release:
		// X10 reports a release without its button.
		m.release = true
	}
	return m
}

// SetNotice shows text dim under the next input box until a key is pressed,
// for a hint that answers the last key, such as how to exit.
func (e *Editor) SetNotice(text string) {
	e.mu.Lock()
	e.pendingNotice = text
	e.mu.Unlock()
}

// Submit shows text as a sent line, the way ReadLine leaves a line the user
// typed, and adds it to the history. It is for a prompt given on the command
// line; on a terminal it draws nothing else.
func (e *Editor) Submit(prompt, text string) {
	e.lockInput()
	defer e.unlockInput()
	e.mu.Lock()
	defer e.mu.Unlock()
	st := &editSession{editor: e, prompt: prompt}
	st.setText(text, -1)
	if !e.tty.IsTerminal() {
		e.recordHistoryLocked(text, false, nil)
		return
	}
	_ = st.submitLocked()
}

// OSTerminal implements Terminal against real OS file descriptors using golang.org/x/term.
type OSTerminal struct {
	inFD    int
	outFD   int
	hasInFD bool
}

// NewOSTerminal inspects in and out for OS file descriptors.
func NewOSTerminal(in io.Reader, out io.Writer) *OSTerminal {
	t := &OSTerminal{inFD: -1, outFD: -1}
	if f, ok := in.(interface{ Fd() uintptr }); ok {
		t.inFD = int(f.Fd())
		t.hasInFD = true
	}
	if f, ok := out.(interface{ Fd() uintptr }); ok {
		t.outFD = int(f.Fd())
	}
	return t
}

func (t *OSTerminal) IsTerminal() bool {
	return t.hasInFD && term.IsTerminal(t.inFD)
}

func (t *OSTerminal) MakeRaw() (func(), error) {
	if !t.hasInFD {
		return func() {}, nil
	}
	state, err := term.MakeRaw(t.inFD)
	if err != nil {
		return nil, err
	}
	return func() { _ = term.Restore(t.inFD, state) }, nil
}

// MakeCbreak turns off line buffering, echo and extended input processing but
// keeps signals, so Ctrl+C still interrupts a turn while fullscreen reads the
// mouse in the background.
func (t *OSTerminal) MakeCbreak() (func(), error) {
	if !t.IsTerminal() {
		return func() {}, nil
	}
	old, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	st := *old
	st.Lflag &^= unix.ECHO | unix.ICANON | unix.IEXTEN
	st.Cc[unix.VMIN], st.Cc[unix.VTIME] = 1, 0
	// Ctrl+\ arrives as a key that does nothing instead of SIGQUIT, which
	// would end kode with the terminal left in this mode.
	st.Cc[unix.VQUIT] = posixVDisable
	if err := unix.IoctlSetTermios(t.inFD, ioctlSetTermios, &st); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, old) }, nil
}

// QuietStatusKey stops the terminal's status character (ctrl+t on macOS) from
// making the kernel print a "load: ..." line into the output while a turn runs
// with the terminal in its normal mode (classic renderer). The returned func
// puts the character back. It does nothing where there is no status
// character (Linux).
func (t *OSTerminal) QuietStatusKey() (func(), error) {
	if !t.IsTerminal() {
		return func() {}, nil
	}
	st, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	putBack, changed := quietStatusChar(st)
	if !changed {
		return func() {}, nil
	}
	if err := unix.IoctlSetTermios(t.inFD, ioctlSetTermios, st); err != nil {
		return nil, err
	}
	return func() {
		// Put back only what was changed: a dialog may have changed the
		// mode in between and restored it already.
		if cur, gErr := unix.IoctlGetTermios(t.inFD, ioctlGetTermios); gErr == nil {
			putBack(cur)
			_ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, cur)
		}
	}, nil
}

// SaveState records the terminal's current mode and returns what puts it back.
func (t *OSTerminal) SaveState() (func(), error) {
	if !t.IsTerminal() {
		return func() {}, nil
	}
	old, err := unix.IoctlGetTermios(t.inFD, ioctlGetTermios)
	if err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(t.inFD, ioctlSetTermios, old) }, nil
}

// FlushInput discards unread terminal input (TIOCFLUSH on darwin, TCFLSH on linux).
func (t *OSTerminal) FlushInput() int {
	if !t.IsTerminal() {
		return 0
	}
	return flushTTYInput(t.inFD)
}

func (t *OSTerminal) Size() (cols, rows int, err error) {
	fd := t.outFD
	if fd < 0 {
		fd = t.inFD
	}
	if fd < 0 {
		return defaultTermWidth, 24, nil
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 {
		return defaultTermWidth, 24, err
	}
	return w, h, nil
}

// ReadLine reads one user submission (single-line or multi-line via bracketed paste).
// Images attached to it are collected with TakeImages.
func (e *Editor) ReadLine(ctx context.Context, prompt string) (string, error) {
	return e.readLine(ctx, prompt, false)
}

// TakeImages returns the images whose "[Image #N]" placeholders are still in
// the line the last ReadLine returned, in placeholder order, and forgets them.
// Images whose placeholder was deleted are dropped.
func (e *Editor) TakeImages() []llm.Image {
	e.mu.Lock()
	defer e.mu.Unlock()
	imgs := e.submittedImages
	e.submittedImages = nil
	return imgs
}

// TakeBash reports whether the line the last ReadLine returned was sent
// from bash mode, a shell command to run rather than a message, and forgets
// it. Only the box's bash mode makes a command: text that merely starts with
// "!" is a message. Piped input has no box; there a line starting with "!"
// stands for "!" typed into an empty box, and ReadLine returns the rest.
func (e *Editor) TakeBash() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	bash := e.submittedBash
	e.submittedBash = false
	return bash
}

// promptSGR matches one SGR (colour/style) escape sequence in a prompt.
var promptSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func (e *Editor) readLine(ctx context.Context, prompt string, transient bool) (string, error) {
	e.lockInput()
	defer e.unlockInput()

	e.src.ctx = ctx
	e.mu.Lock()
	e.submittedImages = nil
	e.submittedBash = false
	e.mu.Unlock()
	if !e.tty.IsTerminal() {
		// Bash mode needs a keystroke in an empty box. Piped input may come
		// from a file or another program, so a leading "!" stays text for the
		// model and never runs a command.
		return e.readLineNonTTY(ctx, prompt)
	}
	if transient {
		e.hideDock()
	} else if line, ok, err := e.popQueued(prompt); ok {
		return line, err
	}

	restore, err := e.rawMode()
	if err != nil {
		return "", fmt.Errorf("enable raw terminal: %w", err)
	}
	defer restore()

	_, _ = io.WriteString(e.out, enablePasteANSI+enableKeysANSI)
	defer func() { _, _ = io.WriteString(e.out, disableKeysANSI+disablePasteANSI) }()

	e.mu.Lock()
	st := &editSession{
		editor:        e,
		prompt:        prompt,
		historyCursor: len(e.history),
		transient:     transient,
	}
	if !transient {
		// The box keeps what was typed into it during the turn.
		if e.draft != nil {
			st, e.draft = e.draft, nil
			st.prompt, st.background = prompt, false
		}
		e.active = st
		defer func() {
			e.mu.Lock()
			if e.active == st {
				e.active = nil
			}
			e.mu.Unlock()
		}()
	}
	e.mu.Unlock()

	stopResize := e.startResizeWatcher(ctx, st)
	defer stopResize()
	stopBlink := e.startPetBlink(ctx, st)
	defer stopBlink()

	e.mu.Lock()
	st.notice, e.pendingNotice = e.pendingNotice, ""
	st.redrawLocked(true)
	e.mu.Unlock()

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		e.drainPendingResize(st)

		ev, err := e.readInputEvent()
		if err != nil {
			if errors.Is(err, io.EOF) {
				e.mu.Lock()
				hasContent := len(st.clusters) > 0
				if hasContent {
					submitted := st.submitLocked()
					e.mu.Unlock()
					return submitted, nil
				}
				st.abandonLocked()
				e.mu.Unlock()
				return "", io.EOF
			}
			return "", err
		}
		if !transient {
			ev = e.resolveImageEvent(ctx, st, ev)
		}

		e.mu.Lock()
		done, result, actErr := st.handleEventLocked(ev)
		e.mu.Unlock()
		if done {
			return result, actErr
		}
	}
}

// popQueued sends the oldest message queued from the input box during a
// turn: it is drawn as a sent line under prompt and returned, as if typed
// now. ok is false when nothing is queued.
func (e *Editor) popQueued(prompt string) (line string, ok bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastPrompt = prompt
	if len(e.queue) == 0 {
		return "", false, nil
	}
	q := e.queue[0]
	e.queue = slices.Delete(e.queue, 0, 1)
	if q.eof {
		return "", true, io.EOF
	}
	st := &editSession{editor: e, prompt: prompt}
	st.setEntry(q.text, q.bash)
	st.pastes, st.images = q.pastes, q.images
	return st.submitLocked(), true, nil
}

func (e *Editor) readLineNonTTY(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, err := e.bufIn.Peek(1); errors.Is(err, io.EOF) {
		return "", io.EOF
	}
	// No prompt here: piped input is a script, and the prompt would only end
	// up mixed into its output.
	line, err := e.bufIn.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// startResizeWatcher redraws the input after a resize in classic mode; in
// fullscreen the Screen owns SIGWINCH and redraws it through redrawActive.
func (e *Editor) startResizeWatcher(ctx context.Context, st *editSession) func() {
	_, isOSFile := e.in.(*os.File)
	if !isOSFile || e.screen.Active() {
		return func() {}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGWINCH)
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer crash.Recover()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-sigCh:
				e.mu.Lock()
				st.redrawLocked(true)
				e.mu.Unlock()
			}
		}
	}()
	return func() {
		signal.Stop(sigCh)
		close(stopCh)
		wg.Wait()
	}
}

// petTick is how often the editor checks whether the pet's frame changed, or
// whether it appears or goes because the banner's mascot left or came into
// view; it redraws only when one did.
const petTick = 100 * time.Millisecond

// startPetBlink keeps the pet animated (blink, typing, flashes running out,
// falling asleep) while ReadLine waits for input.
func (e *Editor) startPetBlink(ctx context.Context, st *editSession) func() {
	if e.pet == nil {
		return func() {}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer crash.Recover()
		ticker := time.NewTicker(petTick)
		defer ticker.Stop()
		last := e.pet.shownFrame()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if name := e.pet.shownFrame(); name != last {
					last = name
					e.mu.Lock()
					if !st.done {
						st.redrawLocked(true)
					}
					e.mu.Unlock()
				}
			}
		}
	}()
	return func() {
		close(stop)
		wg.Wait()
	}
}

func (e *Editor) drainPendingResize(st *editSession) {
	if e.resizeCh == nil {
		return
	}
	resized := false
	for {
		select {
		case <-e.resizeCh:
			resized = true
		default:
			if resized {
				e.mu.Lock()
				st.redrawLocked(true)
				e.mu.Unlock()
			}
			return
		}
	}
}

type keyKind uint8

const (
	keyText keyKind = iota
	keyPaste
	keyEnter
	keyTab
	keyShiftTab
	keyBackspace
	keyDelete
	keyLeft
	keyRight
	keyUp
	keyDown
	keyHome
	keyEnd
	keyCtrlC
	keyCtrlD
	keyCtrlL
	keyCtrlU
	keyCtrlK
	keyCtrlW
	keyEscape
	keyNewline // Shift/Alt/Ctrl+Enter: a line break inside the input
	keyCtrlR   // reverse history search
	keyCtrlV   // paste an image from the clipboard
	keyImage   // an image to attach, read outside the edit lock
	keyNotice  // a one-line notice for the footer, in text
	keyMouse   // a mouse report, in mouse (fullscreen only)
	keyPageUp
	keyPageDown
	keyCtrlEnd
	keyCtrlHome
	keyCtrlO // sub-agent details
	keyCtrlT // toggle or show todo list
	keyCtrlX // send a queued message into the running turn
	keyCtrlG // open in the user's editor (artifact list)
	keyShiftUp
	keyShiftDown
)

type inputEvent struct {
	kind  keyKind
	text  string
	image llm.Image
	mouse mouseEvent
}

// readInputEvent reads the next key. Mouse reports and scroll keys go to the
// fullscreen renderer and are never returned; with it off they read as an
// empty key, as unknown sequences always have.
func (e *Editor) readInputEvent() (inputEvent, error) {
	for {
		ev, err := e.readKey()
		if err != nil {
			return ev, err
		}
		switch ev.kind {
		case keyMouse, keyPageUp, keyPageDown, keyCtrlEnd, keyCtrlHome:
			if !e.screenEvent(ev) {
				return inputEvent{kind: keyText}, nil
			}
			continue
		}
		e.screen.clearSelection()
		return ev, nil
	}
}

func (e *Editor) readKey() (inputEvent, error) {
	b, err := e.bufIn.ReadByte()
	if err != nil {
		return inputEvent{}, err
	}

	switch b {
	case '\r', '\n':
		// Absorb paired LF right after CR when non-bracketed CRLF arrives together.
		if b == '\r' && e.bufIn.Buffered() > 0 {
			if next, peekErr := e.bufIn.Peek(1); peekErr == nil && len(next) == 1 && next[0] == '\n' {
				_, _ = e.bufIn.ReadByte()
			}
		}
		return inputEvent{kind: keyEnter}, nil
	case '\t':
		return inputEvent{kind: keyTab}, nil
	case 0x7f, 0x08:
		return inputEvent{kind: keyBackspace}, nil
	case 0x1b: // ESC or CSI/SS3 sequence
		return e.readEscapeSequence()
	default:
		if b < 0x20 {
			ev, _ := controlByteEvent(b)
			return ev, nil
		}
		return e.readUTF8Text(b), nil
	}
}

// controlKeys are the Ctrl+letter bytes the editor uses.
var controlKeys = map[byte]keyKind{
	0x01: keyHome,  // Ctrl+A
	0x02: keyLeft,  // Ctrl+B
	0x03: keyCtrlC, // Ctrl+C
	0x04: keyCtrlD, // Ctrl+D
	0x05: keyEnd,   // Ctrl+E
	0x06: keyRight, // Ctrl+F
	0x07: keyCtrlG, // Ctrl+G
	0x0b: keyCtrlK, // Ctrl+K
	0x0c: keyCtrlL, // Ctrl+L
	0x0e: keyDown,  // Ctrl+N
	0x0f: keyCtrlO, // Ctrl+O
	0x10: keyUp,    // Ctrl+P
	0x12: keyCtrlR, // Ctrl+R
	0x14: keyCtrlT, // Ctrl+T
	0x15: keyCtrlU, // Ctrl+U
	0x16: keyCtrlV, // Ctrl+V
	0x17: keyCtrlW, // Ctrl+W
	0x18: keyCtrlX, // Ctrl+X
}

// controlByteEvent maps a Ctrl+letter byte to its editing key; ok is false
// for control bytes the editor does not use.
func controlByteEvent(b byte) (inputEvent, bool) {
	if k, ok := controlKeys[b]; ok {
		return inputEvent{kind: k}, true
	}
	return inputEvent{kind: keyText, text: ""}, false
}

func (e *Editor) readUTF8Text(first byte) inputEvent {
	var raw [utf8.UTFMax]byte
	raw[0] = first
	n := 1
	for !utf8.FullRune(raw[:n]) && n < utf8.UTFMax {
		next, readErr := e.bufIn.ReadByte()
		if readErr != nil {
			break
		}
		raw[n] = next
		n++
	}
	var sb strings.Builder
	sb.Write(raw[:n])

	// Drain any immediately buffered printable UTF-8 bytes (such as a combining mark
	// arriving in the same write) so uniseg forms the full grapheme cluster cleanly.
	for e.bufIn.Buffered() > 0 {
		peek, peekErr := e.bufIn.Peek(1)
		if peekErr != nil || len(peek) == 0 {
			break
		}
		c := peek[0]
		if c < 0x20 || c == 0x7f || c == 0x1b {
			break
		}
		b, _ := e.bufIn.ReadByte()
		var runeBuf [utf8.UTFMax]byte
		runeBuf[0] = b
		rn := 1
		for !utf8.FullRune(runeBuf[:rn]) && rn < utf8.UTFMax {
			nb, rerr := e.bufIn.ReadByte()
			if rerr != nil {
				break
			}
			runeBuf[rn] = nb
			rn++
		}
		sb.Write(runeBuf[:rn])
		if sb.Len() >= 4096 {
			break
		}
	}

	return inputEvent{kind: keyText, text: sanitizeInputText(sb.String(), false)}
}

// escapeFollows reports whether more bytes follow an ESC just read: they are
// buffered, or arrive within escTimeout. A lone Esc key has nothing after it.
func (e *Editor) escapeFollows() bool {
	return e.bufIn.Buffered() > 0 || e.src.waitMore(escTimeout)
}

// readEscapeSequence reads what follows an ESC. A lone ESC, or one followed
// by a byte that starts no sequence (left unread), is the Esc key.
func (e *Editor) readEscapeSequence() (inputEvent, error) {
	if !e.escapeFollows() {
		return inputEvent{kind: keyEscape}, nil
	}

	b1, err := e.bufIn.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return inputEvent{kind: keyEscape}, nil
		}
		return inputEvent{}, err
	}

	if b1 == 'O' {
		b2, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyEscape}, nil
			}
			return inputEvent{}, err
		}
		switch b2 {
		case 'H':
			return inputEvent{kind: keyHome}, nil
		case 'F':
			return inputEvent{kind: keyEnd}, nil
		default:
			return inputEvent{kind: keyEscape}, nil
		}
	}

	if b1 == '\r' || b1 == '\n' {
		// Alt/Option+Enter arrives as ESC CR.
		return inputEvent{kind: keyNewline}, nil
	}
	if b1 != '[' {
		_ = e.bufIn.UnreadByte()
		return inputEvent{kind: keyEscape}, nil
	}
	if e.screen.Active() {
		if next, err := e.bufIn.Peek(1); err == nil && next[0] == '<' {
			return e.readMouseReport()
		}
	}

	var seq strings.Builder
	for i := 0; i < 16; i++ {
		ch, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyEscape}, nil
			}
			return inputEvent{}, err
		}
		seq.WriteByte(ch)
		if ch >= 0x40 && ch <= 0x7e {
			break
		}
	}

	switch seq.String() {
	case "A":
		return inputEvent{kind: keyUp}, nil
	case "B":
		return inputEvent{kind: keyDown}, nil
	case "C":
		return inputEvent{kind: keyRight}, nil
	case "D":
		return inputEvent{kind: keyLeft}, nil
	case "H", "1~", "7~":
		return inputEvent{kind: keyHome}, nil
	case "F", "4~", "8~":
		return inputEvent{kind: keyEnd}, nil
	case "3~":
		return inputEvent{kind: keyDelete}, nil
	case "Z":
		return inputEvent{kind: keyShiftTab}, nil
	case "1;2A":
		return inputEvent{kind: keyShiftUp}, nil
	case "1;2B":
		return inputEvent{kind: keyShiftDown}, nil
	case "5~":
		return inputEvent{kind: keyPageUp}, nil
	case "6~":
		return inputEvent{kind: keyPageDown}, nil
	case "M":
		return e.readX10Mouse()
	case "200~":
		pasted, err := e.readBracketedPasteBody()
		if err != nil {
			return inputEvent{}, err
		}
		return inputEvent{kind: keyPaste, text: pasted}, nil
	default:
		if ev, ok := ctrlHomeEnd(seq.String()); ok {
			return ev, nil
		}
		if ev, ok := decodeModifiedKey(seq.String()); ok {
			return ev, nil
		}
		return inputEvent{kind: keyText, text: ""}, nil
	}
}

// ctrlHomeEnd matches Ctrl+Home and Ctrl+End (any other modifiers too) as
// xterm ("1;5H", "1;5F", "4;5~") and rxvt ("7^", "8^") send them.
func ctrlHomeEnd(seq string) (inputEvent, bool) {
	switch seq {
	case "7^":
		return inputEvent{kind: keyCtrlHome}, true
	case "8^":
		return inputEvent{kind: keyCtrlEnd}, true
	}
	if len(seq) < 2 {
		return inputEvent{}, false
	}
	key, mods, ok := strings.Cut(seq[:len(seq)-1], ";")
	if !ok || (atoiPrefix(mods)-1)&4 == 0 {
		return inputEvent{}, false
	}
	switch key + seq[len(seq)-1:] {
	case "1H", "1~", "7~":
		return inputEvent{kind: keyCtrlHome}, true
	case "1F", "4~", "8~":
		return inputEvent{kind: keyCtrlEnd}, true
	}
	return inputEvent{}, false
}

// readX10Mouse reads the three bytes of a mouse report in the old X10
// encoding, "ESC [ M" then button, column and row, each plus 32, which
// terminals without SGR reports (GNU screen, older PuTTY and mosh) send.
// They are raw bytes, never keys.
func (e *Editor) readX10Mouse() (inputEvent, error) {
	var raw [3]byte
	for i := range raw {
		b, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyText}, nil
			}
			return inputEvent{}, err
		}
		raw[i] = b
	}
	b, x, y := int(raw[0])-32, int(raw[1])-32, int(raw[2])-32
	return inputEvent{kind: keyMouse, mouse: mouseFromButton(b, x, y, b&3 == 3)}, nil
}

// readMouseReport reads an SGR mouse report after "ESC [": "<b;x;y" and M or m.
func (e *Editor) readMouseReport() (inputEvent, error) {
	var seq []byte
	for len(seq) < maxMouseSeqBytes {
		ch, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return inputEvent{kind: keyText}, nil
			}
			return inputEvent{}, err
		}
		if ch == 'M' || ch == 'm' {
			if m, ok := parseSGRMouse(string(seq[1:]), ch); ok {
				return inputEvent{kind: keyMouse, mouse: m}, nil
			}
			break
		}
		seq = append(seq, ch)
	}
	return inputEvent{kind: keyText}, nil
}

// decodeModifiedKey reads the two reports of a key with modifiers: kitty's
// "CSI code ; mods u" and xterm's "CSI 27 ; mods ; code ~". mods is 1 plus a
// bit set (1 shift, 2 alt, 4 ctrl). Enter with any modifier is a line break;
// with kitty's protocol on, Esc and Ctrl+letter also arrive this way and map
// back to their legacy keys.
func decodeModifiedKey(seq string) (inputEvent, bool) {
	var code, mods int
	switch {
	case strings.HasSuffix(seq, "u"):
		fields := strings.Split(strings.TrimSuffix(seq, "u"), ";")
		code = atoiPrefix(fields[0])
		mods = 1
		if len(fields) > 1 {
			mods = atoiPrefix(fields[1])
		}
	case strings.HasPrefix(seq, "27;") && strings.HasSuffix(seq, "~"):
		fields := strings.Split(strings.TrimSuffix(seq, "~"), ";")
		if len(fields) != 3 {
			return inputEvent{}, false
		}
		mods, code = atoiPrefix(fields[1]), atoiPrefix(fields[2])
	default:
		return inputEvent{}, false
	}
	if code <= 0 || mods <= 0 {
		return inputEvent{}, false
	}
	bits := mods - 1
	shift, ctrl := bits&1 != 0, bits&4 != 0
	if code == kittyKeypadEnter {
		code = '\r'
	}
	if code >= privateUseFirst && code <= privateUseLast {
		// kitty's functional keys: the keypad maps to what it stands for,
		// every other one (F-keys, media keys, page up) is dropped.
		if ev, ok := kittyKeypad[code]; ok && (ev.kind != keyText || bits&^1 == 0) {
			switch {
			case ctrl && ev.kind == keyHome:
				ev.kind = keyCtrlHome
			case ctrl && ev.kind == keyEnd:
				ev.kind = keyCtrlEnd
			}
			return ev, true
		}
		return inputEvent{}, true
	}
	switch {
	case code == '\r' || code == '\n':
		if bits != 0 {
			return inputEvent{kind: keyNewline}, true
		}
		return inputEvent{kind: keyEnter}, true
	case code == 27:
		return inputEvent{kind: keyEscape}, true
	case code == '\t':
		if shift {
			return inputEvent{kind: keyShiftTab}, true
		}
		return inputEvent{kind: keyTab}, true
	case code == 127 || code == 8:
		return inputEvent{kind: keyBackspace}, true
	case ctrl && code >= 'a' && code <= 'z':
		if ev, ok := controlByteEvent(byte(code) & 0x1f); ok {
			return ev, true
		}
		return inputEvent{}, true
	case bits&^1 == 0 && code >= 0x20 && code != 0x7f && code <= unicode.MaxRune:
		return inputEvent{kind: keyText, text: sanitizeInputText(string(rune(code)), false)}, true
	}
	return inputEvent{}, true
}

// kitty's keyboard protocol reports keypad keys and other functional keys
// with codes in Unicode's private use area.
const (
	privateUseFirst  = 0xE000
	privateUseLast   = 0xF8FF
	kittyKeypadEnter = 57414
)

// kittyKeypad maps kitty's keypad key codes to the key or text they stand for.
var kittyKeypad = map[int]inputEvent{
	57399: {kind: keyText, text: "0"}, 57400: {kind: keyText, text: "1"},
	57401: {kind: keyText, text: "2"}, 57402: {kind: keyText, text: "3"},
	57403: {kind: keyText, text: "4"}, 57404: {kind: keyText, text: "5"},
	57405: {kind: keyText, text: "6"}, 57406: {kind: keyText, text: "7"},
	57407: {kind: keyText, text: "8"}, 57408: {kind: keyText, text: "9"},
	57409: {kind: keyText, text: "."}, 57410: {kind: keyText, text: "/"},
	57411: {kind: keyText, text: "*"}, 57412: {kind: keyText, text: "-"},
	57413: {kind: keyText, text: "+"}, 57415: {kind: keyText, text: "="},
	57416: {kind: keyText, text: ","},
	57417: {kind: keyLeft}, 57418: {kind: keyRight},
	57419: {kind: keyUp}, 57420: {kind: keyDown},
	57423: {kind: keyHome}, 57424: {kind: keyEnd},
	57426: {kind: keyDelete},
}

// atoiPrefix parses the leading decimal digits of s (a sub-parameter after ':'
// is ignored), or returns 0.
func atoiPrefix(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' || n > 1<<20 {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func (e *Editor) readBracketedPasteBody() (string, error) {
	endMarker := []byte(pasteEndSeq)
	var raw []byte
	for {
		b, err := e.bufIn.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
		raw = append(raw, b)
		if bytes.HasSuffix(raw, endMarker) {
			raw = raw[:len(raw)-len(endMarker)]
			break
		}
		// Past the cap keep only a marker-sized tail after the kept prefix, so the
		// end marker is still found and later keys are not swallowed as paste body.
		if len(raw) >= maxInputBytes+len(endMarker) {
			keep := len(endMarker) - 1
			copy(raw[maxInputBytes:], raw[len(raw)-keep:])
			raw = raw[:maxInputBytes+keep]
		}
	}
	if len(raw) > maxInputBytes {
		raw = raw[:maxInputBytes]
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return sanitizeInputText(normalized, true), nil
}

// sanitizeInputText strips terminal control sequences (including ESC and OSC 52
// payloads) from typed or pasted text so pasted snippets remain clean plaintext.
func sanitizeInputText(s string, allowNewline bool) string {
	var out strings.Builder
	out.Grow(len(s))

	i := 0
	for i < len(s) {
		if s[i] == 0x1b {
			i = skipANSISequence(s, i)
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		i += w
		if r == utf8.RuneError && w == 1 {
			continue
		}
		if r == '\n' && allowNewline {
			out.WriteByte('\n')
			continue
		}
		if r == '\t' {
			out.WriteByte('\t')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}

func skipANSISequence(s string, start int) int {
	i := start + 1
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[': // CSI: ESC [ ... final byte 0x40..0x7E
		i++
		for i < len(s) {
			c := s[i]
			i++
			if c >= 0x40 && c <= 0x7e {
				break
			}
		}
	case ']': // OSC: ESC ] ... BEL (0x07) or ST (ESC \)
		i++
		for i < len(s) {
			if s[i] == 0x07 {
				i++
				break
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				i += 2
				break
			}
			i++
		}
	default:
		i++
	}
	return i
}

type editSession struct {
	editor    *Editor
	prompt    string
	transient bool
	// background marks the fullscreen input box edited during a turn: Enter
	// queues the message instead of sending it, and the pet is left out.
	background    bool
	clusters      []string
	cursor        int
	byteLen       int
	historyCursor int
	// savedDraft is the line being typed when ↑ started browsing history.
	savedDraft boxLine
	// bash is bash mode: the box holds a shell command, drawn after a "!"
	// marker, and the line sent is "!" and the command.
	bash bool
	// pastes maps the placeholders created in this edit, or carried by the
	// recalled history entry, to their text. Only these are expanded on submit,
	// so typed or pasted text that merely reads like a placeholder stays text.
	pastes      map[string]string
	draftPastes map[string]string
	// images are the images attached in this edit, in placeholder order.
	images            []attachedImage
	notice            string // drawn dim in the footer until the next key
	menuIndex         int
	menuTop           int  // first menu row shown when the menu scrolls
	menuMoved         bool // the highlight was moved with ↑/↓ since the last edit
	menuDismissed     bool
	showKeys          bool // the "?" shortcut list is open
	lastEmptyEsc      time.Time
	search            *historySearch
	done              bool // submitted or abandoned: draw no status line
	renderedCursorRow int
	frameRows         int // rows the last redraw occupied
	lastCols          int // terminal width on previous redraw for ghost-free SIGWINCH
	// queueHits are the send-now actions of the last frame, for clicks.
	queueHits []queueHit
}

func (s *editSession) handleEventLocked(ev inputEvent) (done bool, line string, err error) {
	if s.editor.pet != nil {
		s.editor.pet.keyPressed()
	}
	if ev.kind != keyEscape {
		s.lastEmptyEsc = time.Time{}
	}
	s.notice = ""
	if s.search != nil || (ev.kind == keyCtrlR && !s.transient) {
		s.lastEmptyEsc = time.Time{}
		if done := s.handleSearchKey(ev); done {
			return false, "", nil
		}
	}
	if s.showKeys {
		s.showKeys = false
		s.lastEmptyEsc = time.Time{}
		if ev.kind == keyEscape || (ev.kind == keyText && ev.text == "?") {
			s.redrawLocked(true)
			return false, "", nil
		}
	} else if ev.kind == keyText && ev.text == "?" && len(s.clusters) == 0 && !s.transient && !s.bash {
		s.showKeys = true
		s.redrawLocked(true)
		return false, "", nil
	}
	// "!" typed or pasted first into an empty box switches it to bash mode;
	// the "!" becomes the marker, not text.
	if (ev.kind == keyText || ev.kind == keyPaste) && !s.transient && !s.bash &&
		len(s.clusters) == 0 && len(s.pastes) == 0 && strings.HasPrefix(ev.text, BashPrefix) {
		s.bash = true
		ev.text = ev.text[len(BashPrefix):]
		s.resetMenu()
		if ev.text == "" {
			s.redrawLocked(true)
			return false, "", nil
		}
	}
	switch ev.kind {
	case keyText, keyPaste:
		if ev.kind == keyPaste {
			ev.text = s.collapsePasteLocked(ev.text)
		}
		if ev.text != "" {
			s.insertText(ev.text)
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyImage:
		s.attachImageLocked(ev.image)
		s.resetMenu()
		s.redrawLocked(true)
		return false, "", nil

	case keyNotice:
		s.notice = ev.text
		s.redrawLocked(true)
		return false, "", nil

	case keyBackspace:
		if s.bash && len(s.clusters) == 0 {
			s.bash = false
			s.redrawLocked(true)
			return false, "", nil
		}
		if s.cursor > 0 {
			removed := s.clusters[s.cursor-1]
			s.clusters = append(s.clusters[:s.cursor-1], s.clusters[s.cursor:]...)
			s.cursor--
			s.byteLen -= len(removed)
			s.recombineAroundCursor()
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyDelete:
		if s.cursor < len(s.clusters) {
			removed := s.clusters[s.cursor]
			s.clusters = append(s.clusters[:s.cursor], s.clusters[s.cursor+1:]...)
			s.byteLen -= len(removed)
			s.recombineAroundCursor()
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlD:
		if len(s.clusters) == 0 {
			if s.background {
				// Ends the session once the turn is over, as before the
				// box took keys during a turn.
				s.editor.queue = append(s.editor.queue, queuedLine{eof: true})
				return false, "", nil
			}
			s.abandonLocked()
			return true, "", io.EOF
		}
		if s.cursor < len(s.clusters) {
			removed := s.clusters[s.cursor]
			s.clusters = append(s.clusters[:s.cursor], s.clusters[s.cursor+1:]...)
			s.byteLen -= len(removed)
			s.recombineAroundCursor()
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlC:
		if !s.transient && (len(s.clusters) > 0 || s.bash) {
			// Everything typed goes, the pastes and images behind its
			// placeholders included, and bash mode with it.
			s.setText("", 0)
			s.bash = false
			s.pastes = nil
			s.images = nil
			s.resetMenu()
			s.historyCursor = len(s.editor.history)
			s.redrawLocked(false)
			return false, "", nil
		}
		if s.background {
			return false, "", nil
		}
		s.abandonLocked()
		return true, "", ErrInputInterrupted

	case keyLeft:
		if s.cursor > 0 {
			s.cursor--
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyRight:
		if s.cursor < len(s.clusters) {
			s.cursor++
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyHome:
		if s.cursor != 0 {
			s.cursor = 0
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyEnd:
		if s.cursor != len(s.clusters) {
			s.cursor = len(s.clusters)
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlU:
		if s.cursor > 0 {
			s.setText(strings.Join(s.clusters[s.cursor:], ""), 0)
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlK:
		if s.cursor < len(s.clusters) {
			s.setText(strings.Join(s.clusters[:s.cursor], ""), s.cursor)
			s.resetMenu()
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlW:
		s.deletePrevWord()
		s.resetMenu()
		s.redrawLocked(true)
		return false, "", nil

	case keyCtrlO:
		s.showSubagentDetailsLocked()
		return false, "", nil

	case keyCtrlT:
		s.toggleTodosLocked()
		return false, "", nil

	case keyCtrlX:
		if s.background && s.editor.markSendNowLocked(-1) {
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyCtrlL:
		if s.editor.screen.Active() {
			// The conversation stays; the screen is drawn again.
			s.editor.screen.repaint()
			s.redrawLocked(true)
			return false, "", nil
		}
		_, _ = io.WriteString(s.editor.out, "\x1b[2J\x1b[H")
		s.renderedCursorRow = 0
		s.frameRows = 0
		s.redrawLocked(true)
		return false, "", nil

	case keyUp:
		if matches := s.activeMenuItems(); len(matches) > 0 {
			if s.menuIndex > 0 {
				s.menuIndex--
			} else {
				s.menuIndex = len(matches) - 1
			}
			s.menuMoved = true
			s.redrawLocked(true)
			return false, "", nil
		}
		if fileMatches, _ := s.activeFileMenuItems(); len(fileMatches) > 0 {
			if s.menuIndex > 0 {
				s.menuIndex--
			} else {
				s.menuIndex = len(fileMatches) - 1
			}
			s.menuMoved = true
			s.redrawLocked(true)
			return false, "", nil
		}
		s.navigateHistory(-1)
		s.redrawLocked(true)
		return false, "", nil

	case keyDown:
		if matches := s.activeMenuItems(); len(matches) > 0 {
			s.menuIndex = (s.menuIndex + 1) % len(matches)
			s.menuMoved = true
			s.redrawLocked(true)
			return false, "", nil
		}
		if fileMatches, _ := s.activeFileMenuItems(); len(fileMatches) > 0 {
			s.menuIndex = (s.menuIndex + 1) % len(fileMatches)
			s.menuMoved = true
			s.redrawLocked(true)
			return false, "", nil
		}
		s.navigateHistory(1)
		s.redrawLocked(true)
		return false, "", nil

	case keyTab:
		if matches := s.activeMenuItems(); len(matches) > 0 {
			idx := min(max(0, s.menuIndex), len(matches)-1)
			// The trailing space closes the menu and leaves the cursor ready
			// for arguments, whose hint is then drawn dim after it.
			s.setText("/"+matches[idx].Name+" ", -1)
			s.resetMenu()
			s.redrawLocked(true)
			return false, "", nil
		}
		if fileMatches, span := s.activeFileMenuItems(); len(fileMatches) > 0 {
			idx := min(max(0, s.menuIndex), len(fileMatches)-1)
			s.acceptFileMentionLocked(span, fileMatches[idx])
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyShiftTab:
		if !s.transient && s.editor.onShiftTab != nil {
			if nextPrompt := s.editor.onShiftTab(); nextPrompt != "" {
				s.prompt = nextPrompt
			}
			s.redrawLocked(true)
		}
		return false, "", nil

	case keyEscape:
		if s.bash {
			s.bash = false
			s.lastEmptyEsc = time.Time{}
			s.redrawLocked(true)
			return false, "", nil
		}
		hasMenu := len(s.activeMenuItems()) > 0
		if !hasMenu {
			fileMatches, _ := s.activeFileMenuItems()
			hasMenu = len(fileMatches) > 0
		}
		if hasMenu && !s.menuDismissed {
			s.menuDismissed = true
			s.lastEmptyEsc = time.Time{}
			s.redrawLocked(false)
			return false, "", nil
		}
		if !s.transient && !s.background && len(s.clusters) == 0 && len(s.pastes) == 0 && len(s.images) == 0 {
			now := s.editor.now()
			if !s.lastEmptyEsc.IsZero() && now.Sub(s.lastEmptyEsc) <= doubleEscRewindWindow {
				s.lastEmptyEsc = time.Time{}
				s.abandonLocked()
				return true, "", ErrRewindRequested
			}
			s.lastEmptyEsc = now
			s.notice = "press esc again to rewind (or type /rewind)"
			s.redrawLocked(true)
			return false, "", nil
		}
		s.lastEmptyEsc = time.Time{}
		if !s.menuDismissed {
			s.menuDismissed = true
			s.redrawLocked(false)
		}
		return false, "", nil

	case keyNewline:
		if s.transient {
			return false, "", nil
		}
		s.insertText("\n")
		s.redrawLocked(true)
		return false, "", nil

	case keyEnter:
		// "\" right before the cursor turns Enter into a line break, which
		// works in every terminal, tmux included.
		if !s.transient && s.cursor > 0 && s.clusters[s.cursor-1] == "\\" {
			s.clusters[s.cursor-1] = "\n"
			s.recombineAroundCursor()
			s.redrawLocked(true)
			return false, "", nil
		}
		// An empty main prompt ignores Enter instead of leaving a bare "> "
		// row in the scrollback; transient prompts still accept an empty answer.
		if !s.transient && len(s.pastes) == 0 && strings.TrimSpace(strings.Join(s.clusters, "")) == "" {
			return false, "", nil
		}
		if fileMatches, span := s.activeFileMenuItems(); len(fileMatches) > 0 {
			idx := min(max(0, s.menuIndex), len(fileMatches)-1)
			s.acceptFileMentionLocked(span, fileMatches[idx])
			s.redrawLocked(true)
			return false, "", nil
		}
		// With the menu open, Enter runs the highlighted command unless the
		// typed name already is one ("/re" runs /resume, "/cost" runs /cost).
		// A name that only contains the text ("/a" in /clear) runs only when
		// picked with ↑/↓; otherwise the line is sent as typed.
		if matches := s.activeMenuItems(); len(matches) > 0 {
			text := strings.Join(s.clusters, "")
			if text == "/" {
				// A bare "/" picks nothing: the first row is /clear.
				return false, "", nil
			}
			if _, exact := s.exactCommand(text[1:]); !exact {
				hl := matches[min(max(0, s.menuIndex), len(matches)-1)]
				if s.menuMoved || strings.HasPrefix(strings.ToLower(hl.Name), strings.ToLower(text[1:])) {
					s.setText("/"+hl.Name, -1)
				}
			}
		}
		if s.background {
			s.queueLocked()
			return false, "", nil
		}
		return true, s.submitLocked(), nil
	}

	return false, "", nil
}

// queueLocked keeps the box's message for when the turn is over and empties
// the box for the next one.
func (s *editSession) queueLocked() {
	e := s.editor
	e.queue = append(e.queue, queuedLine{text: strings.Join(s.clusters, ""), bash: s.bash, pastes: s.pastes, images: s.images})
	s.setText("", 0)
	s.bash = false
	s.pastes, s.images = nil, nil
	s.resetMenu()
	s.historyCursor = len(e.history)
	s.redrawLocked(true)
}

// resetMenu shows the "/" menu again from its first row after an edit.
func (s *editSession) resetMenu() {
	s.menuDismissed = false
	s.menuIndex, s.menuTop = 0, 0
	s.menuMoved = false
}

func (s *editSession) insertText(text string) {
	if s.byteLen+len(text) > maxInputBytes {
		text = cutGraphemes(text, maxInputBytes-s.byteLen)
		if text == "" {
			return
		}
	}
	before := strings.Join(s.clusters[:s.cursor], "")
	after := strings.Join(s.clusters[s.cursor:], "")
	combined := before + text + after

	beforePlusInserted := splitGraphemes(before + text)
	all := splitGraphemes(combined)
	s.clusters = all
	s.cursor = min(len(beforePlusInserted), len(all))
	s.byteLen = len(combined)
}

func (s *editSession) recombineAroundCursor() {
	joined := strings.Join(s.clusters, "")
	before := strings.Join(s.clusters[:s.cursor], "")
	s.clusters = splitGraphemes(joined)
	s.cursor = min(len(splitGraphemes(before)), len(s.clusters))
	s.byteLen = len(joined)
}

func (s *editSession) setText(text string, cursorPos int) {
	s.clusters = splitGraphemes(text)
	s.byteLen = len(text)
	if cursorPos < 0 || cursorPos > len(s.clusters) {
		s.cursor = len(s.clusters)
	} else {
		s.cursor = cursorPos
	}
}

// boxLine is the box's text with its mode, as history and drafts keep it.
type boxLine struct {
	text string
	bash bool
}

func (s *editSession) entry() boxLine {
	return boxLine{text: strings.Join(s.clusters, ""), bash: s.bash}
}

// setEntry fills the box with text in bash mode or not; a transient prompt
// has no bash mode.
func (s *editSession) setEntry(text string, bash bool) {
	s.bash = bash && !s.transient
	s.setText(text, -1)
}

func (s *editSession) deletePrevWord() {
	if s.cursor == 0 {
		return
	}
	i := s.cursor
	for i > 0 && strings.TrimSpace(s.clusters[i-1]) == "" {
		i--
	}
	for i > 0 && strings.TrimSpace(s.clusters[i-1]) != "" {
		i--
	}
	kept := strings.Join(s.clusters[:i], "") + strings.Join(s.clusters[s.cursor:], "")
	s.setText(kept, i)
}

func (s *editSession) navigateHistory(delta int) {
	if s.transient {
		return
	}
	hist := s.editor.history
	if len(hist) == 0 {
		return
	}
	target := s.historyCursor + delta
	if target < 0 || target > len(hist) {
		return
	}
	if s.historyCursor == len(hist) {
		s.savedDraft = s.entry()
		s.draftPastes = s.pastes
	}
	s.historyCursor = target
	s.menuDismissed = true
	if target == len(hist) {
		s.setEntry(s.savedDraft.text, s.savedDraft.bash)
		s.pastes = s.draftPastes
	} else {
		s.setEntry(hist[target].text, hist[target].bash)
		s.pastes = maps.Clone(hist[target].pastes)
	}
}

// cutGraphemes returns the longest prefix of s that is at most n bytes and
// ends on a grapheme cluster boundary.
func cutGraphemes(s string, n int) string {
	end := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		_, to := g.Positions()
		if to > n {
			break
		}
		end = to
	}
	return s[:end]
}

func (e *Editor) recordHistoryLocked(line string, bash bool, pastes map[string]string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if n := len(e.history); n > 0 && e.history[n-1].text == line && e.history[n-1].bash == bash {
		return
	}
	// Only the pastes whose placeholder is still in the line can come back.
	size := len(line)
	var kept map[string]string
	for ph, text := range pastes {
		if strings.Contains(line, ph) {
			if kept == nil {
				kept = make(map[string]string)
			}
			kept[ph] = text
			size += len(text)
		}
	}
	if size > maxHistoryEntryBytes {
		return
	}
	pastes = kept
	e.history = append(e.history, historyEntry{text: line, bash: bash, pastes: pastes})
	if over := len(e.history) - maxHistoryEntries; over > 0 {
		e.history = slices.Delete(e.history, 0, over)
	}
	if e.onHistory != nil {
		e.onHistory(HistoryEntry{Text: line, Bash: bash, Pastes: maps.Clone(pastes)})
	}
}

// historySearch is an open Ctrl+R search: the query, the history index of
// the shown match (-1 for none), and the input it replaced.
type historySearch struct {
	query       []rune
	match       int
	draft       boxLine
	draftPastes map[string]string
}

// handleSearchKey runs Ctrl+R search. It returns true when it used the key;
// false means the search ended and the key goes on to the editor as usual
// (an arrow key, say, edits the accepted match).
func (s *editSession) handleSearchKey(ev inputEvent) bool {
	hist := s.editor.history
	if s.search == nil {
		s.search = &historySearch{match: -1, draft: s.entry(), draftPastes: s.pastes}
		s.searchFromNewest()
		s.redrawLocked(true)
		return true
	}
	sr := s.search
	switch ev.kind {
	case keyCtrlR:
		// With no older match the current one stays.
		if sr.match > 0 {
			s.findMatch(sr.match - 1)
		}
	case keyText:
		sr.query = append(sr.query, []rune(ev.text)...)
		s.searchFromNewest()
	case keyBackspace:
		if len(sr.query) > 0 {
			sr.query = sr.query[:len(sr.query)-1]
			s.searchFromNewest()
		}
	case keyEscape, keyCtrlC:
		s.setEntry(sr.draft.text, sr.draft.bash)
		s.pastes = sr.draftPastes
		s.search = nil
	case keyEnter, keyTab:
		// Enter keeps the match in the input to edit or send; it never sends.
		s.search = nil
		s.historyCursor = len(hist)
	default:
		s.search = nil
		s.historyCursor = len(hist)
		return false
	}
	s.redrawLocked(true)
	return true
}

// findMatch shows the newest entry at or before index from that contains the
// query (case-insensitive) and reports whether there was one; with none the
// input is left as it is.
func (s *editSession) findMatch(from int) bool {
	sr := s.search
	q := strings.ToLower(string(sr.query))
	for i := min(from, len(s.editor.history)-1); i >= 0; i-- {
		h := s.editor.history[i]
		shown := h.text
		if h.bash {
			shown = BashPrefix + shown
		}
		if strings.Contains(strings.ToLower(shown), q) {
			sr.match = i
			s.setEntry(h.text, h.bash)
			s.pastes = maps.Clone(h.pastes)
			s.menuDismissed = true
			return true
		}
	}
	return false
}

// searchFromNewest shows the newest match for the query; with none the input
// goes back to the draft the search started from.
func (s *editSession) searchFromNewest() {
	if s.findMatch(len(s.editor.history) - 1) {
		return
	}
	sr := s.search
	sr.match = -1
	s.setEntry(sr.draft.text, sr.draft.bash)
	s.pastes = sr.draftPastes
}

func (sr *historySearch) status(st Styles, width int) string {
	label := "search history"
	if len(sr.query) > 0 {
		label += ": " + TermSafe(string(sr.query))
	}
	parts := []string{label}
	if len(sr.query) > 0 && sr.match < 0 {
		parts = append(parts, "no match")
	}
	parts = append(parts, "ctrl+r older", "enter to use", "esc to cancel")
	return st.Dim(fitHint(width, "ctrl+r older", parts...))
}

// fitHint joins hint parts with " · " within width: when they do not fit,
// the part equal to drop goes first, then the line is cut with "…".
func fitHint(width int, drop string, parts ...string) string {
	line := strings.Join(parts, " · ")
	if uniseg.StringWidth(line) > width && drop != "" {
		line = strings.Join(slices.DeleteFunc(slices.Clone(parts), func(p string) bool { return p == drop }), " · ")
	}
	return ellipsize(line, max(1, width))
}

// seedHistory turns saved prompts into history entries, keeping the newest.
func seedHistory(saved []HistoryEntry) []historyEntry {
	saved = saved[max(0, len(saved)-maxHistoryEntries):]
	out := make([]historyEntry, 0, len(saved))
	for _, h := range saved {
		if strings.TrimSpace(h.Text) != "" {
			out = append(out, historyEntry{text: h.Text, bash: h.Bash, pastes: maps.Clone(h.Pastes)})
		}
	}
	return out
}

func (s *editSession) activeMenuItems() []SlashItem {
	if s.transient || s.bash || s.menuDismissed || s.editor.commands == nil {
		return nil
	}
	text := strings.Join(s.clusters, "")
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \t\n") {
		return nil
	}
	return matchSlashItems(s.editor.commands(), text[1:])
}

// matchSlashItems lists the commands whose name starts with query, then those
// that contain it elsewhere, each group in the given order. Every match is
// returned; the menu scrolls through them.
func matchSlashItems(all []SlashItem, query string) []SlashItem {
	q := strings.ToLower(query)
	var prefix, inner []SlashItem
	for _, item := range all {
		name := strings.ToLower(item.Name)
		switch {
		case strings.HasPrefix(name, q):
			prefix = append(prefix, item)
		case strings.Contains(name, q):
			inner = append(inner, item)
		}
	}
	return append(prefix, inner...)
}

// exactCommand returns the command whose name is exactly name (any case).
func (s *editSession) exactCommand(name string) (SlashItem, bool) {
	if s.editor.commands == nil || name == "" {
		return SlashItem{}, false
	}
	for _, item := range s.editor.commands() {
		if strings.EqualFold(item.Name, name) {
			return item, true
		}
	}
	return SlashItem{}, false
}

// argHintGhost is the dim argument hint drawn after the cursor while the line
// is just a known "/name" (plus spaces) that takes arguments, as in "/model ".
func (s *editSession) argHintGhost() string {
	if s.transient || s.bash || s.cursor != len(s.clusters) || len(s.clusters) < 2 || s.clusters[0] != "/" {
		return ""
	}
	text := strings.Join(s.clusters, "")
	name := strings.TrimRight(text[1:], " ")
	if strings.ContainsAny(name, " \t\n") {
		return ""
	}
	item, ok := s.exactCommand(name)
	if !ok || item.ArgHint == "" {
		return ""
	}
	if strings.HasSuffix(text, " ") {
		return TermSafe(item.ArgHint)
	}
	return " " + TermSafe(item.ArgHint)
}

// commandTokenLen returns how many clusters the leading "/name" spans when
// name matches a known command (case-insensitive, as the router parses it),
// or 0 when it does not, the line is no command, or colors are off.
func (s *editSession) commandTokenLen() int {
	if s.transient || s.bash || s.editor.commands == nil || s.editor.styles.NoColor() ||
		len(s.clusters) < 2 || s.clusters[0] != "/" {
		return 0
	}
	end := len(s.clusters)
	for i, cl := range s.clusters {
		if cl == " " || cl == "\t" || cl == "\n" {
			end = i
			break
		}
	}
	name := strings.Join(s.clusters[1:end], "")
	if name == "" {
		return 0
	}
	for _, item := range s.editor.commands() {
		if strings.EqualFold(item.Name, name) {
			return end
		}
	}
	return 0
}

// collapsePasteLocked returns a placeholder for a long paste and remembers the
// text behind it for this edit.
func (s *editSession) collapsePasteLocked(text string) string {
	lines := strings.Count(strings.TrimRight(text, "\n"), "\n") + 1
	if len(text) <= collapsePasteBytes && lines < collapsePasteLines {
		return text
	}
	s.editor.pasteCount++
	placeholder := fmt.Sprintf("[Pasted text #%d +%d lines]", s.editor.pasteCount, lines)
	if s.pastes == nil {
		s.pastes = make(map[string]string)
	}
	s.pastes[placeholder] = text
	return placeholder
}

// attachImageLocked inserts an "[Image #N]" placeholder for img at the
// cursor, or shows a notice when the message already holds the most images.
func (s *editSession) attachImageLocked(img llm.Image) {
	line := strings.Join(s.clusters, "")
	live := 0
	for _, a := range s.images {
		if strings.Contains(line, a.placeholder) {
			live++
		}
	}
	if live >= llm.MaxImagesPerMessage {
		s.notice = fmt.Sprintf("a message takes at most %d images", llm.MaxImagesPerMessage)
		return
	}
	s.editor.imageCount++
	placeholder := fmt.Sprintf("[Image #%d]", s.editor.imageCount)
	s.images = append(s.images, attachedImage{placeholder: placeholder, image: img})
	s.insertText(placeholder)
}

// resolveImageEvent turns Ctrl+V into the clipboard image (or a notice), and
// a paste that is exactly one image file path into that image. It runs
// outside the edit lock, as both read outside the terminal.
func (e *Editor) resolveImageEvent(ctx context.Context, st *editSession, ev inputEvent) inputEvent {
	switch ev.kind {
	case keyCtrlV:
		if e.pasteImage == nil {
			return ev
		}
		img, err := e.pasteImage(ctx)
		if err != nil {
			return inputEvent{kind: keyNotice, text: err.Error()}
		}
		return inputEvent{kind: keyImage, image: img}
	case keyText, keyPaste:
		if e.attachPath == nil {
			return ev
		}
		e.mu.Lock()
		searching := st.search != nil
		e.mu.Unlock()
		if searching {
			return ev
		}
		if path, ok := imagePathFromPaste(ev.text); ok {
			if img, ok := e.attachPath(path); ok {
				return inputEvent{kind: keyImage, image: img}
			}
		}
	}
	return ev
}

// imagePathFromPaste returns the path when text is exactly one absolute or
// "~/" path to an image file name, as terminals paste a dragged file: maybe
// quoted, with backslash-escaped spaces, or as a file:// URL.
func imagePathFromPaste(text string) (string, bool) {
	p := strings.TrimSpace(text)
	if p == "" || strings.ContainsAny(p, "\r\n") {
		return "", false
	}
	if len(p) >= 2 && (p[0] == '\'' || p[0] == '"') && p[len(p)-1] == p[0] {
		p = p[1 : len(p)-1]
	}
	if rest, ok := strings.CutPrefix(p, "file://"); ok {
		unescaped, err := url.PathUnescape(rest)
		if err != nil {
			return "", false
		}
		p = unescaped
	} else {
		var b strings.Builder
		for i := 0; i < len(p); i++ {
			if p[i] == '\\' && i+1 < len(p) {
				i++
			}
			b.WriteByte(p[i])
		}
		p = b.String()
	}
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~/") {
		return "", false
	}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return p, true
	}
	return "", false
}

// submitLocked ends the edit, records the line as shown (placeholders included)
// in history together with its pastes, and returns it with this edit's
// placeholders expanded. One strings.Replacer pass keeps a paste that itself
// contains a placeholder intact.
func (s *editSession) submitLocked() string {
	if !s.transient {
		// Sending a message shows the end of the conversation, where its
		// answer appears.
		s.editor.screen.jumpToBottom()
	}
	line := s.finishSubmitLocked()
	if !s.transient {
		s.editor.recordHistoryLocked(line, s.bash, s.pastes)
	}
	// Placeholders are matched in the line as shown, so a paste that happens
	// to contain "[Image #N]" cannot bring back an image the user deleted.
	s.editor.submittedImages = nil
	s.editor.submittedBash = s.bash
	for _, a := range s.images {
		if strings.Contains(line, a.placeholder) {
			s.editor.submittedImages = append(s.editor.submittedImages, a.image)
		}
	}
	return expandPastes(line, s.pastes)
}

// expandPastes puts the pasted text back in place of its placeholders in line.
func expandPastes(line string, pastes map[string]string) string {
	if len(pastes) == 0 {
		return line
	}
	pairs := make([]string, 0, 2*len(pastes))
	for placeholder, text := range pastes {
		pairs = append(pairs, placeholder, text)
	}
	return strings.NewReplacer(pairs...).Replace(line)
}

func (s *editSession) finishSubmitLocked() string {
	s.menuDismissed = true
	s.done = true
	s.redrawLocked(false)
	_, _ = io.WriteString(s.editor.out, "\r\n")
	return strings.Join(s.clusters, "")
}

func (s *editSession) clearMenuAndNewlineLocked() {
	s.menuDismissed = true
	s.done = true
	s.redrawLocked(false)
	_, _ = io.WriteString(s.editor.out, "\r\n")
}

// abandonLocked ends an edit that sends nothing (Ctrl+C or Ctrl+D on an empty
// input) and erases the input box, so no bare prompt row stays behind. A
// transient prompt keeps its row, as its question stays meaningful.
func (s *editSession) abandonLocked() {
	if s.transient {
		s.clearMenuAndNewlineLocked()
		return
	}
	s.done = true
	var frame bytes.Buffer
	s.moveToTopLocked(&frame, s.cols())
	frame.WriteString("\r\x1b[J")
	s.emitLocked(frame.Bytes(), frame.Len(), 0, 0)
	s.renderedCursorRow, s.frameRows = 0, 0
}

// showSubagentDetailsLocked answers ctrl+o. In fullscreen, or while a turn
// runs, the Activity owns the output and does it on its own goroutine, since
// it takes the output lock a waiting dialog may hold. At a classic prompt the
// input box gives way to the details printed above it, then comes back.
func (s *editSession) showSubagentDetailsLocked() {
	a := s.editor.activity
	if a == nil || s.transient {
		return
	}
	if s.background || s.editor.screen.Active() {
		go a.toggleDetails()
		return
	}
	var frame bytes.Buffer
	s.moveToTopLocked(&frame, s.cols())
	frame.WriteString("\r\x1b[J")
	frame.WriteString(strings.ReplaceAll(a.detailsText()+"\n", "\n", "\r\n"))
	s.emitLocked(frame.Bytes(), frame.Len(), 0, 0)
	s.renderedCursorRow, s.frameRows = 0, 0
	s.redrawLocked(true)
}

// toggleTodosLocked answers ctrl+t: in fullscreen it toggles the pinned
// checklist above the input box; at a classic prompt it prints the checklist
// above the box and redraws it.
func (s *editSession) toggleTodosLocked() {
	if s.transient {
		return
	}
	if s.editor.screen.Active() {
		go s.editor.screen.ToggleTodos()
		return
	}
	a := s.editor.activity
	if a == nil || s.background {
		return
	}
	var frame bytes.Buffer
	s.moveToTopLocked(&frame, s.cols())
	frame.WriteString("\r\x1b[J")
	frame.WriteString(strings.ReplaceAll(a.todosText()+"\n", "\n", "\r\n"))
	s.emitLocked(frame.Bytes(), frame.Len(), 0, 0)
	s.renderedCursorRow, s.frameRows = 0, 0
	s.redrawLocked(true)
}

// emitLocked writes a frame of the input: in classic mode where it is, in
// fullscreen into the dock under the live region. A final frame (rows 0,
// the box gone) is written as conversation there, without its first
// prefix bytes, which move up over the box drawn before.
func (s *editSession) emitLocked(frame []byte, prefix, rows, boxTop int) {
	out := s.editor.out
	if !s.transient && s.editor.screen.Active() {
		if rows == 0 {
			if writeDock(out, nil, 0, 0) {
				_, _ = out.Write(frame[prefix:])
				return
			}
		} else if writeDock(out, frame, rows, boxTop) {
			return
		}
	}
	writeLive(out, frame, rows)
}

// cols is the terminal width, or the default when it is unknown or too narrow
// to draw in.
func (s *editSession) cols() int {
	cols, _, _ := s.editor.tty.Size()
	if cols < 20 {
		return defaultTermWidth
	}
	return cols
}

// moveToTopLocked moves the cursor up to the first row of the last redraw.
func (s *editSession) moveToTopLocked(frame *bytes.Buffer, cols int) {
	upRows := s.renderedCursorRow
	if s.lastCols > 0 && cols < s.lastCols && s.frameRows > upRows {
		// Narrowing the terminal can reflow the previous pet/editor lines downward;
		// move up past the previous frame so no pet ghost stays behind.
		upRows = s.frameRows
	}
	if upRows > 0 {
		_, _ = fmt.Fprintf(frame, "\x1b[%dA", upRows)
	}
	s.lastCols = cols
}

// cellPos is a row and column of the input layout.
type cellPos struct{ row, col int }

// clusterCols is how many columns a grapheme cluster takes when drawn.
func clusterCols(cl string) int {
	if cl == "\t" {
		return tabVisualSpaces
	}
	return max(1, uniseg.StringWidth(TermSafe(cl)))
}

func isBlankCluster(cl string) bool { return cl == " " || cl == "\t" }

// wrapRows lays clusters out in rows of at most width columns, the first row
// starting at column first and later ones at indent. A row breaks at "\n",
// before a word that does not fit the rest of the row, and inside a word wider
// than a whole row; a space that does not fit hangs in the column after the
// last instead of starting the next row. It returns where each cluster is
// drawn (a "\n" sits at the end of its row) and where the cursor goes after
// the last cluster.
func wrapRows(clusters []string, first, indent, width int) ([]cellPos, cellPos) {
	pos := make([]cellPos, len(clusters))
	row, col, rowStart := 0, first, first
	next := func() { row, col, rowStart = row+1, indent, indent }
	for i, cl := range clusters {
		if cl == "\n" {
			pos[i] = cellPos{row, col}
			next()
			continue
		}
		w := clusterCols(cl)
		if isBlankCluster(cl) {
			if col+w > width && (w > 1 || col != width) {
				next()
			}
			pos[i] = cellPos{row, col}
			col += w
			continue
		}
		if col > rowStart && (i == 0 || isBlankCluster(clusters[i-1])) {
			wordW := 0
			for j := i; j < len(clusters) && clusters[j] != "\n" && !isBlankCluster(clusters[j]); j++ {
				wordW += clusterCols(clusters[j])
			}
			if col+wordW > width && wordW <= width-indent {
				next()
			}
		}
		if col+w > width && col > rowStart {
			next()
		}
		pos[i] = cellPos{row, col}
		col += w
	}
	if col > width {
		return pos, cellPos{row + 1, indent}
	}
	return pos, cellPos{row, col}
}

// wrapWords splits s into rows of at most width columns at spaces, cutting
// only words wider than a row; trailing spaces of a row are dropped.
func wrapWords(s string, width int) []string {
	clusters := splitGraphemes(s)
	pos, end := wrapRows(clusters, 0, 0, max(1, width))
	rows := make([]strings.Builder, end.row+1)
	for i, cl := range clusters {
		if cl != "\n" {
			rows[pos[i].row].WriteString(cl)
		}
	}
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = strings.TrimRight(rows[i].String(), " \t")
	}
	return out
}

// fitPlaceholder cuts the placeholder to w columns, dropping a trailing
// "(...)" aside before cutting the sentence itself.
func fitPlaceholder(ph string, w int) string {
	if uniseg.StringWidth(ph) > w && strings.HasSuffix(ph, ")") {
		if i := strings.LastIndex(ph, " ("); i > 0 {
			ph = ph[:i]
		}
	}
	return ellipsize(ph, w)
}

func (s *editSession) redrawLocked(showMenu bool) {
	cols, termRows, _ := s.editor.tty.Size()
	if cols < 20 {
		cols = defaultTermWidth
	}
	// Everything is drawn within cols-1, so no row ends in the last column
	// and makes the terminal wrap on its own.
	width := cols - 1

	var frame bytes.Buffer
	s.moveToTopLocked(&frame, cols)
	frame.WriteString("\r\x1b[J")
	prefix := frame.Len()

	row := 0
	col := 0

	// The "?" list, with the box (two rules and an empty input row) under
	// the pet: when they do not fit the terminal the pet goes, then the list
	// is cut.
	var keyLines []string
	if s.showKeys && !s.done {
		keyLines = strings.Split(FormatKeyList(s.editor.helpKeys(), width), "\n")
	}
	var petRows []string
	if pet := s.editor.pet; pet != nil && !s.done && !s.transient && !s.background && cols >= petMinCols {
		petRows = pet.visibleRows()
	}
	const box = 3
	if len(keyLines) > 0 && termRows > 0 {
		if len(petRows)+box+len(keyLines) > termRows {
			petRows = nil
		}
		if box+len(keyLines) > termRows {
			keyLines = keyLines[:max(1, termRows-box)]
		}
	}

	// The pet sits in the rows above the prompt, inside the redrawn region, so
	// the final redraw on submit (s.done) leaves it out and it never piles up
	// in the scrollback.
	if len(petRows) > 0 {
		pad := strings.Repeat(" ", cols-s.editor.pet.Width()-1)
		for _, r := range petRows {
			frame.WriteString(pad + r + "\r\n")
			row++
		}
	}
	boxTop := row

	// On final submit of a non-empty user message in interactive mode, render
	// a subtle high-contrast shaded prompt line to separate user turns visually.
	if s.done && !s.transient && len(s.clusters) > 0 && !s.editor.styles.NoColor() {
		s.drawSubmittedLocked(&frame, width, prefix)
		return
	}

	// While the user types, the input sits between two rules with the status
	// line under them, as in Claude Code. The final redraw on submit (s.done)
	// drops the box, so only "> text" stays in the scrollback.
	boxed := !s.done && !s.transient
	rule := s.editor.styles.Dim(strings.Repeat("─", max(1, width)))
	if s.bash && !s.editor.styles.NoColor() {
		// Bash mode draws the box in its own color.
		rule = sgrBash + strings.Repeat("─", max(1, width)) + sgrReset
	}
	if boxed {
		frame.WriteString(rule + "\r\n")
		row++
	}

	statusText, tone := "", ToneNormal
	if s.editor.status != nil && !s.transient {
		statusText, tone = s.editor.status()
		// The hint is for an empty input; typing hides it.
		if len(s.clusters) > 0 {
			statusText = ""
		}
	}
	if s.bash {
		statusText = BashPrefix + " bash mode · esc to exit"
	}
	if s.notice != "" {
		statusText = s.notice
	}
	tint := s.editor.styles.toneCode(tone)
	// The prompt is built by kode itself and may carry SGR styling (the dim
	// feedback prompt, for one). Those sequences go out as they are and take no
	// columns; everything else is drawn like typed text.
	rest := s.prompt
	if s.bash {
		rest = BashPrefix + " "
		if tint = ""; !s.editor.styles.NoColor() {
			tint = sgrBash
		}
	}
	frame.WriteString(tint)
	for rest != "" {
		loc := promptSGR.FindStringIndex(rest)
		text := rest
		if loc != nil {
			text = rest[:loc[0]]
		}
		for _, pcl := range splitGraphemes(text) {
			if w := clusterCols(pcl); col+w > width {
				frame.WriteString("\r\n")
				row++
				col = 0
			}
			frame.WriteString(TermSafe(pcl))
			col += clusterCols(pcl)
		}
		if loc == nil {
			break
		}
		frame.WriteString(rest[loc[0]:loc[1]])
		rest = rest[loc[1]:]
	}
	if tint != "" {
		frame.WriteString(sgrReset)
	}

	// Continuation rows of the input start under the first character after
	// the prompt, so a multi-line message reads as one block.
	indent := 0
	if col < cols/2 {
		indent = col
	}
	if len(s.clusters) == 0 && !s.transient && !s.done && (s.editor.placeholder != nil || s.bash) {
		ph := bashPlaceholder
		if !s.bash {
			ph = s.editor.placeholder()
		}
		if ph != "" && width-col > 3 {
			frame.WriteString(s.editor.styles.Dim(fitPlaceholder(TermSafe(ph), width-col)))
		}
	}

	// A leading "/name" that names a known command is drawn in the accent
	// color; like the prompt's SGR, the escapes take no columns.
	cmdLen := s.commandTokenLen()
	pos, end := wrapRows(s.clusters, col, indent, width)
	baseRow, cur := row, 0
	newRows := func(to int) {
		for ; cur < to; cur++ {
			frame.WriteString("\r\n" + strings.Repeat(" ", indent))
		}
	}
	for i, cl := range s.clusters {
		newRows(pos[i].row)
		if i == 0 && cmdLen > 0 {
			frame.WriteString(sgrAccent)
		}
		switch cl {
		case "\n":
		case "\t":
			frame.WriteString(strings.Repeat(" ", tabVisualSpaces))
		default:
			frame.WriteString(TermSafe(cl))
		}
		if i == cmdLen-1 {
			frame.WriteString(sgrReset)
		}
	}
	newRows(end.row)
	row, col = baseRow+end.row, end.col
	target := end
	if s.cursor < len(s.clusters) && !s.done {
		target = pos[s.cursor]
	}
	targetRow, targetCol := baseRow+target.row, target.col
	if ghost := s.argHintGhost(); ghost != "" && col+uniseg.StringWidth(ghost) <= width {
		frame.WriteString(s.editor.styles.Dim(ghost))
	}

	if boxed {
		frame.WriteString("\r\n" + rule)
		row++
	}
	s.queueHits = s.queueHits[:0]
	if s.background {
		// Messages sent during the turn wait under the box, each plain one
		// with its send-now action at the end of the row.
		for i, q := range s.editor.queue {
			if q.eof {
				continue
			}
			text := q.text
			if q.bash {
				text = BashPrefix + " " + text
			}
			action := ""
			switch {
			case q.now:
				action = sendingNowNote
			case q.sendable():
				action = sendNowAction
			}
			row++
			if action == "" {
				frame.WriteString("\r\n" + s.editor.styles.Dim(ellipsize("  queued: "+oneLine(text), width)))
				continue
			}
			aw := uniseg.StringWidth(action)
			head := ellipsize("  queued: "+oneLine(text), max(12, width-aw-3)) + " · "
			frame.WriteString("\r\n" + s.editor.styles.Dim(head))
			if q.now {
				frame.WriteString(s.editor.styles.Dim(action))
				continue
			}
			frame.WriteString(s.editor.styles.Accent(action))
			c0 := uniseg.StringWidth(head)
			s.queueHits = append(s.queueHits, queueHit{row: row, c0: c0, c1: c0 + aw, index: i})
		}
	}

	menuShown := false
	if showMenu {
		lines := s.menuLinesLocked(cols)
		if len(lines) == 0 {
			lines = s.fileMenuLinesLocked(cols)
		}
		if len(lines) > 0 {
			menuShown = true
			for _, ln := range lines {
				frame.WriteString("\r\n" + ln)
				row++
			}
		}
	}

	if len(keyLines) > 0 && !menuShown {
		for _, ln := range keyLines {
			frame.WriteString("\r\n")
			row++
			frame.WriteString(s.editor.styles.Dim(ln))
		}
		menuShown = true
	}
	if s.search != nil && !s.done {
		frame.WriteString("\r\n")
		row++
		frame.WriteString(s.search.status(s.editor.styles, width))
		menuShown = true
	}
	if !menuShown && !s.done {
		if footer := s.footerLine(statusText, width); footer != "" {
			frame.WriteString("\r\n")
			row++
			frame.WriteString(footer)
		}
	}

	up := row - targetRow
	if up > 0 {
		_, _ = fmt.Fprintf(&frame, "\x1b[%dA", up)
	}
	frame.WriteByte('\r')
	if targetCol > 0 {
		_, _ = fmt.Fprintf(&frame, "\x1b[%dC", targetCol)
	}

	s.renderedCursorRow = targetRow
	s.frameRows = row + 1
	live := s.frameRows
	if s.done {
		live = 0
	}
	s.emitLocked(frame.Bytes(), prefix, live, boxTop)
}

// drawSubmittedLocked draws the sent line shaded, wrapped at word boundaries
// within width, each row under the text after "> ", and writes the frame.
func (s *editSession) drawSubmittedLocked(frame *bytes.Buffer, width, prefix int) {
	lead := strings.TrimSpace(s.prompt)
	if s.bash {
		lead = BashPrefix
	}
	if lead != "" {
		lead += " "
	}
	leadW := uniseg.StringWidth(lead)
	cont := strings.Repeat(" ", leadW)
	// One shaded space pads each side of a row.
	rows := wrapWords(strings.Join(s.clusters, ""), max(10, width-leadW-2))
	for i, ln := range rows {
		prefix := lead
		if i > 0 {
			frame.WriteString("\r\n")
			prefix = cont
		}
		frame.WriteString(s.editor.styles.UserPrompt(" " + prefix + ln + " "))
	}
	s.renderedCursorRow = len(rows) - 1
	s.frameRows = len(rows)
	s.emitLocked(frame.Bytes(), prefix, 0, 0)
}

// menuLinesLocked lays out the "/" menu rows under the input, scrolled so the
// highlighted row stays in view, and the position line when it scrolls.
func (s *editSession) menuLinesLocked(cols int) []string {
	matches := s.activeMenuItems()
	if len(matches) == 0 {
		return nil
	}
	if s.menuIndex >= len(matches) {
		s.menuIndex = 0
	}
	nameW := slashNameCols(s.editor.commands(), SlashItem.menuLabel, min(maxSlashNameCols, cols/2))
	visible := min(len(matches), maxMenuVisible)
	// The window moves only when the highlight would leave it.
	if s.menuIndex < s.menuTop {
		s.menuTop = s.menuIndex
	}
	if s.menuIndex >= s.menuTop+visible {
		s.menuTop = s.menuIndex - visible + 1
	}
	s.menuTop = min(max(0, s.menuTop), len(matches)-visible)
	lines := make([]string, 0, visible+1)
	for i := s.menuTop; i < s.menuTop+visible; i++ {
		m := matches[i]
		label := ellipsize(m.menuLabel(), nameW-2)
		pad := strings.Repeat(" ", nameW-uniseg.StringWidth(label))
		desc := ""
		if descW := cols - 1 - 2 - nameW; descW > 1 {
			desc = ellipsize(strings.Join(strings.Fields(TermSafe(m.Description)), " "), descW)
		}
		// Same look as the session picker: the highlighted row in the
		// accent color, other rows with the name plain and the
		// description dim.
		if i == s.menuIndex {
			lines = append(lines, s.editor.styles.Accent("› "+label+pad+desc))
		} else {
			lines = append(lines, "  "+label+pad+s.editor.styles.Dim(desc))
		}
	}
	if len(matches) > visible {
		hint := fitHint(cols-3, "↑/↓ to scroll",
			fmt.Sprintf("%d/%d", s.menuIndex+1, len(matches)), "↑/↓ to scroll", "tab to complete", "enter to run")
		lines = append(lines, s.editor.styles.Dim("  "+hint))
	}
	return lines
}

// footerLine is the row under the input: the hint at the left, the mode and
// its detail at the right. When both do not fit, the detail goes first, then
// the hint.
func (s *editSession) footerLine(left string, width int) string {
	st := s.editor.styles
	mode, tone, detail := "", ToneNormal, ""
	if s.editor.footer != nil && !s.transient {
		mode, tone, detail = s.editor.footer()
	}
	left, mode, detail = TermSafe(left), TermSafe(mode), TermSafe(detail)
	if left == "" && mode == "" {
		return ""
	}
	rightText := mode
	if detail != "" {
		rightText += " · " + detail
	}
	lw, rw := uniseg.StringWidth(left), uniseg.StringWidth(rightText)
	if left != "" && s.editor.screen.Active() {
		// Fullscreen owns scrolling; say how when there is room.
		if more := left + " · pgup to scroll"; uniseg.StringWidth(more)+rw+2 <= width {
			left, lw = more, uniseg.StringWidth(more)
		}
	}
	if mode != "" && lw+rw+2 > width && detail != "" {
		detail, rightText = "", mode
		rw = uniseg.StringWidth(rightText)
	}
	if lw+rw+2 > width {
		left, lw = "", 0
	}
	if mode == "" || rw >= width {
		return st.Dim(truncateCells(left, width))
	}
	right := st.Status(mode, tone)
	if tone == ToneNormal {
		right = mode
	}
	if detail != "" {
		right += st.Dim(" · " + detail)
	}
	return st.Dim(left) + strings.Repeat(" ", width-lw-rw) + right
}

func splitGraphemes(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		out = append(out, g.Str())
	}
	return out
}

// dialogShownLocked runs once a dialog's first frame is drawn: the frame is
// painted, then keys typed before it are dropped, so none can answer it.
func (e *Editor) dialogShownLocked() {
	e.screen.paintNow()
	_ = e.discardTypeaheadLocked()
}

// discardTypeaheadLocked drops unread input from the OS terminal queue, then
// from kode's own buffers, and returns how many keys it dropped. The OS queue
// goes first: draining the reader goroutine first would let it pull the OS
// queue into a fresh chunk.
func (e *Editor) discardTypeaheadLocked() int {
	n := e.tty.FlushInput()
	var dropped []byte
	if buffered := e.bufIn.Buffered(); buffered > 0 {
		peek, _ := e.bufIn.Peek(buffered)
		dropped = append(dropped, peek...)
		_, _ = e.bufIn.Discard(buffered)
	}
	dropped = append(dropped, e.src.discard()...)
	return n + utf8.RuneCount(dropped)
}

func truncateCells(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		cl := g.Str()
		w := max(1, uniseg.StringWidth(cl))
		if used+w > maxCols {
			break
		}
		b.WriteString(cl)
		used += w
	}
	return b.String()
}
