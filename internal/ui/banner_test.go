package ui

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

// termCell is a cell of scrollTerm: its text and the SGR it was drawn with,
// so frames of the sprite that differ only in color tell apart.
type termCell struct{ sgr, ch string }

// scrollTerm is a terminal with scrollback for the classic tests: autowrap,
// line feeds that scroll the top row away, the cursor moves and erases kode
// sends, and DECSC/DECRC. check, when set, runs after every write.
type scrollTerm struct {
	mu         sync.Mutex
	cols, rows int
	back       [][]termCell // rows scrolled off the top, oldest first
	scr        [][]termCell
	r, c       int
	wrap       bool
	sgr        string
	sr, sc     int
	rest       string
	check      func(t *scrollTerm)
}

func newScrollTerm(cols, rows int) *scrollTerm {
	t := &scrollTerm{cols: cols, rows: rows}
	for range rows {
		t.scr = append(t.scr, t.blank())
	}
	return t
}

func (t *scrollTerm) blank() []termCell {
	row := make([]termCell, t.cols)
	for i := range row {
		row[i] = termCell{ch: " "}
	}
	return row
}

func (t *scrollTerm) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.feed(string(p))
	check := t.check
	t.mu.Unlock()
	if check != nil {
		check(t)
	}
	return len(p), nil
}

func (t *scrollTerm) feed(s string) {
	s, t.rest = t.rest+s, ""
	for len(s) > 0 {
		switch {
		case s[0] == 0x1b:
			if len(s) < 2 {
				t.rest = s
				return
			}
			switch s[1] {
			case '7':
				t.sr, t.sc = t.r, t.c
				s = s[2:]
			case '8':
				t.r, t.c, t.wrap = t.sr, t.sc, false
				s = s[2:]
			case ']':
				end := strings.IndexAny(s, "\x07")
				if st := strings.Index(s, "\x1b\\"); st >= 0 && (end < 0 || st < end) {
					end = st + 1
				}
				if end < 0 {
					t.rest = s
					return
				}
				s = s[end+1:]
			case '[':
				end := 2
				for end < len(s) && (s[end] < 0x40 || s[end] > 0x7e) {
					end++
				}
				if end == len(s) {
					t.rest = s
					return
				}
				t.csi(s[2:end], s[end])
				s = s[end+1:]
			default:
				s = s[2:]
			}
		case s[0] == '\r':
			t.c, t.wrap = 0, false
			s = s[1:]
		case s[0] == '\n':
			t.lf()
			t.c = 0
			s = s[1:]
		case s[0] < 0x20:
			s = s[1:]
		default:
			cl, rest, w, _ := uniseg.FirstGraphemeClusterInString(s, -1)
			s = rest
			if w == 0 {
				continue
			}
			if t.wrap || t.c+w > t.cols {
				t.lf()
				t.c = 0
			}
			t.scr[t.r][t.c] = termCell{t.sgr, cl}
			if t.c+w >= t.cols {
				t.c, t.wrap = t.cols-1, true
			} else {
				t.c += w
			}
		}
	}
}

func (t *scrollTerm) lf() {
	t.wrap = false
	if t.r < t.rows-1 {
		t.r++
		return
	}
	t.back = append(t.back, t.scr[0])
	t.scr = append(t.scr[1:], t.blank())
}

func (t *scrollTerm) csi(params string, final byte) {
	if strings.HasPrefix(params, "?") {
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
	if final != 'm' {
		t.wrap = false
	}
	switch final {
	case 'A':
		t.r = max(0, t.r-n(0, 1))
	case 'B':
		t.r = min(t.rows-1, t.r+n(0, 1))
	case 'C':
		t.c = min(t.cols-1, t.c+n(0, 1))
	case 'D':
		t.c = max(0, t.c-n(0, 1))
	case 'G':
		t.c = min(t.cols, n(0, 1)) - 1
	case 'H', 'f':
		t.r, t.c = min(t.rows, n(0, 1))-1, min(t.cols, n(1, 1))-1
	case 'J':
		switch n(0, 0) {
		case 0:
			for c := t.c; c < t.cols; c++ {
				t.scr[t.r][c] = termCell{ch: " "}
			}
			for r := t.r + 1; r < t.rows; r++ {
				t.scr[r] = t.blank()
			}
		case 2:
			for r := range t.rows {
				t.scr[r] = t.blank()
			}
		}
	case 'K':
		from := t.c
		if n(0, 0) == 2 {
			from = 0
		}
		for c := from; c < t.cols; c++ {
			t.scr[t.r][c] = termCell{ch: " "}
		}
	case 'm':
		if params == "" || params == "0" {
			t.sgr = ""
		} else {
			t.sgr = params
		}
	}
}

func cellsText(row []termCell) string {
	var b strings.Builder
	for _, c := range row {
		b.WriteString(c.ch)
	}
	return strings.TrimRight(b.String(), " ")
}

// mascotRow reports a row of the banner's mascot: inside the box, with
// half blocks.
func mascotRow(row []termCell) bool {
	s := cellsText(row)
	return strings.HasPrefix(s, "│ ") && strings.ContainsAny(s, "▀▄")
}

// counts returns the mascot rows and the pet rows (half blocks outside the
// box) on screen.
func (t *scrollTerm) counts() (mascot, pet int) {
	for _, row := range t.scr {
		switch s := cellsText(row); {
		case mascotRow(row):
			mascot++
		case strings.ContainsAny(s, "▀▄"):
			pet++
		}
	}
	return mascot, pet
}

// mascotRows returns every mascot row, scrollback included, as its sprite
// cells.
func (t *scrollTerm) mascotRows() [][]termCell {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out [][]termCell
	for _, row := range append(append([][]termCell{}, t.back...), t.scr...) {
		if mascotRow(row) {
			out = append(out, row[welcomeArtCol:welcomeArtCol+AxolotlWidth()])
		}
	}
	return out
}

// spriteCells draws a welcome frame on its own terminal and returns its cells.
func spriteCells(t *testing.T, frame string) [][]termCell {
	t.Helper()
	p, err := axolotlPack()
	if err != nil {
		t.Fatal(err)
	}
	rows := p.welcomeRows(frame)
	if rows == nil {
		t.Fatalf("no welcome frame %q", frame)
	}
	term := newScrollTerm(AxolotlWidth()+1, len(rows)+1)
	_, _ = io.WriteString(term, strings.Join(rows, "\r\n"))
	var out [][]termCell
	for _, row := range term.scr[:len(rows)] {
		out = append(out, row[:AxolotlWidth()])
	}
	return out
}

func sameCells(a, b [][]termCell) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				return false
			}
		}
	}
	return true
}

// lockedClock is a fake clock the greeting's timers may read concurrently.
type lockedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *lockedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *lockedClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func welcomeBanner(width int, intro bool) BannerInfo {
	return BannerInfo{
		Version: "v", CWD: "/",
		Art: AxolotlWelcome(NewStyles(false)), ArtWidth: AxolotlWidth(), Width: width, Intro: intro,
	}
}

func TestClassicPetNeverShowsBesideTheBannerMascot(t *testing.T) {
	t.Parallel()

	styles := NewStyles(false)
	term := newScrollTerm(80, 24)
	// A shell prompt and some output were on screen before kode started.
	for range 5 {
		_, _ = io.WriteString(term, "$ earlier shell output\n")
	}
	var both []string
	term.check = func(t *scrollTerm) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if m, p := t.counts(); m > 0 && p > 0 {
			both = append(both, strings.Join(func() []string {
				var rows []string
				for _, r := range t.scr {
					rows = append(rows, cellsText(r))
				}
				return rows
			}(), "\n"))
		}
	}
	tty := screenTTY{80, 24}
	s := NewScreen(term, tty, styles)
	r := NewRenderer(s, styles)
	r.SetInteractive(func() int { return 80 })
	pet := NewAxolotlPet(styles)
	r.AttachPet(pet)
	r.Banner(welcomeBanner(80, false))
	r.BlankLine()

	// The pet shows exactly when no mascot row is on screen: what kode drew
	// is all there is, so the estimate is exact here.
	checkpoint := func(step string) {
		t.Helper()
		term.mu.Lock()
		mascot, _ := term.counts()
		term.mu.Unlock()
		if shown := pet.visibleRows() != nil; shown != (mascot == 0) {
			t.Fatalf("%s: pet shown = %v with %d mascot rows on screen", step, shown, mascot)
		}
	}
	checkpoint("banner")

	ed := NewEditor(EditorOptions{In: strings.NewReader("hi\r"), Out: s, Terminal: tty, Styles: styles, Screen: s, Pet: pet})
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	checkpoint("first prompt")

	a := NewActivity(r, true, func() int { return 80 })
	a.AttachPet(pet)
	a.Thinking(1)
	checkpoint("spinner")
	a.Finish()

	// Lines wider than the terminal take more rows than line breaks.
	for range 2 {
		_, _ = io.WriteString(s, strings.Repeat("y", 200)+"\n")
		checkpoint("wrapped output")
	}
	// A tall live region (the "?" list, a dialog) scrolls the screen even
	// though it is erased again.
	tall := strings.TrimSuffix(strings.Repeat("dialog row\r\n", 15), "\r\n")
	writeLive(s, []byte(tall), 15)
	writeLive(s, []byte("\x1b[14A\r\x1b[J"), 0)
	checkpoint("after a tall live region")

	for i := 0; pet.visibleRows() == nil; i++ {
		if i > 40 {
			t.Fatal("the pet never came back after the banner scrolled away")
		}
		r.Line("chat output")
		checkpoint("output line " + strconv.Itoa(i))
	}
	ed = NewEditor(EditorOptions{In: strings.NewReader("again\r"), Out: s, Terminal: tty, Styles: styles, Screen: s, Pet: pet})
	sawPet := false
	term.mu.Lock()
	prev := term.check
	term.check = func(t *scrollTerm) {
		prev(t)
		t.mu.Lock()
		_, p := t.counts()
		t.mu.Unlock()
		sawPet = sawPet || p > 0
	}
	term.mu.Unlock()
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	if !sawPet {
		t.Error("the prompt never drew the pet once the banner was gone")
	}
	if len(both) > 0 {
		t.Fatalf("mascot and pet were on screen together:\n%s", both[0])
	}

	// Clearing the screen (Ctrl+L) takes the banner with it.
	fresh := NewScreen(newScrollTerm(80, 24), tty, styles)
	r2 := NewRenderer(fresh, styles)
	pet2 := NewAxolotlPet(styles)
	r2.AttachPet(pet2)
	r2.Banner(welcomeBanner(80, false))
	if pet2.visibleRows() != nil {
		t.Fatal("pet shown under a fresh banner")
	}
	_, _ = io.WriteString(fresh, "\x1b[2J\x1b[H")
	if pet2.visibleRows() == nil {
		t.Error("pet still hidden after the screen was cleared")
	}
}

func TestClassicBannerCountsSoftWrapsAtTheCurrentWidth(t *testing.T) {
	t.Parallel()

	b := classicBanner{on: true, exact: true, arts: 8, row: 3, bottom: 3, peak: 3, cols: 80, rows: 24, lineRows: 1}
	b.track([]byte(strings.Repeat("x", 200) + "\n"))
	if b.row != 6 || b.peak != 6 {
		t.Fatalf("a 200-column line at 80 columns: row %d peak %d, want 6 (three rows under row 3)", b.row, b.peak)
	}
	// A wider terminal that reflows unwraps it to two rows.
	b.resize(120, 24)
	if b.row != 5 || b.peak != 5 || b.exact {
		t.Errorf("after widening: row %d peak %d exact %v, want 5, 5, false", b.row, b.peak, b.exact)
	}
	// Back to 80: it takes its three rows again, never more.
	b.resize(80, 24)
	b.resize(40, 24)
	if b.row != 6 {
		t.Errorf("after narrowing: row %d, want 6", b.row)
	}
	// A wide grapheme that does not fit the last column wraps whole.
	w := classicBanner{on: true, row: 0, cols: 10, rows: 24, lineRows: 1}
	w.track([]byte(strings.Repeat("a", 9) + "漢\n"))
	if w.row != 2 {
		t.Errorf("wide grapheme at the edge: row %d, want 2", w.row)
	}
	// Escape sequences and hyperlinks take no columns.
	e := classicBanner{on: true, row: 0, cols: 10, rows: 24, lineRows: 1}
	e.track([]byte("\x1b[1m\x1b]8;;https://e.x\x1b\\" + strings.Repeat("a", 10) + "\x1b]8;;\x1b\\\x1b[0m\n"))
	if e.row != 1 {
		t.Errorf("styled 10-column line at 10 columns: row %d, want 1", e.row)
	}
}

func TestFullscreenPetFollowsTheBannerMascotInTheView(t *testing.T) {
	t.Parallel()

	styles := NewStyles(false)
	tty := newResizableTTY(80, 24)
	buf := &syncBuf{}
	s := NewScreen(buf, tty, styles)
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	defer s.exit()
	r := NewRenderer(s, styles)
	r.SetInteractive(func() int { c, _, _ := tty.Size(); return c })
	pet := NewAxolotlPet(styles)
	r.AttachPet(pet)
	r.Banner(welcomeBanner(80, false))
	r.BlankLine()
	box := "rule\r\n> \r\nrule\r\nfooter"
	writeDock(s, []byte(box), 4, 0)

	mascotInView := func() bool {
		for _, row := range frame(s, buf) {
			if strings.HasPrefix(row, "│ ") && strings.ContainsAny(row, "▀▄") {
				return true
			}
		}
		return false
	}
	agree := func(step string) bool {
		t.Helper()
		inView := mascotInView()
		if shown := pet.visibleRows() != nil; shown == inView {
			t.Fatalf("%s: pet shown = %v, mascot in view = %v", step, shown, inView)
		}
		return inView
	}
	if !agree("banner") {
		t.Fatal("banner mascot not in view at start")
	}
	writeLines(s, 1, 40)
	if agree("after output") {
		t.Fatal("banner still in view after 40 lines")
	}

	// Scrolling up line by line: the pet goes as soon as a mascot row comes
	// into view and stays away while one is there.
	s.scrollToTop()
	if !agree("top") {
		t.Fatal("mascot not in view at the top")
	}
	seen := false
	for i := range 60 {
		s.scrollBy(1)
		if !agree("scrolled " + strconv.Itoa(i)) {
			seen = true
		}
	}
	if !seen {
		t.Fatal("scrolling down never took the mascot out of view")
	}

	// The pet in the dock takes rows from the view but does not change the
	// answer, so it cannot flicker in and out.
	s.scrollToTop()
	for i := range 40 {
		s.scrollBy(1)
		before := pet.visibleRows() != nil
		writeDock(s, []byte("pet\r\npet\r\npet\r\n"+box), 7, 3)
		after := pet.visibleRows() != nil
		writeDock(s, []byte(box), 4, 0)
		if before != after {
			t.Fatalf("scroll %d: the pet's own rows changed whether it shows (%v then %v)", i, before, after)
		}
	}

	// The banner is drawn again in another width, with the mascot where that has
	// room for it.
	for width, want := range map[int]bool{70: true, 50: false} {
		tty.resize(width, 24)
		s.jumpToBottom()
		agree("narrow, bottom")
		s.scrollToTop()
		if agree("narrow, top") != want {
			t.Fatalf("%d columns: the mascot is in view: %v, want %v", width, !want, want)
		}
	}
	tty.resize(80, 24)
	s.jumpToBottom()
	agree("wide again, bottom")
	s.scrollToTop()
	agree("wide again, top")
}

func TestFullscreenPetShowsOnceTheBannerIsDroppedFromScrollback(t *testing.T) {
	t.Parallel()

	styles := NewStyles(false)
	s, _ := newTestScreen(t, 80, 24, false)
	r := NewRenderer(s, styles)
	pet := NewAxolotlPet(styles)
	r.AttachPet(pet)
	r.Banner(welcomeBanner(80, false))
	s.scrollToTop()
	if pet.visibleRows() != nil {
		t.Fatal("pet shown with the banner in view")
	}
	writeLines(s, 0, maxScreenLines)
	s.scrollToTop()
	if pet.visibleRows() == nil {
		t.Error("pet hidden although the banner was dropped")
	}
}

// introScreen is a classic Screen on a cols x rows scrollTerm with the
// greeting's clock under the test's control.
func introScreen(t *testing.T, cols, rows int) (*Screen, *scrollTerm, *lockedClock) {
	t.Helper()
	term := newScrollTerm(cols, rows)
	s := NewScreen(term, screenTTY{cols, rows}, NewStyles(false))
	clock := &lockedClock{t: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)}
	s.now = clock.now
	t.Cleanup(func() {
		s.mu.Lock()
		s.dropIntroLocked()
		s.mu.Unlock()
	})
	return s, term, clock
}

func stepIntro(s *Screen, clock *lockedClock, d time.Duration) {
	clock.add(d)
	s.mu.Lock()
	s.introStepLocked()
	s.mu.Unlock()
}

func introRunning(s *Screen) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.intro != nil
}

func TestBannerIntroGreetsForASecondThenKeepsTheIdleFrame(t *testing.T) {
	t.Parallel()

	s, term, clock := introScreen(t, 80, 24)
	r := NewRenderer(s, NewStyles(false))
	r.Banner(welcomeBanner(80, true))
	r.BlankLine()
	idle, happy, blink := spriteCells(t, "idle"), spriteCells(t, "happy"), spriteCells(t, "blink")
	if !sameCells(term.mascotRows(), happy) {
		t.Fatal("the greeting does not start on the happy frame")
	}
	frames := map[string]bool{}
	name := func() string {
		switch got := term.mascotRows(); {
		case sameCells(got, idle):
			return "idle"
		case sameCells(got, happy):
			return "happy"
		case sameCells(got, blink):
			return "blink"
		}
		return "garbled"
	}
	for i := range 19 {
		stepIntro(s, clock, 50*time.Millisecond)
		frames[name()] = true
		if i%4 == 0 {
			if r.Line("output while it plays"); name() == "garbled" {
				t.Fatal("output during the greeting garbled the mascot")
			}
		}
	}
	if !introRunning(s) {
		t.Fatal("greeting ended before a second")
	}
	if !frames["happy"] || !frames["blink"] || !frames["idle"] || frames["garbled"] {
		t.Errorf("frames seen: %v", frames)
	}
	stepIntro(s, clock, 50*time.Millisecond)
	if introRunning(s) {
		t.Error("greeting still running after a second")
	}
	if name() != "idle" {
		t.Errorf("greeting ended on %s, want idle", name())
	}
	before := len(term.mascotRows())
	stepIntro(s, clock, time.Second)
	r.Line("later")
	if name() != "idle" || len(term.mascotRows()) != before {
		t.Error("the mascot changed after the greeting")
	}
}

func TestBannerIntroStopsCleanlyWhenTheTerminalIsTooShort(t *testing.T) {
	t.Parallel()

	// 80x14: the banner fits, but the input box under it pushes the
	// mascot's top row into the scrollback.
	s, term, _ := introScreen(t, 80, 14)
	styles := NewStyles(false)
	r := NewRenderer(s, styles)
	r.Banner(welcomeBanner(80, true))
	r.BlankLine()
	ed := NewEditor(EditorOptions{
		In: strings.NewReader("hi\r"), Out: s, Terminal: screenTTY{80, 14}, Styles: styles, Screen: s,
		Status: func() (string, Tone) { return "? for shortcuts", ToneNormal },
	})
	if _, err := ed.ReadLine(context.Background(), "> "); err != nil {
		t.Fatalf("ReadLine: %v", err)
	}
	if introRunning(s) {
		t.Error("greeting kept running with the mascot partly scrolled away")
	}
	if got := term.mascotRows(); !sameCells(got, spriteCells(t, "idle")) {
		t.Errorf("a greeting frame stayed in the scrollback or on screen (%d rows)", len(got))
	}
}

func TestTypingDuringTheIntroReachesTheInput(t *testing.T) {
	t.Parallel()

	s, term, clock := introScreen(t, 80, 24)
	styles := NewStyles(false)
	r := NewRenderer(s, styles)
	pet := NewAxolotlPet(styles)
	r.AttachPet(pet)
	r.Banner(welcomeBanner(80, true))
	r.BlankLine()
	ed := NewEditor(EditorOptions{In: strings.NewReader("hello\r"), Out: s, Terminal: screenTTY{80, 24}, Styles: styles, Screen: s, Pet: pet})
	line, err := ed.ReadLine(context.Background(), "> ")
	if err != nil || line != "hello" {
		t.Fatalf("ReadLine during the greeting = %q, %v", line, err)
	}
	if !introRunning(s) {
		t.Error("typing stopped the greeting; it should play on")
	}
	stepIntro(s, clock, time.Second)
	if !sameCells(term.mascotRows(), spriteCells(t, "idle")) {
		t.Error("the mascot is not idle after the greeting")
	}
	term.mu.Lock()
	defer term.mu.Unlock()
	found := false
	for _, row := range term.scr {
		found = found || strings.Contains(cellsText(row), "> hello")
	}
	if !found {
		t.Error("the typed line is not on screen")
	}
}

func TestBannerIntroOnlyForTheColorSpriteOnAScreen(t *testing.T) {
	t.Parallel()

	styles := NewStyles(false)
	// Not a terminal Screen (a pipe, -p): nothing moves.
	var plain bytes.Buffer
	NewRenderer(&plain, styles).Banner(welcomeBanner(80, true))
	if strings.Contains(plain.String(), "\x1b7") {
		t.Error("banner on a plain writer animates")
	}
	for name, info := range map[string]BannerInfo{
		"custom text mascot": {Version: "v", CWD: "/", Mascot: "o_o", Width: 80, Intro: true},
		"intro not asked":    welcomeBanner(80, false),
	} {
		s, _, _ := introScreen(t, 80, 24)
		NewRenderer(s, styles).Banner(info)
		if introRunning(s) {
			t.Errorf("%s: greeting started", name)
		}
	}
}

func TestFullscreenIntroDrawsOverTheViewAndLeavesTheTranscriptIdle(t *testing.T) {
	t.Parallel()

	const yellow = "255;209;102" // only the happy frame has it
	styles := NewStyles(false)
	buf := &syncBuf{}
	s := NewScreen(buf, screenTTY{80, 24}, styles)
	clock := &lockedClock{t: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)}
	s.now = clock.now
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	r := NewRenderer(s, styles)
	r.Banner(welcomeBanner(80, true))
	r.BlankLine()
	render := func() string {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.prev = nil
		mark := len(buf.String())
		s.renderLocked()
		return buf.String()[mark:]
	}
	if !strings.Contains(render(), yellow) {
		t.Fatal("the first frame does not show the greeting")
	}
	stepIntro(s, clock, 300*time.Millisecond)
	if strings.Contains(render(), yellow) {
		t.Error("the idle step still shows the greeting frame")
	}
	stepIntro(s, clock, 700*time.Millisecond)
	if introRunning(s) {
		t.Error("greeting still running after a second")
	}
	if strings.Contains(render(), yellow) {
		t.Error("greeting frame left in the view")
	}
	mark := len(buf.String())
	s.exit()
	if strings.Contains(buf.String()[mark:], yellow) {
		t.Error("greeting frame in the transcript printed on exit")
	}
}

func TestPillTakesThePetsPlaceWhileScrolledUp(t *testing.T) {
	t.Parallel()

	s, buf := newTestScreen(t, 80, 24, false)
	writeLines(s, 1, 60)
	writeDock(s, []byte("pet1\r\npet2\r\npet3\r\nrule\r\n> \r\nrule\r\nfooter"), 7, 3)
	if rows := frame(s, buf); rows[19] != "pet3" || rows[20] != "rule" {
		t.Fatalf("pet not above the box at the bottom: %q", rows[16:21])
	}
	s.scrollBy(-10)
	rows := frame(s, buf)
	if rows[17] != "" || rows[18] != "" || !strings.Contains(rows[19], "Jump to bottom") || rows[20] != "rule" {
		t.Errorf("while scrolled up the pill should sit right above the box with no pet half drawn: %q", rows[16:21])
	}
}
