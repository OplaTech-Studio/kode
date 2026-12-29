package ui

import (
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// selectionRig is a fullscreen Screen whose clipboard writes go to copied.
func selectionRig(t *testing.T, cols, rows int) (*Screen, *syncBuf, chan string) {
	t.Helper()
	s, buf := newTestScreen(t, cols, rows, true)
	copied := make(chan string, 4)
	s.SetClipboard(func(text string) error {
		copied <- text
		return nil
	})
	return s, buf, copied
}

func waitCopy(t *testing.T, copied chan string) string {
	t.Helper()
	select {
	case text := <-copied:
		return text
	case <-time.After(2 * time.Second):
		t.Fatal("nothing copied")
	}
	return ""
}

func TestDragSelectsAndCopiesTextAcrossWrappedRowsAndWideGraphemes(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 20, 8)
	_, _ = io.WriteString(s, "first line   \n")
	_, _ = io.WriteString(s, "abcdefghijklmnopqrstuvwxyz\n") // wraps after t
	_, _ = io.WriteString(s, "漢字 wide\n")
	frame(s, buf)
	// From "line" on row 1 to "d" of "wide" on row 4.
	s.mouse(mouseEvent{press: true, x: 7, y: 1})
	s.mouse(mouseEvent{drag: true, x: 10, y: 2})
	s.mouse(mouseEvent{drag: true, x: 9, y: 4})
	s.mouse(mouseEvent{release: true, x: 9, y: 4})
	got := waitCopy(t, copied)
	if want := "line\nabcdefghijklmnopqrstuvwxyz\n漢字 wide"; got != want {
		t.Errorf("copied %q, want %q", got, want)
	}
	if !strings.Contains(buf.String(), "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(got))+"\x07") {
		t.Error("no OSC 52 sequence with the text")
	}
	// The selection stays drawn, in reverse video, until a key or a click.
	s.mu.Lock()
	c0, c1 := s.selRangeLocked(1)
	s.mu.Unlock()
	if c0 != 0 || c1 != 20 {
		t.Errorf("row 1 selected columns [%d,%d)", c0, c1)
	}
	if out := buf.String(); !strings.Contains(frameBytes(s, buf, out), "\x1b[0;7m") {
		t.Error("selection not drawn in reverse video")
	}
	s.clearSelection()
	s.mu.Lock()
	shown := s.sel.shown
	s.mu.Unlock()
	if shown {
		t.Error("selection kept after a key")
	}
}

// frameBytes renders a frame and returns the bytes it added after before.
func frameBytes(s *Screen, buf *syncBuf, before string) string {
	s.mu.Lock()
	s.prev = nil
	s.renderLocked()
	s.mu.Unlock()
	return buf.String()[len(before):]
}

func TestSelectionStaysOnItsTextWhileOutputArrives(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 30, 6)
	writeLines(s, 1, 10)
	frame(s, buf) // rows show line 05..line 10
	s.mouse(mouseEvent{press: true, x: 1, y: 2})
	s.mouse(mouseEvent{drag: true, x: 7, y: 2})
	writeLines(s, 11, 13) // the view follows: line 06 moves up off its row
	s.mouse(mouseEvent{release: true, x: 7, y: 2})
	if got := waitCopy(t, copied); got != "line 06" {
		t.Errorf("copied %q after new output, want the text that was selected", got)
	}
}

func TestDragPastTheEdgeScrolls(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 30, 6)
	writeLines(s, 1, 20)
	s.writeLive([]byte("pinned"), 1)
	frame(s, buf) // conversation rows 1..5 show line 16..line 20
	s.mouse(mouseEvent{press: true, x: 1, y: 3})
	// Dragging on the top row scrolls up a line each time.
	for range 3 {
		s.mouse(mouseEvent{drag: true, x: 3, y: 1})
	}
	s.mouse(mouseEvent{release: true, x: 3, y: 1})
	if got := waitCopy(t, copied); got != "ne 13\nline 14\nline 15\nline 16\nline 17\nl" {
		t.Errorf("drag above the view copied %q", got)
	}
	// The pinned region is not selectable, and dragging into it scrolls down.
	s.mouse(mouseEvent{press: true, x: 1, y: 6})
	s.mu.Lock()
	held := s.sel.held
	s.mu.Unlock()
	if held {
		t.Error("a press in the pinned region started a selection")
	}
}

func TestDoubleAndTripleClickSelectWordAndLine(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 12, 6)
	_, _ = io.WriteString(s, "one two three four\n") // wraps: a logical line of two rows
	frame(s, buf)
	click := func(x, y int) {
		s.mouse(mouseEvent{press: true, x: x, y: y})
		s.mouse(mouseEvent{release: true, x: x, y: y})
	}
	click(6, 1)
	click(6, 1)
	if got := waitCopy(t, copied); got != "two" {
		t.Errorf("double click copied %q, want the word", got)
	}
	click(6, 1)
	if got := waitCopy(t, copied); got != "one two three four" {
		t.Errorf("triple click copied %q, want the whole line", got)
	}
}

func TestPlainClickCopiesNothingAndStillHitsThePill(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 40, 10)
	writeLines(s, 1, 30)
	s.scrollBy(-3)
	frame(s, buf)
	s.mouse(mouseEvent{press: true, x: 3, y: 2})
	s.mouse(mouseEvent{release: true, x: 3, y: 2})
	s.mouse(mouseEvent{press: true, x: 15, y: 10})
	s.mouse(mouseEvent{release: true, x: 15, y: 10})
	select {
	case text := <-copied:
		t.Errorf("a click copied %q", text)
	case <-time.After(50 * time.Millisecond):
	}
	if strings.Contains(buf.String(), "\x1b]52;") {
		t.Error("OSC 52 sent for a click")
	}
	s.mu.Lock()
	follow := s.follow
	s.mu.Unlock()
	if !follow {
		t.Error("the pill click did not jump to the bottom")
	}
}

// failWriter fails every write once broken is set.
type failWriter struct {
	syncBuf
	broken atomic.Bool
}

func (f *failWriter) Write(p []byte) (int, error) {
	if f.broken.Load() {
		return 0, errors.New("broken")
	}
	return f.syncBuf.Write(p)
}

func TestCopyShowsAToast(t *testing.T) {
	t.Parallel()

	s, buf, copied := selectionRig(t, 40, 6)
	_, _ = io.WriteString(s, "copy me\n")
	frame(s, buf)
	s.mouse(mouseEvent{press: true, x: 1, y: 1})
	s.mouse(mouseEvent{drag: true, x: 7, y: 1})
	s.mouse(mouseEvent{release: true, x: 7, y: 1})
	waitCopy(t, copied)
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(frame(s, buf)[5], "copied 7 characters") {
		if time.Now().After(deadline) {
			t.Fatalf("no toast: %q", frame(s, buf))
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(toastTime + 100*time.Millisecond)
	if got := frame(s, buf)[5]; got != "" {
		t.Errorf("toast still shown after %v: %q", toastTime, got)
	}

	// Every way failing says so.
	fw := &failWriter{}
	f := NewScreen(fw, screenTTY{40, 6}, NewStyles(true))
	if err := f.enter(); err != nil {
		t.Fatal(err)
	}
	defer f.exit()
	f.SetClipboard(func(string) error { return errors.New("no pbcopy") })
	_, _ = io.WriteString(f, "copy me\n")
	fw.broken.Store(true)
	f.copy("copy me")
	f.mu.Lock()
	toast := f.toast
	f.mu.Unlock()
	if toast != "copy failed" {
		t.Errorf("toast = %q, want copy failed", toast)
	}
	fw.broken.Store(false)
}

func TestMouseDragReportsNeverReachTheInput(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 40, 10)
	writeLines(r.scr, 1, 20)
	// SGR press, drag and release, then an X10 drag and release, then keys.
	r.typeKeys(t, "\x1b[<0;2;2M\x1b[<32;6;3M\x1b[<0;6;3m\x1b[M @#\x1b[M@$#\x1b[M#$#ok")
	r.waitScreen(t, "the keys in the box", shows("> ok"))
	if got := strings.Join(frame(r.scr, r.buf), "\n"); strings.Contains(got, "[<") || strings.Contains(got, "@#") {
		t.Errorf("mouse bytes reached the input:\n%s", got)
	}
}

// A line that was cut again for a narrower window is copied as it was written.
func TestALineCutAgainIsCopiedWhole(t *testing.T) {
	t.Parallel()
	const line = "  a line of some length that has to be cut twice"
	s, _ := newTestScreen(t, 60, 10, true)
	_, _ = s.Write([]byte(line + "\n"))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vt.width = 20
	s.vt.reflow(len(s.vt.lines), -1)
	if n := len(s.vt.lines); n < 4 {
		t.Fatalf("the line has %d rows", n)
	}
	s.sel = selection{shown: true, head: selPoint{len(s.vt.lines) - 1, 0}}
	if got := s.selectedTextLocked(); got != line+"\n" {
		t.Errorf("copied %q, want %q", got, line)
	}
	s.sel.anchor = selPoint{1, 0} // in the blanks before the second row
	if got := s.selectedTextLocked(); !strings.HasSuffix(line+"\n", got) || strings.HasPrefix(got, " ") {
		t.Errorf("copied %q", got)
	}
}

// The characters that draw a picture are no text to copy, and a drag over nothing else
// leaves the clipboard alone.
func TestAPictureOfHalfBlocksIsNotCopied(t *testing.T) {
	t.Parallel()
	s, _ := newTestScreen(t, 40, 10, true)
	copied := make(chan string, 4)
	s.SetClipboard(func(text string) error { copied <- text; return nil })
	row := "  " + strings.Repeat("\u2580\u2584", 10) + "\n"
	_, _ = s.Write([]byte("     \u2584\n" + row + "the caption\n"))
	drag := func(y0, y1 int) {
		s.mouse(mouseEvent{press: true, x: 1, y: y0})
		s.mouse(mouseEvent{drag: true, x: 30, y: y1})
		s.mouse(mouseEvent{release: true, x: 30, y: y1})
	}
	drag(1, 2)
	drag(1, 3)
	if got := <-copied; got != "the caption" {
		t.Errorf("copied %q", got)
	}
}

// What a narrower window cuts off may flow back into the rows, so all is wiped once.
func TestANarrowerWindowIsWipedOnce(t *testing.T) {
	t.Parallel()
	tty := newResizableTTY(60, 10)
	var buf syncBuf
	s := NewScreen(&buf, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	count := func() int { s.paintNow(); return strings.Count(buf.String(), "\x1b[2J") }
	before := count()
	tty.resize(80, 10)
	s.resized()
	if got := count(); got != before {
		t.Errorf("a wider window is wiped: %d, before %d", got, before)
	}
	tty.resize(50, 10)
	s.resized()
	s.repaint()
	if got := count(); got != before+1 {
		t.Errorf("a narrower window is wiped %d times", got-before)
	}
}

// A sign-in address is wider than the screen. A double click takes all of it, over the
// rows that it covers, so that what is pasted opens.
func TestADoubleClickCopiesAnAddressWhole(t *testing.T) {
	t.Parallel()
	s, _, copied := selectionRig(t, 40, 12)
	address := "https://auth.example/authorize?client_id=dynamic_agent_client&redirect_uri=http%3A%2F%2F127.0.0.1%3A43461&state=HSV5FHN5XGCKRV"
	NewActivity(NewRenderer(s, NewStyles(true)), false, func() int { return 40 }).Address("Open this address:", address)
	s.paintNow()
	for range 2 {
		s.mouse(mouseEvent{press: true, x: 10, y: 3})
		s.mouse(mouseEvent{release: true, x: 10, y: 3})
	}
	if got := waitCopy(t, copied); got != address {
		t.Errorf("copied %q, want %q", got, address)
	}
}
