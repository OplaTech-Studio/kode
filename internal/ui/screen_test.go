package ui

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

type screenTTY struct{ cols, rows int }

func (s screenTTY) IsTerminal() bool                  { return true }
func (s screenTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (s screenTTY) Size() (cols, rows int, err error) { return s.cols, s.rows, nil }
func (s screenTTY) FlushInput() int                   { return 0 }

// resizableTTY is a fake terminal whose size a test changes, and which
// records the mode changes fullscreen makes.
type resizableTTY struct {
	cols, rows atomic.Int32
	mu         sync.Mutex
	events     []string
	flush      func() int
}

func newResizableTTY(cols, rows int) *resizableTTY {
	t := &resizableTTY{}
	t.resize(cols, rows)
	return t
}

func (t *resizableTTY) resize(cols, rows int) { t.cols.Store(int32(cols)); t.rows.Store(int32(rows)) }
func (t *resizableTTY) IsTerminal() bool      { return true }
func (t *resizableTTY) MakeRaw() (func(), error) {
	return func() {}, nil
}

func (t *resizableTTY) Size() (int, int, error) {
	return int(t.cols.Load()), int(t.rows.Load()), nil
}

func (t *resizableTTY) FlushInput() int {
	if t.flush != nil {
		return t.flush()
	}
	return 0
}

func (t *resizableTTY) record(ev string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, ev)
}

func (t *resizableTTY) log() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.events, ",")
}

func (t *resizableTTY) MakeCbreak() (func(), error) {
	t.record("cbreak")
	return func() { t.record("cooked") }, nil
}

func (t *resizableTTY) SaveState() (func(), error) {
	t.record("save")
	return func() { t.record("back") }, nil
}

// syncBuf is written by the screen's frame timer as well as the test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// lineText is a row as plain text, trailing spaces dropped.
func lineText(line []cell) string {
	var b strings.Builder
	for _, c := range line {
		if c.w > 0 {
			b.WriteString(c.ch)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func vtText(t *vt) []string {
	out := make([]string, len(t.lines))
	for i := range t.lines {
		out[i] = lineText(t.appendCells(nil, i))
	}
	return out
}

// oracle is a minimal terminal written for the tests, independent of vt: a
// grid with no scrollback and no autowrap (the alternate screen with ?7l),
// which understands the sequences the compositor sends and ignores the rest.
type oracle struct {
	cols, rows int
	grid       [][]string
	r, c       int
	cursorOn   bool
}

func newOracle(cols, rows int) *oracle {
	o := &oracle{cols: cols, rows: rows, cursorOn: true}
	o.clear(0)
	return o
}

func (o *oracle) clear(from int) {
	for len(o.grid) < o.rows {
		o.grid = append(o.grid, nil)
	}
	for r := from; r < o.rows; r++ {
		o.grid[r] = make([]string, o.cols)
		for c := range o.grid[r] {
			o.grid[r][c] = " "
		}
	}
}

func (o *oracle) feed(s string) {
	for len(s) > 0 {
		switch {
		case strings.HasPrefix(s, "\x1b["):
			end := 2
			for end < len(s) && (s[end] < 0x40 || s[end] > 0x7e) {
				end++
			}
			if end == len(s) {
				return
			}
			o.csi(s[2:end], s[end])
			s = s[end+1:]
		case strings.HasPrefix(s, "\x1b]"):
			end := strings.IndexAny(s, "\x07")
			st := strings.Index(s, "\x1b\\")
			switch {
			case st >= 0 && (end < 0 || st < end):
				s = s[st+2:]
			case end >= 0:
				s = s[end+1:]
			default:
				return
			}
		case s[0] == '\r':
			o.c = 0
			s = s[1:]
		case s[0] == '\n':
			o.r = min(o.rows-1, o.r+1)
			s = s[1:]
		case s[0] < 0x20:
			s = s[1:]
		default:
			cl, rest, w, _ := uniseg.FirstGraphemeClusterInString(s, -1)
			s = rest
			if o.c+w > o.cols {
				o.c = o.cols - w
			}
			o.grid[o.r][o.c] = cl
			if w == 2 {
				o.grid[o.r][o.c+1] = ""
			}
			o.c = min(o.cols-1, o.c+w)
		}
	}
}

func (o *oracle) csi(params string, final byte) {
	if strings.HasPrefix(params, "?") {
		switch params + string(final) {
		case "?25h":
			o.cursorOn = true
		case "?25l":
			o.cursorOn = false
		}
		return
	}
	ps := strings.Split(params, ";")
	n := func(i, def int) int {
		if i >= len(ps) || ps[i] == "" {
			return def
		}
		v, _ := strconv.Atoi(ps[i])
		return v
	}
	switch final {
	case 'H', 'f':
		o.r, o.c = min(o.rows, n(0, 1))-1, min(o.cols, n(1, 1))-1
	case 'G':
		o.c = min(o.cols, n(0, 1)) - 1
	case 'K':
		from, to := o.c, o.cols
		if n(0, 0) == 2 {
			from = 0
		}
		for c := from; c < to; c++ {
			o.grid[o.r][c] = " "
		}
	case 'J':
		if n(0, 0) == 2 {
			o.clear(0)
		}
	}
}

func (o *oracle) text() []string {
	out := make([]string, o.rows)
	for r, row := range o.grid {
		out[r] = strings.TrimRight(strings.Join(row, ""), " ")
	}
	return out
}

// emulate replays a screen's output on a terminal cols x rows and returns
// the rows it shows.
func emulate(out string, cols, rows int) []string {
	o := newOracle(cols, rows)
	o.feed(out)
	return o.text()
}

// newTestScreen is a fullscreen Screen on a cols x rows terminal.
func newTestScreen(t *testing.T, cols, rows int, noColor bool) (*Screen, *syncBuf) {
	t.Helper()
	buf := &syncBuf{}
	s := NewScreen(buf, screenTTY{cols, rows}, NewStyles(noColor))
	if err := s.enter(); err != nil {
		t.Fatalf("enter: %v", err)
	}
	t.Cleanup(s.exit)
	return s, buf
}

// frame renders now and returns what the terminal shows.
func frame(s *Screen, buf *syncBuf) []string {
	s.mu.Lock()
	s.renderLocked()
	cols, rows := s.cols, s.rows
	s.mu.Unlock()
	return emulate(buf.String(), cols, rows)
}

func writeLines(s io.Writer, from, to int) {
	for i := from; i <= to; i++ {
		_, _ = io.WriteString(s, "line "+itoa(i)+"\n")
	}
}

func itoa(i int) string {
	return fmt.Sprintf("%02d", i)
}

func TestOracleFollowsCompositorSequences(t *testing.T) {
	t.Parallel()

	o := newOracle(10, 3)
	o.feed("\x1b[2;3Hab\x1b[0;1mc\x1b[0m\x1b]8;;x\x1b\\d\x1b]8;;\x1b\\\x1b[K\x1b[1;1H漢x\x1b[3;9Hlonger")
	got := o.text()
	if got[0] != "漢x" || got[1] != "  abcd" || got[2] != "        lr" {
		t.Errorf("oracle = %q", got)
	}
}

func TestVTCursorMovementAndErase(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	v.write([]byte("abcdef\r\x1b[2Cx\x1b[3Gy\n"))
	v.write([]byte("second\x1b[3D\x1b[K\n"))
	v.write([]byte("third\nfourth\x1b[1A\r\x1b[J"))
	if got := vtText(v); strings.Join(got, "|") != "abydef|sec|" {
		t.Errorf("lines = %q", got)
	}
	if v.row != 2 || v.col != 0 {
		t.Errorf("cursor = %d,%d, want 2,0", v.row, v.col)
	}

	// A cursor-up stops at upLimit, so a frame cannot reach rows above it.
	v.upLimit = 1
	v.write([]byte("\x1b[5A"))
	if v.row != 1 {
		t.Errorf("cursor-up row = %d, want it stopped at 1", v.row)
	}
	v.write([]byte("\x1b[2K"))
	if got := vtText(v); got[1] != "" || got[0] != "abydef" {
		t.Errorf("after erase line: %q", got)
	}
}

func TestVTClampsHugeCursorMoves(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100_000)
	v.write([]byte("a\x1b[10000000Bb\x1b[10000000;1Hc"))
	if len(v.lines) > 1+5+1 {
		t.Errorf("CSI B and H made %d lines, want them bounded by the screen height", len(v.lines))
	}
}

func TestVTAutowrapAndPendingWrap(t *testing.T) {
	t.Parallel()

	v := newVT(5, 5, 100)
	v.write([]byte("abcdefg\n"))
	v.write([]byte("12345\r\n"))
	v.write([]byte("xy"))
	if got := strings.Join(vtText(v), "|"); got != "abcde|fg|12345|xy" {
		t.Errorf("lines = %q: a full row must wrap only when the next cell prints", got)
	}
	if !v.lines[1].cont || v.lines[0].cont || v.lines[2].cont || v.lines[3].cont {
		t.Errorf("continuation marks = %v %v %v %v, want only the autowrapped row", v.lines[0].cont, v.lines[1].cont, v.lines[2].cont, v.lines[3].cont)
	}
}

func TestVTKeepsStylesAndLinks(t *testing.T) {
	t.Parallel()

	v := newVT(40, 5, 100)
	v.write([]byte("\x1b[1mab\x1b[31mc\x1b[0md \x1b]8;;https://x.dev\x1b\\link\x1b]8;;\x1b\\ \x1b[38;2;1;2;3;48;5;236me"))
	line := v.lines[0].cells
	if line[0].st.attrs != attrBold || line[2].st != (cellStyle{fg: colorIndexed | 1, attrs: attrBold}) || line[3].st != (cellStyle{}) {
		t.Errorf("SGR not carried: %+v", line[:4])
	}
	if v.links[line[5].link] != "https://x.dev" || line[9].link != 0 {
		t.Errorf("link cells = %d..%d", line[5].link, line[9].link)
	}
	var b bytes.Buffer
	v.renderLine(&b, line, 40)
	want := "\x1b[0;1mab\x1b[0;1;31mc\x1b[0md \x1b]8;;https://x.dev\x1b\\link\x1b]8;;\x1b\\ \x1b[0;38;2;1;2;3;48;5;236me\x1b[0m"
	if b.String() != want {
		t.Errorf("render = %q\nwant     %q", b.String(), want)
	}

	// Frozen and thawed, the row draws the same.
	v.write([]byte("\n"))
	v.freeze(1)
	if v.lines[0].cells != nil || v.lines[0].frozen == "" {
		t.Fatal("row not frozen")
	}
	b.Reset()
	v.renderRow(&b, 0, 40)
	if b.String() != want {
		t.Errorf("frozen render = %q\nwant            %q", b.String(), want)
	}
}

func TestVTWideGraphemes(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 100)
	// "漢" split across writes, then a combining acute arriving on its own.
	src := []byte("漢a")
	v.write(src[:2])
	v.write(src[2:])
	v.write([]byte("e"))
	v.write([]byte("\u0301"))
	line := v.lines[0].cells
	if line[0].ch != "漢" || line[0].w != 2 || line[1].w != 0 || line[2].ch != "a" || line[3].ch != "e\u0301" || v.col != 4 {
		t.Fatalf("cells = %+v col %d", line, v.col)
	}
	// Overwriting the right half of a wide cell blanks its left half.
	v.write([]byte("\r\x1b[1Cx"))
	if got := lineText(v.lines[0].cells); got != " xae\u0301" {
		t.Errorf("after overwrite = %q", got)
	}
	// A wide grapheme that does not fit the last column wraps whole.
	w := newVT(3, 5, 100)
	w.write([]byte("ab漢"))
	if got := strings.Join(vtText(w), "|"); got != "ab|漢" {
		t.Errorf("wide wrap = %q", got)
	}

	// Combining marks sent one by one stop growing a cell.
	m := newVT(10, 5, 100)
	m.write([]byte("e"))
	for range 1000 {
		m.write([]byte("́"))
	}
	if n := len(m.lines[0].cells[0].ch); n > maxMarkBytes {
		t.Errorf("cell holds %d bytes of marks", n)
	}
}

func TestVTScrollbackCapDropsOldest(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 10)
	for i := range 25 {
		v.write([]byte("line " + itoa(i) + "\n"))
	}
	got := vtText(v)
	if len(got) != 10 || got[0] != "line 16" || got[8] != "line 24" || v.dropped != 16 || v.row != 9 {
		t.Errorf("kept %q, dropped %d, row %d", got, v.dropped, v.row)
	}
}

func TestVTPrunesLinksOfDroppedLines(t *testing.T) {
	t.Parallel()

	v := newVT(40, 5, 10)
	for i := range 50 {
		v.write([]byte("\x1b]8;;https://x.dev/" + strconv.Itoa(i) + "\x1b\\l\x1b]8;;\x1b\\\n"))
	}
	if len(v.links) > 1+2*10 {
		t.Errorf("link table holds %d targets for 10 rows", len(v.links))
	}
	last := v.lines[len(v.lines)-2].cells
	if got := v.links[last[0].link]; got != "https://x.dev/49" {
		t.Errorf("last row links to %q after pruning", got)
	}
}

func TestVTPassesOnlyAllowedModesThrough(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	var seqs []string
	v.passthrough = func(seq []byte) { seqs = append(seqs, string(seq)) }
	v.write([]byte(enablePasteANSI + enableKeysANSI + hideCursor + "x" + disableKeysANSI + disablePasteANSI +
		"\x1b[?1049l\x1b[?1000l\x1b[>31u\x1b[?6n\x1b[=1c\x1b[?1004h\x1bc" +
		"\x1b_Gq=2;AAAA\x1b\\\x1b]0;title\x07y"))
	want := []string{"\x1b[?2004h", "\x1b[>1u", "\x1b[>4;1m", "\x1b[<u", "\x1b[>4m", "\x1b[?2004l"}
	if strings.Join(seqs, ",") != strings.Join(want, ",") {
		t.Errorf("passthrough = %q, want %q", seqs, want)
	}
	if !v.hidden || lineText(v.lines[0].cells) != "xy" || v.lines[0].cells[0].st != (cellStyle{}) {
		t.Errorf("hidden %v, text %q: mode sequences must not draw or style", v.hidden, lineText(v.lines[0].cells))
	}
}

func TestVTAbortsSequencesAndDropsC1(t *testing.T) {
	t.Parallel()

	v := newVT(20, 5, 100)
	var seqs []string
	v.passthrough = func(seq []byte) { seqs = append(seqs, string(seq)) }
	// ESC inside a CSI starts a new sequence; CAN and SUB abort one; a
	// control inside a CSI still acts.
	v.write([]byte("a\x1b[?20\x1b[?2004hb\x1b[3\x18c\x1b[1\x1a;31md\x1b[2\rCX"))
	if strings.Join(seqs, ",") != "\x1b[?2004h" {
		t.Errorf("passthrough = %q", seqs)
	}
	line := v.lines[0].cells
	if got := lineText(line); got != "abX;31md" {
		t.Errorf("text = %q", got)
	}
	if line[2].ch != "X" {
		t.Errorf("CR inside CSI did not move the cursor: %q", lineText(line))
	}
	// C1 controls never land in a cell.
	w := newVT(20, 5, 100)
	w.write([]byte("x\u009b31my\u0085z"))
	for _, c := range w.lines[0].cells {
		if hasC1(c.ch) {
			t.Errorf("cell holds a C1 control: %q", c.ch)
		}
	}
	if got := lineText(w.lines[0].cells); got != "x�31my�z" {
		t.Errorf("C1 text = %q", got)
	}
}

func TestVTReflowNarrowAndWide(t *testing.T) {
	t.Parallel()

	v := newVT(10, 5, 100)
	v.write([]byte("abcdefghijklmno\nshort\n\x1b[1mbold\x1b[0m 漢字漢字\n"))
	if got := strings.Join(vtText(v), "|"); got != "abcdefghij|klmno|short|bold 漢字|漢字|" {
		t.Fatalf("at 10 = %q", got)
	}
	v.freeze(3)
	v.width = 6
	v.reflow(len(v.lines), -1)
	if got := strings.Join(vtText(v), "|"); got != "abcdef|ghijkl|mno|short|bold|漢字漢|字|" {
		t.Errorf("narrowed to 6 = %q", got)
	}
	if v.lines[0].cont || !v.lines[1].cont || !v.lines[2].cont || v.lines[3].cont || !v.lines[5].cont {
		t.Error("continuation marks wrong after narrowing")
	}
	if v.row != len(v.lines)-1 || v.col != 0 {
		t.Errorf("cursor at %d,%d, want the empty last row", v.row, v.col)
	}
	if v.lines[4].cells[0].st.attrs != attrBold {
		t.Error("style lost in reflow")
	}
	v.width = 30
	v.reflow(len(v.lines), -1)
	if got := strings.Join(vtText(v), "|"); got != "abcdefghijklmno|short|bold 漢字漢字|" {
		t.Errorf("widened to 30 = %q", got)
	}
	// Text written after the reflow continues where the cursor was.
	v.write([]byte("next"))
	if got := vtText(v); got[len(got)-1] != "next" {
		t.Errorf("after reflow = %q", got)
	}
}

func TestVTReflowKeepsCursorInsideALine(t *testing.T) {
	t.Parallel()

	v := newVT(8, 5, 100)
	v.write([]byte("0123456789ab"))
	v.width = 5
	v.reflow(len(v.lines), -1)
	v.write([]byte("X"))
	if got := strings.Join(vtText(v), "|"); got != "01234|56789|abX" {
		t.Errorf("streamed text after narrowing = %q", got)
	}
}

func TestScreenPinsLiveRegionWhileScrolled(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 8, true)
	writeLines(s, 1, 20)
	// A live region of three rows, the caret on its middle row.
	s.writeLive([]byte("rule\r\n> typed\r\nfooter\x1b[1A\r\x1b[7C"), 3)
	s.scrollBy(-6)
	got := frame(s, buf)
	if got[5] != "rule" || got[6] != "> typed" || got[7] != "footer" {
		t.Errorf("live region not pinned: %q", got)
	}
	if got[0] != "line 10" {
		t.Errorf("viewport top = %q, want line 10 (6 lines above the bottom)", got[0])
	}
	if !strings.HasSuffix(buf.String(), "\x1b[7;8H"+showCursor+syncEnd) {
		t.Errorf("caret not placed in the live region: %q", buf.String()[max(0, len(buf.String())-40):])
	}

	// A redraw of the region moves up past its own top: it must stop there
	// and leave the conversation alone.
	s.writeLive([]byte("\x1b[9A\r\x1b[Jrule\r\n> typed!\r\nfooter"), 3)
	s.jumpToBottom()
	got = frame(s, buf)
	if got[4] != "line 20" || got[6] != "> typed!" {
		t.Errorf("redraw erased conversation: %q", got)
	}
}

// A long answer to a command is read from its command line on; a short one leaves the
// end of the conversation in view, and so does the next message.
func TestCommandAnswerThatIsLongIsShownFromItsStart(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 12, true)
	r := NewRenderer(s, NewStyles(true))
	r.SetInteractive(func() int { return 39 })
	box := []byte("---\r\n> box\r\n---\x1b[1A\r\x1b[5C")
	answer := func(command, text string) []string {
		s.writeDock(nil, 0, 0)
		_, _ = io.WriteString(s, " > "+command+"\n")
		r.CommandResult(text)
		frame(s, buf) // without the box more of it fits
		s.writeDock(box, 3, 0)
		return frame(s, buf)
	}
	writeLines(s, 1, 20)
	if got := answer("/cost", "one\ntwo"); got[8] != "     two" {
		t.Errorf("a short answer: %q", got)
	}
	rows := make([]string, 10)
	for i := range rows {
		rows[i] = "row " + itoa(i+1)
	}
	if got := answer("/help", strings.Join(rows, "\n")); got[0] != " > /help" || got[1] != "  ⎿  row 01" {
		t.Errorf("a long answer: %q", got)
	}
	s.jumpToBottom()
	if got := frame(s, buf); got[8] != "     row 10" {
		t.Errorf("after ctrl+end: %q", got)
	}

	// The box between two prompts has no pet over it, and the next one has: what just fitted does not any
	// more.
	s.writeDock(box, 3, 0)
	_, _ = io.WriteString(s, " > /recap\n")
	r.CommandResult(strings.Join(rows[:8], "\n"))
	s.writeDock(box, 3, 0)
	_, _ = io.WriteString(s, "\n")
	s.writeDock([]byte("pet\r\npet\r\n---\r\n> box\r\n---\x1b[1A\r\x1b[5C"), 5, 2)
	if got := frame(s, buf); got[0] != " > /recap" || got[1] != "  ⎿  row 01" {
		t.Errorf("once the box has all its rows: %q", got)
	}

	// The same beside the work: what goes on below it has to wait, as the user has asked for the page.
	s.jumpToBottom()
	s.writeDock(box, 3, 0)
	act := NewActivity(r, false, nil)
	act.Thinking(1)
	act.AnswerNow("/help", strings.Join(rows, "\n"), nil)
	act.Info("something else")
	if got := frame(s, buf); got[0] != "> /help" || got[1] != "  ⎿  row 01" {
		t.Errorf("a long answer beside the work: %q", got)
	}
	act.AnswerNow("/cost", "one\ntwo", nil)
	if got := strings.Join(frame(s, buf), "\n"); !strings.Contains(got, "something else") || !strings.Contains(got, "two") {
		t.Errorf("a short one beside the work: %q", got)
	}
	act.Finish()
}

func TestScreenDockSitsUnderLiveRegionAndHasTheCursor(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 8, true)
	writeLines(s, 1, 20)
	s.writeLive([]byte("spinner"), 1)
	s.writeDock([]byte("pet\r\n---\r\n> box\r\n---\x1b[1A\r\x1b[5C"), 4, 1)
	got := frame(s, buf)
	want := []string{"line 18", "line 19", "line 20", "spinner", "pet", "---", "> box", "---"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("frame = %q\nwant    %q", got, want)
	}
	if !strings.HasSuffix(buf.String(), "\x1b[7;6H"+showCursor+syncEnd) {
		t.Errorf("cursor not in the box: %q", buf.String()[max(0, len(buf.String())-30):])
	}
	// The pill goes on the row right above the box, over the pet, on a row
	// of its own.
	s.scrollBy(-2)
	got = frame(s, buf)
	if !strings.Contains(got[4], "Jump to bottom · ctrl+end ↓") || strings.Contains(got[4], "pet") || got[5] != "---" {
		t.Errorf("pill row = %q, want it right above the box:\n%q", got[4], got)
	}
	// Hidden, the dock gives its rows back and the cursor goes to the
	// live region.
	s.jumpToBottom()
	s.writeDock(nil, 0, 0)
	if got := frame(s, buf); got[7] != "spinner" {
		t.Errorf("after hiding the dock: %q", got)
	}
}

func TestScreenLiveRegionFollowsAShortConversation(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 12, true)
	writeLines(s, 1, 3)
	s.writeDock([]byte("---\r\n> box\r\n---\x1b[1A\r\x1b[5C"), 3, 0)
	s.writeLive([]byte("spinner\r\n  calls"), 2)
	got := frame(s, buf)
	want := []string{"line 01", "line 02", "line 03", "spinner", "  calls", "", "", "", "", "---", "> box", "---"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("frame = %q\nwant    %q", got, want)
	}
	if !strings.HasSuffix(buf.String(), "\x1b[11;6H"+showCursor+syncEnd) {
		t.Errorf("cursor not in the box: %q", buf.String()[max(0, len(buf.String())-30):])
	}

	// Growing the region repaints only its own rows, never the conversation.
	mark := len(buf.String())
	s.writeLive([]byte("\x1b[1A\r\x1b[Jspinner\r\n  calls\r\n  more"), 3)
	got = frame(s, buf)
	if got[5] != "  more" || got[9] != "---" {
		t.Errorf("grown region: %q", got)
	}
	if strings.Contains(buf.String()[mark:], "line 0") {
		t.Errorf("growing the live region repainted conversation rows: %q", buf.String()[mark:])
	}

	// Once the conversation fills the view the region sits on the box, as
	// before.
	s.writeLive([]byte("\x1b[2A\r\x1b[J"), 0)
	writeLines(s, 4, 20)
	s.writeLive([]byte("spinner"), 1)
	got = frame(s, buf)
	want = []string{"line 13", "line 14", "line 15", "line 16", "line 17", "line 18", "line 19", "line 20", "spinner", "---", "> box", "---"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("long frame = %q\nwant         %q", got, want)
	}
}

func TestScreenDialogWithoutInputBoxStaysAtTheBottom(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 8, true)
	writeLines(s, 1, 2)
	s.writeLive([]byte("Allow?\r\n> 1. Yes"), 2)
	got := frame(s, buf)
	want := []string{"line 01", "line 02", "", "", "", "", "Allow?", "> 1. Yes"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("frame = %q\nwant    %q", got, want)
	}
}

func TestScreenHidesCursorWithoutInputFocus(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 6, true)
	_, _ = io.WriteString(s, "streaming a reply")
	frame(s, buf)
	out := buf.String()
	last := out[strings.LastIndex(out, syncStart):]
	if strings.Contains(last, showCursor) {
		t.Errorf("cursor shown in the conversation while streaming: %q", last)
	}
}

func TestPillPlacementAndLook(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		n    int
		want string
	}{{0, "Jump to bottom · ctrl+end ↓"}, {1, "1 new message · ctrl+end ↓"}, {3, "3 new messages · ctrl+end ↓"}} {
		if got := pillLabel(tc.n); got != tc.want {
			t.Errorf("pillLabel(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}

	s, buf := newTestScreen(t, 40, 10, true)
	writeLines(s, 1, 30)
	s.writeLive([]byte("input row\r\nfooter"), 2)
	if got := frame(s, buf); strings.Contains(strings.Join(got, "\n"), "Jump") {
		t.Fatalf("pill shown at the bottom: %q", got)
	}
	s.scrollBy(-3)
	got := frame(s, buf)
	// Without colors the pill is a rule across its row, not text that could
	// be part of the conversation.
	if !strings.HasPrefix(got[7], "──") || !strings.HasSuffix(got[7], "──") {
		t.Errorf("pill row = %q, want a rule across the row", got[7])
	}
	if !strings.Contains(got[7], " Jump to bottom · ctrl+end ↓ ") || strings.Contains(got[7], "line") || got[8] != "input row" {
		t.Errorf("pill row = %q, want a rule with the label just above the live region:\n%q", got[7], got)
	}

	// In color the row is cleared under the pill, so no text shows around it.
	c, cbuf := newTestScreen(t, 40, 10, false)
	for range 30 {
		_, _ = io.WriteString(c, strings.Repeat("x", 39)+"\n")
	}
	c.scrollBy(-3)
	got = frame(c, cbuf)
	if strings.Contains(got[9], "x") || !strings.Contains(got[9], "Jump to bottom · ctrl+end ↓") {
		t.Errorf("color pill row = %q", got[9])
	}
}

func TestScreenCountsNewBlocksOnlyWhileScrolledUp(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 10, true)
	writeLines(s, 1, 30)
	markBlock(s, false)
	if s.newBlocks != 0 {
		t.Fatalf("counted a block while following: %d", s.newBlocks)
	}
	s.scrollBy(-wheelLines)
	markBlock(s, true)
	_, _ = io.WriteString(s, "  ✓ read_file a.go\n")
	markBlock(s, true) // same group of tool lines
	_, _ = io.WriteString(s, "  ✓ read_file b.go\n")
	got := frame(s, buf)
	if !strings.Contains(got[9], " 1 new message · ctrl+end ↓ ") {
		t.Errorf("one tool group: pill = %q", got[9])
	}
	markBlock(s, false) // an answer
	if got := frame(s, buf); !strings.Contains(got[9], " 2 new messages · ctrl+end ↓ ") {
		t.Errorf("tool group and answer: pill = %q", got[9])
	}
	// The view stayed put while lines arrived.
	if got := frame(s, buf); got[0] != "line 18" {
		t.Errorf("scrolled view moved with new output: top %q", got[0])
	}
	s.scrollBy(100)
	if got := frame(s, buf); strings.Contains(got[9], "new message") || s.newBlocks != 0 {
		t.Errorf("pill or count left after scrolling to the bottom: %q, %d", got[9], s.newBlocks)
	}
}

func TestPillClickJumpsToBottom(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 10, true)
	writeLines(s, 1, 30)
	s.scrollBy(-wheelLines)
	frame(s, buf)
	// The label " Jump to bottom · ctrl+end ↓ " is 29 columns, from column 5 (0-based).
	s.mouse(mouseEvent{press: true, x: 4, y: 10})
	s.mouse(mouseEvent{press: true, x: 36, y: 10})
	s.mouse(mouseEvent{press: true, x: 20, y: 9})
	if s.follow {
		t.Fatal("a press outside the pill jumped to the bottom")
	}
	s.mouse(mouseEvent{press: true, x: 11, y: 10})
	got := frame(s, buf)
	if !s.follow || got[9] != "line 30" {
		t.Errorf("pill click: follow %v, bottom row %q", s.follow, got[9])
	}
}

func TestScrollOffsetsClamp(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 10, true)
	writeLines(s, 1, 30) // 30 lines: top 21 at the bottom
	s.mouse(mouseEvent{wheel: -1, x: 1, y: 1})
	if got := frame(s, buf); got[0] != "line 18" {
		t.Errorf("one notch up: top %q, want 3 lines up", got[0])
	}
	s.scrollPage(-1) // half the screen: 5 lines
	if got := frame(s, buf); got[0] != "line 13" {
		t.Errorf("page up: top %q", got[0])
	}
	for range 10 {
		s.scrollPage(-1)
	}
	if got := frame(s, buf); got[0] != "line 01" {
		t.Errorf("page up past the start: top %q, want line 01", got[0])
	}
	s.mouse(mouseEvent{wheel: 1})
	if got := frame(s, buf); got[0] != "line 04" {
		t.Errorf("wheel down: top %q", got[0])
	}
	s.jumpToBottom()
	s.scrollToTop()
	if got := frame(s, buf); got[0] != "line 01" || s.follow {
		t.Errorf("scroll to top: top %q, follow %v", got[0], s.follow)
	}
	for range 10 {
		s.scrollPage(1)
	}
	if !s.follow {
		t.Error("paging past the end did not resume following")
	}
}

func TestScreenFollowsNewOutputAtBottom(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 40, 6, true)
	writeLines(s, 1, 3)
	if got := frame(s, buf); got[0] != "line 01" {
		t.Errorf("short conversation not shown from the top: %q", got)
	}
	writeLines(s, 4, 12)
	if got := frame(s, buf); got[5] != "line 12" {
		t.Errorf("not following: %q", got)
	}
	// The frame timer draws on its own too.
	writeLines(s, 13, 13)
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(buf.String(), "line 13") {
		if time.Now().After(deadline) {
			t.Fatal("no frame drawn after new output")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestScreenSyncsWidthBeforeEachWrite(t *testing.T) {
	t.Parallel()

	tty := newResizableTTY(40, 6)
	buf := &syncBuf{}
	s := NewScreen(buf, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	_, _ = io.WriteString(s, strings.Repeat("a", 30)+"\n")
	// The terminal narrows; its SIGWINCH has not been handled yet when the
	// next writer, which measured the new width, writes.
	tty.resize(20, 6)
	_, _ = io.WriteString(s, strings.Repeat("b", 20)+"\n")
	s.mu.Lock()
	got := vtText(s.vt)
	s.mu.Unlock()
	want := []string{strings.Repeat("a", 20), strings.Repeat("a", 10), strings.Repeat("b", 20), ""}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("after narrowing = %q\nwant %q", got, want)
	}
	// Widening joins the wrapped line again; the frame has no row left over.
	tty.resize(40, 6)
	f := frame(s, buf)
	if f[0] != strings.Repeat("a", 30) || f[1] != strings.Repeat("b", 20) || f[2] != "" {
		t.Errorf("after widening = %q", f)
	}
}

func TestScreenResizeLeavesNoGhostRowsFromTheLiveRegion(t *testing.T) {
	t.Parallel()

	tty := newResizableTTY(40, 8)
	buf := &syncBuf{}
	s := NewScreen(buf, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	writeLines(s, 1, 3)
	// A two-row spinner, wider than the terminal will be.
	spin := func(text string) string {
		return strings.Repeat(" ", 25) + text + "\r\n" + strings.Repeat(" ", 25) + "pet"
	}
	s.writeLive([]byte(spin("pet")), 2)
	tty.resize(20, 8)
	s.resized()
	// The spinner redraws as it always does: up one row, erase, draw.
	s.writeLive([]byte("\x1b[1A\r\x1b[J"+"spin\r\npet"), 2)
	got := frame(s, buf)
	want := []string{"line 01", "line 02", "line 03", "", "", "", "spin", "pet"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("frame = %q\nwant    %q", got, want)
	}
}

func TestScreenExitRestoresModesAndPrintsConversation(t *testing.T) {
	t.Parallel()

	buf := &syncBuf{}
	s := NewScreen(buf, screenTTY{40, 10}, NewStyles(false))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "\x1b[?1049h\x1b[>4;1m\x1b[?1000h\x1b[?1006h\x1b[?1002h\x1b[?7l") {
		t.Errorf("enter = %q", buf.String())
	}
	_, _ = io.WriteString(s, "\x1b[1mhello\x1b[0m\nworld\n")
	s.writeLive([]byte("> box"), 1)
	s.writeLive([]byte("\r\x1b[J"), 0)
	before := len(buf.String())
	s.exit()
	got := buf.String()[before:]
	want := leaveAltScreen + "\x1b[0;1mhello\x1b[0m\r\nworld\r\n\r"
	if got != want {
		t.Errorf("exit = %q\nwant  %q", got, want)
	}
	if !strings.Contains(leaveAltScreen, "\x1b[?7h") {
		t.Error("leaving does not turn autowrap back on")
	}
	if s.Active() {
		t.Error("still active after exit")
	}
	// Off again, output passes through unchanged.
	_, _ = io.WriteString(s, "after\n")
	if !strings.HasSuffix(buf.String(), want+"after\n") {
		t.Errorf("output after exit = %q", buf.String())
	}
}

func TestScreenExitSaysHowManyLinesWereDropped(t *testing.T) {
	t.Parallel()

	buf := &syncBuf{}
	s := NewScreen(buf, screenTTY{40, 10}, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	for i := range maxScreenLines + 1234 {
		_, _ = io.WriteString(s, "l"+strconv.Itoa(i)+"\n")
	}
	before := len(buf.String())
	s.exit()
	_, got, _ := strings.Cut(buf.String()[before:], leaveAltScreen) // a frame that was due may come first
	if !strings.HasPrefix(got, "  … 1,235 earlier lines not shown (/export writes the conversation to a file)\r\nl1235\r\n") {
		t.Errorf("exit starts %q", got[:min(len(got), 120)])
	}
}

func TestScreenRestoreUnderHeldLockPutsTerminalBack(t *testing.T) {
	t.Parallel()

	tty := newResizableTTY(40, 10)
	buf := &syncBuf{}
	s := NewScreen(buf, tty, NewStyles(true))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	// The goroutine that panicked holds the lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restore(showCursor, nil)
	if !strings.HasSuffix(buf.String(), showCursor+leaveAltScreen) {
		t.Errorf("modes not reset: %q", buf.String()[max(0, len(buf.String())-60):])
	}
	if tty.log() != "cbreak,cooked" {
		t.Errorf("terminal mode events = %q, want cbreak undone", tty.log())
	}
}

func TestScreenSuspendLeavesAndComesBack(t *testing.T) {
	t.Parallel()

	tty := newResizableTTY(30, 6)
	buf := &syncBuf{}
	s := NewScreen(buf, tty, NewStyles(true))
	var atStop string
	s.canStop = func() bool { return true }
	s.stop = func() {
		// Output arriving now is not drawn over the shell.
		writeLines(s, 4, 4)
		s.mu.Lock()
		s.renderLocked()
		s.mu.Unlock()
		atStop = buf.String()
		tty.record("stopped")
	}
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	writeLines(s, 1, 3)
	frame(s, buf)
	mark := len(buf.String())
	s.suspend()

	if !strings.HasSuffix(atStop, leaveAltScreen) {
		t.Errorf("not out of the alternate screen when stopped: %q", atStop[max(0, len(atStop)-60):])
	}
	if got := tty.log(); got != "cbreak,save,cooked,stopped,back" {
		t.Errorf("terminal mode events = %q", got)
	}
	after := buf.String()[len(atStop):]
	if !strings.HasPrefix(after, enterAltScreen) || !strings.Contains(after, "line 01") || !strings.Contains(after, "line 04") {
		t.Errorf("not repainted after continuing: %q", buf.String()[mark:])
	}
}

func TestScreenCtrlZDoesNothingWithoutJobControl(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 30, 6, true)
	s.canStop = func() bool { return false }
	s.stop = func() { t.Error("stopped with no shell to continue kode") }
	before := buf.String()
	s.suspend()
	if buf.String() != before || !s.Active() {
		t.Error("Ctrl+Z left fullscreen although kode cannot be stopped")
	}
}

func TestScreenOffPassesBytesThroughUnchanged(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	s := NewScreen(&buf, screenTTY{80, 24}, NewStyles(false))
	writeLive(s, []byte("\x1b[2A\r\x1b[Jframe"), 3)
	_, _ = io.WriteString(s, "text\n")
	markBlock(s, false)
	s.scrollBy(-3)
	s.jumpToBottom()
	if writeDock(s, []byte("box"), 1, 0) {
		t.Error("the dock took a frame in classic mode")
	}
	if buf.String() != "\x1b[2A\r\x1b[Jframetext\n" {
		t.Errorf("classic output = %q", buf.String())
	}
}

// TestScreenScrollbackMemory measures the conversation's memory at the cap:
// maxScreenLines rows of 200 columns, mostly ASCII with some styling, kept
// as cells (what every row cost before freezing) and as the Screen keeps
// them now.
func TestScreenScrollbackMemory(t *testing.T) {
	const cols = 200
	line := "\x1b[1m" + strings.Repeat("word ", 4) + "\x1b[0m" + strings.Repeat("abcdefghi ", (cols-20)/10) + "\n"
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}

	base := heap()
	cells := newVT(cols+1, 50, maxScreenLines)
	for range maxScreenLines {
		cells.write([]byte(line))
	}
	asCells := heap() - base
	runtime.KeepAlive(cells)
	cells = nil

	base = heap()
	s := NewScreen(io.Discard, screenTTY{cols + 1, 50}, NewStyles(false))
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	for range maxScreenLines {
		_, _ = io.WriteString(s, line)
	}
	frozen := heap() - base
	t.Logf("%d lines x %d cols: cells %.1f MiB, frozen %.1f MiB", maxScreenLines, cols, float64(asCells)/(1<<20), float64(frozen)/(1<<20))
	if frozen > 8<<20 {
		t.Errorf("scrollback takes %.1f MiB, want under 8", float64(frozen)/(1<<20))
	}
	s.exit()
}

func TestParseMouseReports(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		params string
		final  byte
		want   mouseEvent
		ok     bool
	}{
		{"64;10;5", 'M', mouseEvent{wheel: -1, x: 10, y: 5}, true},
		{"65;10;5", 'M', mouseEvent{wheel: 1, x: 10, y: 5}, true},
		{"80;1;1", 'M', mouseEvent{wheel: -1, x: 1, y: 1}, true}, // ctrl+wheel
		{"0;1000;2000", 'M', mouseEvent{press: true, x: 1000, y: 2000}, true},
		{"0;3;4", 'm', mouseEvent{release: true, x: 3, y: 4}, true}, // release
		{"32;3;4", 'M', mouseEvent{drag: true, x: 3, y: 4}, true},   // motion with the left button
		{"35;3;4", 'M', mouseEvent{move: true, x: 3, y: 4}, true},   // motion with no button
		{"1;3;4", 'M', mouseEvent{x: 3, y: 4}, true},                // middle button
		{"66;3;4", 'M', mouseEvent{x: 3, y: 4}, true},               // horizontal wheel
		{"0;3", 'M', mouseEvent{}, false},
		{"0;a;4", 'M', mouseEvent{}, false},
	} {
		got, ok := parseSGRMouse(tc.params, tc.final)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseSGRMouse(%q, %c) = %+v, %v; want %+v, %v", tc.params, tc.final, got, ok, tc.want, tc.ok)
		}
	}
}

func TestClearConversationEmptiesTheFullscreenViewOnly(t *testing.T) {
	t.Parallel()

	s, _ := newTestScreen(t, 40, 10, true)
	_, _ = io.WriteString(s, "removed turn\n")
	if !s.ClearConversation() {
		t.Fatal("ClearConversation reported fullscreen off")
	}
	_, _ = io.WriteString(s, "kept turn\n")
	s.mu.Lock()
	got := strings.Join(vtText(s.vt), "|")
	s.mu.Unlock()
	if strings.Contains(got, "removed turn") || !strings.Contains(got, "kept turn") {
		t.Fatalf("conversation after clear = %q", got)
	}

	classic := NewScreen(&syncBuf{}, screenTTY{40, 10}, NewStyles(true))
	if classic.ClearConversation() {
		t.Fatal("ClearConversation cleared a classic terminal")
	}
}
