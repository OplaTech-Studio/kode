package ui

import (
	"bytes"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// maxScreenLines bounds the conversation the fullscreen renderer keeps;
	// older lines are dropped.
	maxScreenLines = 10_000
	// maxDockLines bounds the input box frame.
	maxDockLines = 1000
	// frameInterval coalesces redraws: at most one frame per interval.
	frameInterval = 16 * time.Millisecond
	// wheelLines is how far one notch of the mouse wheel scrolls.
	wheelLines = 3

	// Autowrap is off in the alternate screen: a row the terminal measures
	// wider than kode did is cut instead of spilling into the row below.
	// Mouse reports: clicks and the wheel (1000), motion while a button is
	// held, for selecting (1002), in the SGR encoding (1006). Pastes are
	// marked (2004) all the time, as the input box takes keys during a turn.
	altScreenOn  = "\x1b[?1049h"
	altScreenOff = "\x1b[?1049l"
	// Shift+Enter is told from Enter during a turn, too: tmux and others report it only on
	// demand. Ctrl+C stays a byte, which the kernel makes a signal of.
	keepShiftEnter = "\x1b[>4;1m"
	dropShiftEnter = "\x1b[>4m"
	enterAltScreen = altScreenOn + keepShiftEnter + "\x1b[?1000h\x1b[?1006h\x1b[?1002h\x1b[?7l\x1b[H\x1b[2J" + enablePasteANSI
	leaveAltScreen = dropShiftEnter + disablePasteANSI + "\x1b[?1002l\x1b[?1006l\x1b[?1000l\x1b[?2026l\x1b[0m\x1b[?7h\x1b[?25h" + altScreenOff
	syncStart      = "\x1b[?2026h"
	syncEnd        = "\x1b[?2026l"
	sgrPill        = "\x1b[0;30;48;2;94;219;184m"
)

// pillStyle is the style of sgrPill in a cell.
var pillStyle = cellStyle{fg: colorIndexed, bg: colorRGB | 0x5edbb8}

// cbreaker is a Terminal that can stop line buffering and echo while keeping
// Ctrl+C as a signal, so mouse reports arrive while no prompt reads input.
type cbreaker interface {
	MakeCbreak() (restore func(), err error)
}

// stateSaver is a Terminal that can record its current mode and put it back,
// which is how a suspended fullscreen session finds its mode again.
type stateSaver interface {
	SaveState() (restore func(), err error)
}

// Screen is kode's terminal output. In inline (classic) mode it passes every
// byte straight through. In fullscreen mode it switches to the alternate
// screen and owns scrolling: kode's output stream feeds a vt, and a
// compositor paints the visible part of it: the conversation, the live
// region (spinner, sub-agent blocks) right under its last line, and the input
// box (the dock) pinned at the bottom, with a "jump to bottom" pill while the
// view is scrolled up. A question or dialog, which hides the input box, is
// drawn at the bottom in its place.
type Screen struct {
	out    io.Writer
	tty    Terminal
	styles Styles

	mu    sync.Mutex
	on    bool
	light bool // the terminal has a light background
	// onFlag mirrors on for restore, which may run without the lock.
	onFlag atomic.Bool
	// page is the one that is drawn. While paged, other is a second one, and
	// flipped says that the conversation is that one.
	page
	other    page
	paged    bool
	flipped  bool
	pageText string // what the page over the conversation holds
	// pagePinned keeps the second page in front without an input box too.
	pagePinned bool
	// dock holds the input box frame, drawn under the live region in
	// dockRows rows, the box itself from row dockBoxTop (the pet is above).
	dock       *vt
	dockRows   int
	dockUp     int // how many of its rows are out of sight below, as the cursor is above
	dockBoxTop int
	cols       int
	rows       int
	left       int      // the blank columns before each row
	prev       []string // the rows the last frame drew
	// dialog says that a dialog stands in the live region. frame is what it has drawn there, in
	// frameRows rows of a window of frameCols, nil when the cursor was moved within it, and behind what is
	// to be printed above it.
	dialog    bool
	frame     []byte
	frameRows int
	frameCols int
	behind    []byte
	pill      pillRect
	timer     *time.Timer
	// restoreIO puts back the terminal mode fullscreen found; it is atomic
	// so restore can run it without the lock.
	restoreIO   atomic.Pointer[func()]
	stopSignals func()
	// onResize redraws the input box after a resize; it runs without the lock.
	onResize func()
	// onDockPress takes a click in the input box, at its frame row and
	// column; it runs without the lock.
	onFold func(link string) // opens the text behind a line that was clicked
	// pointers says that the terminal can show other pointers; pointer is the one it
	// shows, "" for its own.
	pointers    bool
	pointer     string
	onDockPress func(row, col int)
	// stop suspends the process until it is continued (Ctrl+Z), which
	// canStop allows only when a shell can continue it; tests replace both.
	// Nothing is drawn while suspended.
	stop      func()
	canStop   func() bool
	suspended bool

	// sel is the mouse selection; clicks counts presses on one cell in a
	// row, for double and triple clicks. toast is a short notice drawn on
	// the bottom row until toastTimer clears it. copyText writes the system
	// clipboard. now is the clock (tests replace it).
	sel              selection
	clicks           int
	lastPress        time.Time
	lastPressAt      selPoint
	toast            string
	toastTimer       *time.Timer
	copyText         func(text string) error
	now              func() time.Time
	bell             atomic.Bool
	notify, progress atomic.Bool
	turnOver         chan struct{} // closed when the turn that the bar follows is over
	waiting          bool

	// banner follows the welcome banner's mascot in classic mode (in
	// fullscreen its vt rows are tagged); intro is its greeting while it
	// plays, and introBuf a row being drawn with it.
	banner   classicBanner
	intro    *bannerIntro
	introBuf []cell

	// images are those that the terminal has for the cells of the conversation, and
	// imageKnown says that it had the one that the stream has begun to send.
	images     []sentImage
	imageKnown bool

	// plotMu guards the plots that a drag can turn, and the one that it turns.
	plotMu       sync.Mutex
	plots        []*shownPlot
	plotsHere    []uint32 // the numbers of those in this conversation
	turning      *shownPlot
	turnX, turnY int
	drawing      bool

	// overlay, while overlayOn, is a view that takes the whole screen (the
	// memory graph): its rows are drawn instead of the conversation, the
	// live region and the input box, which come back when it is cleared.
	overlay    []string
	overlayOn  bool
	overlayBuf bytes.Buffer

	// todos holds the main agent's checklist, pinned above the input box
	// while a turn runs (unless hidden with ctrl+t) or when toggled idle.
	todos        []TodoItem
	turnRunning  bool
	todoHideTurn bool
	todoShowIdle bool
	// todoOld marks a checklist that was all done before the running turn: it
	// is about something else, so it stays away until it changes.
	todoOld bool

	// debugPause holds the active debugger pause location and top locals,
	// pinned above the input box while paused at a breakpoint or step.
	debugPause DebugPauseState
	goal       *GoalState
	startAt    int // see showFrom; the row after it, 0 for none
	started    started
	blocks     map[uint32]layBlock // those of the conversation, by their numbers
	lastBlock  uint32
	wipe       bool    // the terminal may still show what no longer fits
	finder     *finder // the open search of ctrl+f, or nil
}

// pillRect is where the pill was drawn: row and columns [c0, c1), 0-based.
type pillRect struct {
	shown       bool
	row, c0, c1 int
}

// NewScreen writes to out, the terminal tty belongs to.
func NewScreen(out io.Writer, tty Terminal, styles Styles) *Screen {
	return &Screen{out: out, tty: tty, styles: styles, stop: stopProcess, canStop: jobControlled, now: time.Now}
}

// Active reports whether fullscreen mode is on.
func (s *Screen) Active() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on
}

func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		s.passLocked(p)
		return len(p), nil
	}
	defer s.onConversationLocked()()
	s.feedLocked(p)
	return len(p), nil
}

// ClearConversation empties the fullscreen conversation view, so a caller can
// print a shortened conversation again (after /rewind). It reports false, and
// does nothing, when fullscreen is off: a classic terminal keeps its
// scrollback.
func (s *Screen) ClearConversation() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return false
	}
	defer s.onConversationLocked()()
	s.syncSizeLocked()
	s.newConversationLocked()
	s.live, s.follow, s.topAbs, s.newBlocks, s.lastTool, s.prev = 0, true, 0, 0, false, nil
	s.sel = selection{}
	s.forgetPlaces()
	s.scheduleLocked()
	return true
}

// writeLive writes a frame of the live region and records that it now takes
// rows rows at the bottom (0 once it is gone or settled into the
// conversation). A cursor-up in the frame stops at the top of the previous
// frame, so a redraw can never erase conversation above it.
func (s *Screen) writeLive(p []byte, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame, s.frameRows = nil, rows
	if !s.on {
		s.passLocked(p)
		return
	}
	defer s.onConversationLocked()()
	s.feedLocked(p)
	s.live = rows
	s.scheduleLocked()
}

// feedLocked writes p to the vt at the terminal's current size. Rows above
// the reach of p's cursor movements are frozen first.
func (s *Screen) feedLocked(p []byte) {
	s.syncSizeLocked()
	t := s.vt
	t.upLimit = t.screenTop()
	if s.live > 0 {
		t.upLimit = max(0, len(t.lines)-s.live)
	}
	t.freeze(t.upLimit)
	t.write(p)
	s.scheduleLocked()
}

// writeDock replaces the input box frame with p, rows rows tall, the box
// starting at row boxTop; rows 0 hides it. It reports false when fullscreen
// is off and nothing was drawn.
func (s *Screen) writeDock(p []byte, rows, boxTop int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return false
	}
	s.syncSizeLocked()
	s.dock.reset()
	if rows > 0 {
		s.dock.write(p)
	}
	s.dockRows, s.dockBoxTop = max(0, rows), boxTop
	s.startLocked()
	s.placePageLocked()
	s.scheduleLocked()
	return true
}

// writeLive sends a live-region frame to w, telling a Screen its height.
func writeLive(w io.Writer, p []byte, rows int) {
	if s, ok := w.(*Screen); ok {
		s.writeLive(p, rows)
		return
	}
	_, _ = w.Write(p)
}

// writeDock sends an input box frame to the fullscreen Screen behind w and
// reports whether there was one to take it.
func writeDock(w io.Writer, p []byte, rows, boxTop int) bool {
	s, ok := w.(*Screen)
	return ok && s.writeDock(p, rows, boxTop)
}

// markBlock tells a fullscreen Screen behind w that a conversation block
// starts, for the pill's "N new messages". Consecutive tool lines are one block.
func markBlock(w io.Writer, tool bool) {
	s, ok := w.(*Screen)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.onConversationLocked()()
	if !s.on || (tool && s.lastTool) {
		return
	}
	s.lastTool = tool
	if !s.follow {
		s.newBlocks++
		s.scheduleLocked()
	}
}

// setOnResize registers fn to redraw the input box after a resize.
func (s *Screen) setOnResize(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onResize = fn
}

// setOnPress registers what takes clicks in the input box, and those on a line of the
// conversation that stands for a longer text.
func (s *Screen) setOnPress(dock func(row, col int), fold func(link string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onDockPress, s.onFold = dock, fold
}

// dockPointLocked is the input box frame row and column under the 1-based
// screen position x, y; ok is false outside the input box.
func (s *Screen) dockPointLocked(x, y int) (row, col int, ok bool) {
	g := s.layoutLocked()
	top := s.rows - g.d
	if g.d == 0 || y-1 < top || y-1 >= s.rows {
		return 0, 0, false
	}
	return s.dockFirstLocked(g.d) + y - 1 - top, x - 1, true
}

// dockFirstLocked is the first row of the input box frame that shows when only d of
// its rows fit: the last ones, or those around the cursor while it is above them.
func (s *Screen) dockFirstLocked(d int) int {
	end, row := s.dockRows-d, s.dock.row
	first := min(max(end-s.dockUp, row-d/2), row-1)
	first = min(max(first, 0), end)
	s.dockUp = end - first
	return first
}

// SetTodos updates the main agent's checklist for the pinned fullscreen view.
func (s *Screen) SetTodos(items []TodoItem) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.todos, s.todoOld = slices.Clone(items), false
	if len(s.todos) == 0 {
		s.todoShowIdle = false
	}
	if s.on {
		s.scheduleLocked()
	}
}

// Todos returns a copy of the checklist currently held by the screen.
func (s *Screen) Todos() []TodoItem {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.todos)
}

// SetTurnRunning marks whether a turn is in progress so the checklist pins
// above the input box while running and unpins when finished.
func (s *Screen) SetTurnRunning(running bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turnRunning == running {
		return
	}
	s.turnRunning = running
	if s.turnOver != nil {
		close(s.turnOver)
		s.turnOver = nil
	}
	if running && s.progress.Load() {
		s.turnOver = make(chan struct{})
		go s.followTurn(s.turnOver)
	}
	if running {
		s.todoShowIdle = false
		s.todoOld = todoCompletedCount(s.todos) == len(s.todos)
	}
	if s.on {
		s.scheduleLocked()
	}
}

// noTodosNote is what ctrl+t says without a checklist.
const noTodosNote = "no todos in this session"

// ToggleTodos toggles the pinned checklist visibility (ctrl+t).
func (s *Screen) ToggleTodos() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.on {
		s.mu.Unlock()
		return
	}
	if len(s.todos) == 0 {
		s.mu.Unlock()
		s.showToast(noTodosNote)
		return
	}
	if s.turnRunning {
		s.todoHideTurn = !s.todoHideTurn && !s.todoOld
		s.todoOld = false
	} else {
		s.todoShowIdle = !s.todoShowIdle
		if s.todoShowIdle {
			s.todoHideTurn = false
		}
	}
	s.scheduleLocked()
	s.mu.Unlock()
}

// showTodosIdle shows or hides the checklist while no turn runs.
func (s *Screen) showTodosIdle(show bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.todoShowIdle = show && len(s.todos) > 0; s.on {
		s.scheduleLocked()
	}
}

func (s *Screen) todosVisibleLocked() bool {
	if len(s.todos) == 0 {
		return false
	}
	if s.turnRunning {
		return !s.todoHideTurn && !s.todoOld
	}
	return s.todoShowIdle
}

func (s *Screen) pinnedTodoRowsLocked(avail int) []string {
	if !s.todosVisibleLocked() || avail < 2 {
		return nil
	}
	return PinnedTodoRows(s.todos, s.styles, s.cols, min(maxPinnedTodoRows, avail))
}

// SetDebugPause updates the paused debugger block pinned above the input box.
// Passing Paused=false clears the block immediately.
func (s *Screen) SetDebugPause(st DebugPauseState) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if equalDebugPauseState(s.debugPause, st) {
		return
	}
	s.debugPause = cloneDebugPauseState(st)
	if s.on {
		s.scheduleLocked()
	}
}

// DebugPause returns a copy of the current paused debugger state held by the screen.
func (s *Screen) DebugPause() DebugPauseState {
	if s == nil {
		return DebugPauseState{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneDebugPauseState(s.debugPause)
}

func (s *Screen) pinnedDebugRowsLocked(avail int) []string {
	if !s.debugPause.Paused || avail < 2 {
		return nil
	}
	return PinnedDebugRows(s.debugPause, s.styles, s.cols, min(maxPinnedDebugRows, avail))
}

func (s *Screen) pinnedRowsLocked(avail int) []string {
	if avail < 2 || s.flipped {
		return nil
	}
	goalRows := pinnedGoalRows(s.goal, s.styles, s.cols, s.now())
	debugRows := s.pinnedDebugRowsLocked(avail - len(goalRows))
	return slices.Concat(debugRows, s.pinnedTodoRowsLocked(avail-len(goalRows)-len(debugRows)), goalRows)
}

func (s *Screen) newConversationLocked() {
	s.blocks = map[uint32]layBlock{}
	s.vt = newVT(s.cols, s.rows, maxScreenLines)
	s.vt.passthrough, s.vt.blocks = s.passOnLocked, s.blocks
}

// enter switches to the alternate screen with mouse reporting and starts an
// empty conversation view.
func (s *Screen) enter() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on {
		return nil
	}
	if cb, ok := s.tty.(cbreaker); ok {
		restore, err := cb.MakeCbreak()
		if err != nil {
			return err
		}
		s.restoreIO.Store(&restore)
	}
	// The normal screen keeps the mascot as it is now; the conversation
	// view starts without it.
	s.stopIntroLocked()
	s.banner = classicBanner{}
	s.keepMargin(true)
	s.cols, s.rows = s.size()
	s.takeMarginLocked()
	s.newConversationLocked()
	s.dock = newVT(s.cols, s.rows, maxDockLines)
	s.forgetPlaces()
	s.on, s.live, s.follow, s.newBlocks, s.lastTool, s.prev = true, 0, true, 0, false, nil
	s.dockRows, s.dockBoxTop = 0, 0
	s.onFlag.Store(true)
	s.images = nil
	_, _ = io.WriteString(s.out, enterAltScreen+s.hoverOnLocked())
	s.watchSignalsLocked()
	s.renderLocked()
	return nil
}

// exit leaves the alternate screen and prints the conversation into the
// normal screen, so it stays in the terminal's scrollback.
func (s *Screen) exit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exitLocked()
}

func (s *Screen) exitLocked() {
	if !s.on {
		return
	}
	s.dropIntroLocked()
	s.dropFinderLocked()
	s.closePageLocked()
	s.on = false
	s.onFlag.Store(false)
	s.keepMargin(false)
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.stopSignals != nil {
		s.stopSignals()
		s.stopSignals = nil
	}
	if s.toastTimer != nil {
		s.toastTimer.Stop()
		s.toastTimer = nil
	}
	s.sel, s.toast = selection{}, ""
	_, _ = io.WriteString(s.out, s.hoverOffLocked()+leaveAltScreen)
	s.sendImagesLocked() // for the rows that follow
	var b bytes.Buffer
	t := s.vt
	if t.dropped > 0 {
		b.WriteString("  " + s.styles.Dim("… "+FormatInt(t.dropped)+" earlier lines not shown (/export writes the conversation to a file)") + "\r\n")
	}
	for r := 0; r <= t.row && r < len(t.lines); r++ {
		t.renderRow(&b, r, t.lineLen(r))
		if r < t.row {
			b.WriteString("\r\n")
		}
	}
	b.WriteByte('\r')
	if t.col > 0 {
		b.WriteString("\x1b[" + strconv.Itoa(t.col) + "C")
	}
	_, _ = s.out.Write(b.Bytes())
	if f := s.restoreIO.Swap(nil); f != nil {
		(*f)()
	}
	// The mascot may be among the rows just printed: classic follows it
	// from there.
	s.banner = classicBanner{}
	for r := min(t.row, len(t.lines)-1); r >= 0; r-- {
		if a := t.lines[r].art; a != 0 {
			cols, rows := s.size()
			below := t.row - r
			s.banner = classicBanner{on: true, arts: int(a), row: below, col: t.col, bottom: below, peak: below, cols: cols, rows: rows, lineRows: 1}
			break
		}
	}
	s.vt, s.dock, s.dockRows, s.blocks = nil, nil, 0, nil
}

// restore puts the terminal back after a panic: seq (an open prompt's mode
// resets) is written, rawRestore (its raw mode) undone, then fullscreen is
// left, which restores the terminal mode it found. When another goroutine
// holds the lock, perhaps the one that panicked, it does the same without it.
func (s *Screen) restore(seq string, rawRestore func()) {
	locked := s.mu.TryLock()
	if locked {
		defer s.mu.Unlock()
	}
	if seq != "" {
		_, _ = io.WriteString(s.out, seq)
	}
	if rawRestore != nil {
		rawRestore()
	}
	if !locked {
		if s.onFlag.Load() {
			_, _ = io.WriteString(s.out, s.hoverOffLocked()+leaveAltScreen)
		}
		if f := s.restoreIO.Swap(nil); f != nil {
			(*f)()
		}
		return
	}
	s.exitLocked()
}

// watchSignalsLocked handles terminal resizes and Ctrl+Z while fullscreen is
// on. It is the only SIGWINCH watcher then: the input box is redrawn through
// onResize after the vt took the new size.
func (s *Screen) watchSignalsLocked() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGWINCH, syscall.SIGTSTP)
	stop := make(chan struct{})
	go func() {
		defer crash.Recover()
		for {
			select {
			case <-stop:
				return
			case sig := <-ch:
				if sig == syscall.SIGTSTP {
					s.suspend()
					continue
				}
				s.resized()
			}
		}
	}()
	s.stopSignals = func() {
		signal.Stop(ch)
		close(stop)
	}
}

// resized redraws everything at the new size, then the input box.
func (s *Screen) resized() {
	if hook := s.repaintAll(); hook != nil {
		hook()
	}
}

// repaintAll returns what is to be called once the lock is free.
func (s *Screen) repaintAll() (hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return nil
	}
	s.prev = nil
	s.renderLocked()
	return s.onResize
}

// suspend handles Ctrl+Z: it leaves the alternate screen and puts the
// terminal mode back, stops the process like a shell job, and when the job
// is continued enters fullscreen again and repaints every row.
func (s *Screen) suspend() {
	if !s.canStop() {
		return
	}
	s.mu.Lock()
	if !s.on {
		s.mu.Unlock()
		return
	}
	s.suspended = true
	var back func()
	if sv, ok := s.tty.(stateSaver); ok {
		back, _ = sv.SaveState()
	}
	_, _ = io.WriteString(s.out, s.hoverOffLocked()+disableKeysANSI+leaveAltScreen)
	if f := s.restoreIO.Load(); f != nil {
		(*f)()
	}
	s.mu.Unlock()

	s.stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.suspended = false
	if !s.on {
		return
	}
	if back != nil {
		back()
	}
	_, _ = io.WriteString(s.out, enterAltScreen+s.hoverOnLocked())
	s.sendImagesLocked()
	s.prev = nil
	s.renderLocked()
}

// pause leaves the alternate screen and puts back the terminal mode
// fullscreen found, so another program can use the terminal; the returned
// func enters fullscreen again and repaints every row. With fullscreen off
// both do nothing.
func (s *Screen) pause() (resume func()) {
	if s == nil {
		return func() { /* there is no screen to pause */ }
	}
	s.mu.Lock()
	if !s.on {
		s.mu.Unlock()
		return func() { /* fullscreen is off, so the terminal was never left */ }
	}
	s.suspended = true
	s.keepMargin(false) // who has the terminal meanwhile draws in all of it
	var back func()
	if sv, ok := s.tty.(stateSaver); ok {
		back, _ = sv.SaveState()
	}
	_, _ = io.WriteString(s.out, s.hoverOffLocked()+leaveAltScreen)
	if f := s.restoreIO.Load(); f != nil {
		(*f)()
	}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.suspended = false
		if !s.on {
			return
		}
		if back != nil {
			back()
		}
		s.keepMargin(true)
		_, _ = io.WriteString(s.out, enterAltScreen+s.hoverOnLocked())
		s.sendImagesLocked()
		s.prev = nil
		s.renderLocked()
	}
}

// stopProcess stops kode's process group, as the terminal's Ctrl+Z would
// have, and returns once it is continued. It sends SIGSTOP: a SIGTSTP kode
// sends itself is taken by the Go runtime's handler and stops nothing.
func stopProcess() {
	cont := make(chan os.Signal, 1)
	signal.Notify(cont, syscall.SIGCONT)
	defer signal.Stop(cont)
	if err := syscall.Kill(0, syscall.SIGSTOP); err != nil {
		return
	}
	select {
	case <-cont:
	case <-time.After(time.Second):
	}
}

// jobControlled reports whether a shell can continue kode once stopped: its
// parent is in the same session, in another process group. Otherwise (kode
// leads its own session, say) a stop would be for good, and Ctrl+Z does
// nothing.
func jobControlled() bool {
	ppid := unix.Getppid()
	ppg, err := unix.Getpgid(ppid)
	if err != nil || ppg == unix.Getpgrp() {
		return false
	}
	psid, err := unix.Getsid(ppid)
	if err != nil {
		return false
	}
	sid, err := unix.Getsid(0)
	return err == nil && psid == sid
}

// indenter is a Terminal that can keep a margin free on both sides, see OSTerminal.
type indenter interface {
	setIndent(on bool)
	indent() int
}

func (s *Screen) keepMargin(on bool) {
	if in, ok := s.tty.(indenter); ok {
		in.setIndent(on)
	}
}

// size is that of the terminal now. It changes nothing in s, so whoever lays something out
// may ask without the lock.
func (s *Screen) size() (int, int) {
	cols, rows, _ := s.tty.Size()
	cols = drawnCols(cols)
	return cols, max(2, rows)
}

// takeMarginLocked takes the margin, which goes with the width.
func (s *Screen) takeMarginLocked() {
	if in, ok := s.tty.(indenter); ok {
		s.left = in.indent()
	}
}

// syncSizeLocked gives the vt the terminal's current size before anything
// is written or drawn, so text is laid out at the width its writer measured.
// A new width reflows the conversation.
func (s *Screen) syncSizeLocked() {
	cols, rows := s.size()
	s.takeMarginLocked()
	if cols == s.cols && rows == s.rows {
		return
	}
	if cols != s.cols {
		s.sel = selection{} // its cells move in a reflow
	}
	// Terminal.app lets what no longer fits flow back into the rows that are drawn then.
	// The images that a terminal has may go with all else, so it is not for those.
	s.wipe = s.wipe || cols < s.cols && len(s.images) == 0
	s.resize(cols, rows)
	if s.paged && s.other.vt != nil {
		s.other.resize(cols, rows)
	}
	s.dock.width, s.dock.height = cols, rows
	s.cols, s.rows = cols, rows
	s.prev = nil
}

// scheduleLocked asks for a frame within frameInterval; changes until then
// share it.
func (s *Screen) scheduleLocked() {
	if s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(frameInterval, func() {
		defer crash.Recover()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.timer = nil
		if s.on {
			s.renderLocked()
		}
	})
}

// paintNow draws the pending frame at once, so what was just written is on
// the terminal before the caller goes on.
func (s *Screen) paintNow() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.renderLocked()
}

// repaint draws every row again on the next frame, as Ctrl+L does.
func (s *Screen) repaint() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prev = nil
	if s.on {
		s.scheduleLocked()
	}
}

// layout is the frame geometry: the vt holds total lines, the last live of
// them form the live region, of which the last l rows fit on screen above
// the t pinned todo rows and d dock rows, under v viewport rows; c lines are conversation.
// gap is a blank row between that and a question in the live region.
type layout struct{ total, live, l, t, d, v, c, gap int }

func (s *Screen) layoutLocked() layout {
	t := s.vt
	total := len(t.lines)
	live := min(s.live, total)
	c := total - live
	if live == 0 && c > 0 && t.row == c-1 && t.col == 0 && t.lineLen(c-1) == 0 {
		// The empty row the cursor waits on is where the next block goes,
		// not a row of the conversation.
		c--
	}
	d := min(s.dockRows, s.rows)
	l := min(live, s.rows-d)
	rem := s.rows - d - l
	todoRows, gap := 0, 0
	if (s.dockRows > 0 || live == 0) && rem >= 5 {
		todoRows = len(s.pinnedUnderLocked(rem-3, lastRow(total, l, c)))
	}
	if s.dialog && l > 0 && d == 0 && rem > 1 && s.writtenLocked(c-1) {
		gap = 1
	}
	return layout{total: total, live: live, l: l, t: todoRows, d: d, v: rem - todoRows - gap, c: c, gap: gap}
}

// lastRow is the line above what is pinned over the input box.
func lastRow(total, l, c int) int {
	if l > 0 {
		return total - 1
	}
	return c - 1
}

// writtenLocked reports whether line r has text at the left, and not the pet alone.
func (s *Screen) writtenLocked(r int) bool {
	if r < 0 {
		return false
	}
	cells := s.vt.appendCells(nil, r)
	return slices.ContainsFunc(cells[:min(len(cells), s.cols/2)], func(c cell) bool { return strings.TrimSpace(c.ch) != "" })
}

// pinnedUnderLocked is pinnedRowsLocked with a blank row before them, unless the line above has
// nothing at the left.
func (s *Screen) pinnedUnderLocked(avail, above int) []string {
	if !s.writtenLocked(above) {
		return s.pinnedRowsLocked(avail)
	}
	rows := s.pinnedRowsLocked(avail - 1)
	if len(rows) == 0 {
		return nil
	}
	return append([]string{""}, rows...)
}

// viewTopLocked is the first conversation line shown; reaching the bottom
// turns following back on.
func (s *Screen) viewTopLocked(g layout) int {
	maxTop := max(0, g.c-g.v)
	if s.follow {
		return maxTop
	}
	top := min(max(0, s.topAbs-s.vt.dropped), maxTop)
	if top >= maxTop && !s.holdsLocked() {
		s.follow, s.newBlocks = true, 0
	}
	return top
}

// canScroll reports whether the conversation is longer than the view.
func (s *Screen) canScroll() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return false
	}
	g := s.layoutLocked()
	return g.c > g.v
}

// scrollBy moves the view n lines down (negative: up).
func (s *Screen) scrollBy(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.scrollByLocked(n)
}

func (s *Screen) scrollByLocked(n int) {
	g := s.layoutLocked()
	top := s.viewTopLocked(g)
	next := min(max(0, top+n), max(0, g.c-g.v))
	if next == top {
		return
	}
	s.follow, s.started = false, started{}
	s.topAbs = next + s.vt.dropped
	s.viewTopLocked(g)
	s.scheduleLocked()
}

// scrollPage scrolls half a screen up (dir < 0) or down.
func (s *Screen) scrollPage(dir int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.scrollByLocked(dir * max(1, s.rows/2))
}

// scrollToTop shows the first line kept.
func (s *Screen) scrollToTop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.scrollByLocked(-len(s.vt.lines))
}

// nextRow is the row that the next block of the conversation begins in, counted with
// those that were dropped.
func (s *Screen) nextRow() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.onConversationLocked()()
	return s.vt.dropped + s.vt.row
}

// started is a row that the conversation is shown from, as for showFrom, where it ended then and when.
type started struct {
	at, end int
	when    time.Time
}

// startsFor is how long the input box may take to have all its rows after a command.
const startsFor = time.Second

// showFrom shows the conversation from row on once the input box is there, which says how
// much fits, unless its end is in view then or the user reads something else.
func (s *Screen) showFrom(row int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on && !s.flipped && s.follow {
		s.startAt = max(0, row) + 1
		s.startLocked()
	}
}

func (s *Screen) startLocked() {
	end := s.vt.dropped + s.layoutLocked().c
	switch last := s.started; {
	case s.startAt > 0:
		s.started = started{s.startAt, end, time.Now()}
	case s.follow && last.at > 0 && end-last.end <= 1 && time.Since(last.when) < startsFor:
		s.startAt = last.at // all of it was in view, until the box that takes the next message has more rows; a blank one comes before it
	}
	if s.startAt == 0 || s.dockRows == 0 || s.flipped {
		return
	}
	s.follow, s.topAbs, s.startAt = false, s.startAt-1, 0
	s.viewTopLocked(s.layoutLocked())
	s.scheduleLocked()
}

// jumpToBottom shows the end of the conversation and follows new output.
func (s *Screen) jumpToBottom() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on || s.follow {
		return
	}
	s.started = started{}
	s.follow, s.newBlocks = true, 0
	s.scheduleLocked()
}

// mouse handles a decoded mouse report: the wheel scrolls; the left button
// selects text in the conversation, copied when it is released, and a press
// on the pill jumps to the bottom; anything else is ignored.
func (s *Screen) mouse(m mouseEvent) {
	switch {
	case m.wheel != 0:
		s.scrollBy(m.wheel * wheelLines)
	case m.press:
		s.press(m.x, m.y)
	case (m.drag || m.release) && s.turnPlot(m.x, m.y, m.release):
		s.hover(m.x, m.y)
	case m.drag:
		s.drag(m.x, m.y)
	case m.release:
		s.release()
	}
}

// pillLabel is what the pill says: what is below the view, and the key that goes there.
func pillLabel(newBlocks int) string {
	what := "Jump to bottom"
	if newBlocks > 0 {
		what = strconv.Itoa(newBlocks) + " new " + textutil.Plural(newBlocks, "message", "messages")
	}
	return what + hintSep + "ctrl+end ↓"
}

// appendPill draws the pill centred on a row of its own: on a cleared row
// in color, as a rule across the row without colors, so it never reads as
// conversation. It returns the label's columns, counted from left, where the row begins.
func appendPill(b *bytes.Buffer, label string, left, cols int, noColor bool) (c0, c1 int) {
	label = " " + label + " "
	w := uniseg.StringWidth(label)
	c0 = max(0, (cols-1-w)/2)
	if noColor {
		b.WriteString(strings.Repeat("─", c0) + label + strings.Repeat("─", max(0, cols-1-c0-w)))
		return c0, c0 + w
	}
	b.WriteString("\x1b[K\x1b[" + strconv.Itoa(left+c0+1) + "G" + sgrPill + label + sgrReset)
	return c0, c0 + w
}

// showOverlay draws rows over the whole screen now, each at most one column
// narrower than the terminal, and keeps them until clearOverlay; it reports
// false when fullscreen is off. The rows are copied, so the caller may reuse
// its slice.
func (s *Screen) showOverlay(rows []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return false
	}
	s.overlay = append(s.overlay[:0], rows...)
	s.overlayOn = true
	s.renderNowLocked()
	return true
}

// clearOverlay takes the overlay off and paints the conversation again.
func (s *Screen) clearOverlay() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.overlayOn {
		return
	}
	s.overlay, s.overlayOn = nil, false
	s.prev = nil
	if s.on {
		s.renderNowLocked()
	}
}

func (s *Screen) renderNowLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.renderLocked()
}

// renderLocked paints the frame: only rows that changed since the last one,
// inside a synchronized update, then the cursor where the input has it.
func (s *Screen) renderLocked() {
	if s.suspended {
		return
	}
	s.syncSizeLocked()
	if cols, _, _ := s.tty.Size(); narrowRows(cols) != nil {
		_, _ = io.WriteString(s.out, syncStart+hideCursor+"\x1b[2J\x1b[H"+strings.Join(narrowRows(cols), "\r\n")+syncEnd)
		s.prev = nil // all of it is drawn anew once there is room
		return
	}
	s.resetPrevLocked()
	if s.overlayOn {
		s.renderOverlayLocked()
		return
	}
	s.followFindLocked()
	f := s.frameLocked()
	var out bytes.Buffer
	out.WriteString(syncStart + hideCursor)
	s.wipeLocked(&out)
	s.pill = pillRect{}
	for i := 0; i < s.rows; i++ {
		f.writeRow(&out, i)
	}
	f.writeCursor(&out)
	out.WriteString(syncEnd)
	_, _ = s.out.Write(s.inkLocked(out.Bytes()))
}

// wipeLocked empties the terminal once, before all rows are drawn anew.
func (s *Screen) wipeLocked(out *bytes.Buffer) {
	if s.wipe {
		s.wipe = false
		out.WriteString("\x1b[2J")
	}
}

// resetPrevLocked makes every row differ from what the last frame drew, so
// this frame draws all of them.
func (s *Screen) resetPrevLocked() {
	if s.prev != nil && len(s.prev) == s.rows {
		return
	}
	s.prev = make([]string, s.rows)
	for i := range s.prev {
		s.prev[i] = "\x00" // never equal to a drawn row
	}
}

// screenFrame is one compositor pass: where the conversation, the live
// region, the pinned rows and the dock land on the screen, and the row buffer
// every row is drawn into.
type screenFrame struct {
	s         *Screen
	g         layout
	top       int // first conversation line shown
	liveTop   int // first live line
	dockFirst int // first dock row drawn
	todoTop   int // first screen row of the pinned rows
	dockTop   int // first screen row of the dock
	todoLines []string
	liveRow   int // first screen row of the live region
	pillRow   int // screen row of the pill, -1 while it is not shown
	findCol   int // where the caret of the field of ctrl+f is
	row       bytes.Buffer
}

// frameLocked lays the frame out: where every region lands on the screen and
// which dock and pinned rows are drawn.
func (s *Screen) frameLocked() screenFrame {
	f := screenFrame{s: s, g: s.layoutLocked()}
	f.top = s.viewTopLocked(f.g)
	f.liveTop = f.g.total - f.g.l
	f.dockFirst = s.dockFirstLocked(f.g.d)
	f.todoTop = f.g.v + f.g.gap + f.g.l
	f.dockTop = f.todoTop + f.g.t
	if f.g.t > 0 {
		f.todoLines = s.pinnedUnderLocked(f.g.t, lastRow(f.g.total, f.g.l, f.g.c))
	}
	f.liveRow = f.liveRowOn()
	f.pillRow = f.pillRowOn()
	return f
}

// liveRowOn is the first screen row of the live region. Under the input box
// it follows the conversation's last line, as Claude Code draws work in
// progress, and sinks to just above the box once the conversation fills
// the view; min keeps that move continuous. Without the box (a dialog or
// question has the input) it takes the box's place at the bottom.
func (f *screenFrame) liveRowOn() int {
	if f.g.d > 0 || f.g.t > 0 {
		return min(f.g.c-f.top, f.g.v)
	}
	return f.g.v + f.g.gap
}

// pillRowOn is the row the pill sits on: right above the input box, where the
// pet's last row is, so the pet's other rows stay blank meanwhile rather than
// show a pet cut in half; without a box it sits above the live region. It is
// -1 while the end of the conversation is in view, and while ctrl+f is open, whose match
// it could hide.
func (f *screenFrame) pillRowOn() int {
	if f.top >= max(0, f.g.c-f.g.v) || f.finding() {
		return -1
	}
	if f.g.t == 0 && f.g.d > 0 {
		return f.dockTop + max(0, f.s.dockBoxTop-f.dockFirst) - 1
	}
	return f.g.v - 1
}

// writeRow draws screen row i and writes it to out when it is not the row the
// last frame drew.
func (f *screenFrame) writeRow(out *bytes.Buffer, i int) {
	s := f.s
	f.row.Reset()
	if drawn := f.drawRow(i); drawn < s.cols {
		f.row.WriteString("\x1b[K")
	}
	text := f.row.String()
	if text == s.prev[i] {
		return
	}
	s.prev[i] = text
	out.WriteString("\x1b[" + strconv.Itoa(i+1) + ";1H" + strings.Repeat(" ", s.left))
	out.Write(f.row.Bytes())
}

// drawRow draws screen row i into the frame's row buffer and reports the
// columns it took, so the rest of the row can be cleared.
func (f *screenFrame) drawRow(i int) int {
	s := f.s
	switch {
	case i == s.rows-1 && s.toast != "": // over the footer of the input box
		f.row.WriteString("  " + s.styles.Dim(shorten(s.toast, s.cols-3)))
	case i == s.rows-1 && f.finding():
		var line string
		line, f.findCol = s.finder.line(s.styles, s.cols-1)
		f.row.WriteString(line)
	case i == f.pillRow:
		c0, c1 := appendPill(&f.row, pillLabel(s.newBlocks), s.left, s.cols, s.styles.NoColor())
		s.pill = pillRect{shown: true, row: i, c0: c0, c1: c1}
		return s.cols - 1
	case i >= f.dockTop:
		return f.dockRow(i)
	case i >= f.todoTop && i < f.dockTop:
		if r := i - f.todoTop; r < len(f.todoLines) {
			f.row.WriteString(f.todoLines[r])
		}
	case i >= f.liveRow && i < f.liveRow+f.g.l:
		return s.vt.renderRow(&f.row, f.liveTop+i-f.liveRow, s.cols)
	case i < f.g.v && f.top+i < f.g.c:
		return f.conversationRow(i)
	}
	return 0
}

// dockRow draws screen row i from the input box frame. The pet's rows above
// the box stay blank while the pill or pinned rows have that place, rather
// than show a pet cut in half.
func (f *screenFrame) dockRow(i int) int {
	s := f.s
	r := f.dockFirst + i - f.dockTop
	if r >= len(s.dock.lines) {
		return 0
	}
	if r < s.dockBoxTop && (f.pillRow >= 0 || f.g.t > 0) {
		return 0
	}
	return s.dock.renderRow(&f.row, r, s.cols)
}

// conversationRow draws conversation line top+i: the selected text, what ctrl+f found,
// the banner mascot's art, else the line as it is.
func (f *screenFrame) conversationRow(i int) int {
	s := f.s
	if c0, c1 := s.selRangeLocked(f.top + i); c1 > c0 {
		return s.vt.renderRowPainted(&f.row, f.top+i, s.cols, func(cells []cell) {
			for c := c0; c < min(c1, len(cells)); c++ {
				cells[c].st.attrs ^= attrInverse
			}
		})
	}
	if s.finder != nil {
		return s.vt.renderRowPainted(&f.row, f.top+i, s.cols, func(cells []cell) { s.paintFoundLocked(f.top+i, cells) })
	}
	if art := s.vt.lines[f.top+i].art; art != 0 {
		if drawn, ok := s.introRowLocked(&f.row, f.top+i, int(art)-1); ok {
			return drawn
		}
	}
	return s.vt.renderRow(&f.row, f.top+i, s.cols)
}

// writeCursor puts the cursor where the input has it: in the input box, else
// in a question or dialog of the live region. While neither has it (a reply
// streaming with no box) it stays hidden.
func (f *screenFrame) writeCursor(out *bytes.Buffer) {
	crow, ccol, show := f.cursorRow()
	s := f.s
	if !show || crow < 0 || crow >= s.rows || crow == f.pillRow {
		return
	}
	out.WriteString("\x1b[" + strconv.Itoa(crow+1) + ";" + strconv.Itoa(s.left+min(ccol, s.cols-1)+1) + "H" + showCursor)
}

// finding reports whether the field of ctrl+f is drawn: a question, which takes the input
// box away, takes it away too.
func (f *screenFrame) finding() bool { return f.s.finder != nil && f.g.d > 0 }

// cursorRow is where the cursor goes and whether it is shown at all.
func (f *screenFrame) cursorRow() (crow, ccol int, show bool) {
	s := f.s
	switch {
	case f.finding():
		return s.rows - 1, f.findCol, true
	case f.g.d > 0:
		if r := s.dock.row - f.dockFirst; r >= 0 && r < f.g.d {
			return f.dockTop + r, s.dock.col, !s.dock.hidden
		}
	case f.g.l > 0 && s.vt.row >= f.liveTop:
		return f.liveRow + s.vt.row - f.liveTop, s.vt.col, !s.vt.hidden
	}
	return -1, 0, false
}

// renderOverlayLocked paints the overlay's rows, blank below them, with the
// cursor hidden.
func (s *Screen) renderOverlayLocked() {
	out := &s.overlayBuf
	out.Reset()
	out.WriteString(syncStart + hideCursor)
	s.wipeLocked(out)
	var num [20]byte
	for i := 0; i < s.rows; i++ {
		row := ""
		if i < len(s.overlay) {
			row = s.overlay[i]
		}
		if row != s.prev[i] {
			s.prev[i] = row
			out.WriteString("\x1b[")
			out.Write(strconv.AppendInt(num[:0], int64(i+1), 10))
			out.WriteString(";1H")
			out.WriteString("    "[:s.left])
			out.WriteString(row)
			out.WriteString(sgrReset + "\x1b[K")
		}
	}
	out.WriteString(syncEnd)
	_, _ = s.out.Write(s.inkLocked(out.Bytes()))
}
