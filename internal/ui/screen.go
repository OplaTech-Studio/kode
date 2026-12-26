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
	altScreenOn    = "\x1b[?1049h"
	altScreenOff   = "\x1b[?1049l"
	enterAltScreen = altScreenOn + "\x1b[?1000h\x1b[?1006h\x1b[?1002h\x1b[?7l\x1b[H\x1b[2J" + enablePasteANSI
	leaveAltScreen = disablePasteANSI + "\x1b[?1002l\x1b[?1006l\x1b[?1000l\x1b[?2026l\x1b[0m\x1b[?7h\x1b[?25h" + altScreenOff
	syncStart      = "\x1b[?2026h"
	syncEnd        = "\x1b[?2026l"
	sgrPill        = "\x1b[0;30;48;2;94;219;184m"
)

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

	mu sync.Mutex
	on bool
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
	dockBoxTop int
	cols       int
	rows       int
	prev       []string // the rows the last frame drew
	pill       pillRect
	timer      *time.Timer
	// restoreIO puts back the terminal mode fullscreen found; it is atomic
	// so restore can run it without the lock.
	restoreIO   atomic.Pointer[func()]
	stopSignals func()
	// onResize redraws the input box after a resize; it runs without the lock.
	onResize func()
	// onDockPress takes a click in the input box, at its frame row and
	// column; it runs without the lock.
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
	sel         selection
	clicks      int
	lastPress   time.Time
	lastPressAt selPoint
	toast       string
	toastTimer  *time.Timer
	copyText    func(text string) error
	now         func() time.Time

	// banner follows the welcome banner's mascot in classic mode (in
	// fullscreen its vt rows are tagged); intro is its greeting while it
	// plays, and introBuf a row being drawn with it.
	banner   classicBanner
	intro    *bannerIntro
	introBuf []cell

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
	s.vt = newVT(s.cols, s.rows, maxScreenLines)
	s.vt.passthrough = func(seq []byte) { _, _ = s.out.Write(seq) }
	s.live, s.follow, s.topAbs, s.newBlocks, s.lastTool, s.prev = 0, true, 0, 0, false, nil
	s.sel = selection{}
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

// setOnDockPress registers fn to take clicks in the input box.
func (s *Screen) setOnDockPress(fn func(row, col int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onDockPress = fn
}

// dockPointLocked is the input box frame row and column under the 1-based
// screen position x, y; ok is false outside the input box.
func (s *Screen) dockPointLocked(x, y int) (row, col int, ok bool) {
	g := s.layoutLocked()
	top := g.v + g.l + g.t
	if g.d == 0 || y-1 < top || y-1 >= s.rows {
		return 0, 0, false
	}
	return s.dockRows - g.d + y - 1 - top, x - 1, true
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
	if running {
		s.todoShowIdle = false
		s.todoOld = todoCompletedCount(s.todos) == len(s.todos)
	}
	if s.on {
		s.scheduleLocked()
	}
}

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
		s.showToast("no todos in this session")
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
	debugRows := s.pinnedDebugRowsLocked(avail)
	rem := avail - len(debugRows)
	var todoRows []string
	if rem >= 2 {
		todoRows = s.pinnedTodoRowsLocked(rem)
	}
	if len(debugRows) == 0 {
		return todoRows
	}
	if len(todoRows) == 0 {
		return debugRows
	}
	return slices.Concat(debugRows, todoRows)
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
	s.cols, s.rows = s.size()
	s.vt = newVT(s.cols, s.rows, maxScreenLines)
	s.vt.passthrough = func(seq []byte) { _, _ = s.out.Write(seq) }
	s.dock = newVT(s.cols, s.rows, maxDockLines)
	s.on, s.live, s.follow, s.newBlocks, s.lastTool, s.prev = true, 0, true, 0, false, nil
	s.dockRows, s.dockBoxTop = 0, 0
	s.onFlag.Store(true)
	_, _ = io.WriteString(s.out, enterAltScreen)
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
	s.closePageLocked()
	s.on = false
	s.onFlag.Store(false)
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
	var b bytes.Buffer
	b.WriteString(leaveAltScreen)
	t := s.vt
	if t.dropped > 0 {
		b.WriteString("  " + s.styles.Dim("… "+FormatInt(t.dropped)+" earlier lines not shown (see /resume)") + "\r\n")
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
	s.vt, s.dock, s.dockRows = nil, nil, 0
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
			_, _ = io.WriteString(s.out, leaveAltScreen)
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
	s.mu.Lock()
	on, hook := s.on, s.onResize
	if on {
		s.prev = nil
		s.renderLocked()
	}
	s.mu.Unlock()
	if on && hook != nil {
		hook()
	}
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
	_, _ = io.WriteString(s.out, leaveAltScreen)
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
	_, _ = io.WriteString(s.out, enterAltScreen)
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
	var back func()
	if sv, ok := s.tty.(stateSaver); ok {
		back, _ = sv.SaveState()
	}
	_, _ = io.WriteString(s.out, leaveAltScreen)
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
		_, _ = io.WriteString(s.out, enterAltScreen)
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

func (s *Screen) size() (int, int) {
	cols, rows, _ := s.tty.Size()
	if cols < 20 {
		cols = defaultTermWidth
	}
	return cols, max(2, rows)
}

// syncSizeLocked gives the vt the terminal's current size before anything
// is written or drawn, so text is laid out at the width its writer measured.
// A new width reflows the conversation.
func (s *Screen) syncSizeLocked() {
	cols, rows := s.size()
	if cols == s.cols && rows == s.rows {
		return
	}
	if cols != s.cols {
		s.sel = selection{} // its cells move in a reflow
	}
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
type layout struct{ total, live, l, t, d, v, c int }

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
	todoRows := 0
	if (s.dockRows > 0 || live == 0) && rem >= 5 {
		todoRows = len(s.pinnedRowsLocked(rem - 3))
	}
	return layout{total: total, live: live, l: l, t: todoRows, d: d, v: rem - todoRows, c: c}
}

// viewTopLocked is the first conversation line shown; reaching the bottom
// turns following back on.
func (s *Screen) viewTopLocked(g layout) int {
	maxTop := max(0, g.c-g.v)
	if s.follow {
		return maxTop
	}
	top := min(max(0, s.topAbs-s.vt.dropped), maxTop)
	if top >= maxTop {
		s.follow, s.newBlocks = true, 0
	}
	return top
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
	s.follow = false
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
	case m.drag:
		s.drag(m.x, m.y)
	case m.release:
		s.release()
	}
}

// pillLabel is what the pill says.
func pillLabel(newBlocks int) string {
	switch {
	case newBlocks == 1:
		return "1 new message ↓"
	case newBlocks > 1:
		return strconv.Itoa(newBlocks) + " new messages ↓"
	}
	return "Jump to bottom ↓"
}

// appendPill draws the pill centred on a row of its own: on a cleared row
// in color, as a rule across the row without colors, so it never reads as
// conversation. It returns the label's columns.
func appendPill(b *bytes.Buffer, label string, cols int, noColor bool) (c0, c1 int) {
	label = " " + label + " "
	w := uniseg.StringWidth(label)
	c0 = max(0, (cols-1-w)/2)
	if noColor {
		b.WriteString(strings.Repeat("─", c0) + label + strings.Repeat("─", max(0, cols-1-c0-w)))
		return c0, c0 + w
	}
	b.WriteString("\x1b[K\x1b[" + strconv.Itoa(c0+1) + "G" + sgrPill + label + sgrReset)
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
	if s.prev == nil || len(s.prev) != s.rows {
		s.prev = make([]string, s.rows)
		for i := range s.prev {
			s.prev[i] = "\x00" // never equal to a drawn row
		}
	}
	if s.overlayOn {
		s.renderOverlayLocked()
		return
	}
	t, d := s.vt, s.dock
	g := s.layoutLocked()
	top := s.viewTopLocked(g)
	liveTop := g.total - g.l
	dockFirst := s.dockRows - g.d
	todoTop := g.v + g.l
	dockTop := todoTop + g.t // first screen row of the dock
	var todoLines []string
	if g.t > 0 {
		todoLines = s.pinnedRowsLocked(g.t)
	}
	// liveRow is the first screen row of the live region. Under the input box
	// it follows the conversation's last line, as Claude Code draws work in
	// progress, and sinks to just above the box once the conversation fills
	// the view; min keeps that move continuous. Without the box (a dialog or
	// question has the input) it takes the box's place at the bottom.
	liveRow := g.v
	if g.d > 0 || g.t > 0 {
		liveRow = min(g.c-top, g.v)
	}

	// The pill sits on the row right above the input box, where the pet's
	// last row is; the pet's other rows stay blank meanwhile rather than show
	// a pet cut in half. Without a box it sits above the live region.
	pillRow := -1
	if !s.follow {
		pillRow = g.v - 1
		if g.t == 0 && g.d > 0 {
			pillRow = dockTop + max(0, s.dockBoxTop-dockFirst) - 1
		}
	}

	var out, row bytes.Buffer
	out.WriteString(syncStart + hideCursor)
	s.pill = pillRect{}
	for i := 0; i < s.rows; i++ {
		row.Reset()
		drawn := 0
		switch {
		case i == pillRow:
			c0, c1 := appendPill(&row, pillLabel(s.newBlocks), s.cols, s.styles.NoColor())
			s.pill = pillRect{shown: true, row: i, c0: c0, c1: c1}
			drawn = s.cols - 1
		case i >= dockTop:
			if r := dockFirst + i - dockTop; r < len(d.lines) && ((pillRow < 0 && g.t == 0) || r >= s.dockBoxTop) {
				drawn = d.renderRow(&row, r, s.cols)
			}
		case i >= todoTop && i < dockTop:
			if r := i - todoTop; r < len(todoLines) {
				row.WriteString(todoLines[r])
			}
		case i == s.rows-1 && s.toast != "":
			row.WriteString("  " + s.styles.Dim(s.toast))
		case i >= liveRow && i < liveRow+g.l:
			drawn = t.renderRow(&row, liveTop+i-liveRow, s.cols)
		case i < g.v && top+i < g.c:
			ok := false
			if c0, c1 := s.selRangeLocked(top + i); c1 > c0 {
				drawn, ok = t.renderRowSelected(&row, top+i, s.cols, c0, c1), true
			} else if art := t.lines[top+i].art; art != 0 {
				drawn, ok = s.introRowLocked(&row, top+i, int(art)-1)
			}
			if !ok {
				drawn = t.renderRow(&row, top+i, s.cols)
			}
		}
		if drawn < s.cols {
			row.WriteString("\x1b[K")
		}
		if row.String() != s.prev[i] {
			s.prev[i] = row.String()
			out.WriteString("\x1b[" + strconv.Itoa(i+1) + ";1H")
			out.Write(row.Bytes())
		}
	}

	// The cursor shows where input goes: in the input box, else in a
	// question or dialog of the live region. While neither has it (a reply
	// streaming with no box) it stays hidden.
	crow, ccol, show := -1, 0, false
	switch {
	case g.d > 0:
		if r := d.row - dockFirst; r >= 0 && r < g.d {
			crow, ccol, show = dockTop+r, d.col, !d.hidden
		}
	case g.l > 0 && t.row >= liveTop:
		crow, ccol, show = liveRow+t.row-liveTop, t.col, !t.hidden
	}
	if show && crow >= 0 && crow < s.rows && crow != pillRow {
		out.WriteString("\x1b[" + strconv.Itoa(crow+1) + ";" + strconv.Itoa(min(ccol, s.cols-1)+1) + "H" + showCursor)
	}
	out.WriteString(syncEnd)
	_, _ = s.out.Write(out.Bytes())
}

// renderOverlayLocked paints the overlay's rows, blank below them, with the
// cursor hidden.
func (s *Screen) renderOverlayLocked() {
	out := &s.overlayBuf
	out.Reset()
	out.WriteString(syncStart + hideCursor)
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
			out.WriteString(row)
			out.WriteString(sgrReset + "\x1b[K")
		}
	}
	out.WriteString(syncEnd)
	_, _ = s.out.Write(out.Bytes())
}
