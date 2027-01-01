package ui

import (
	"bytes"
	"cmp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// ctrl+f in fullscreen finds a text in what the user sees: the conversation with the texts
// behind its folded lines, or the page that is open in its place. The Screen has the rows
// and draws the field over its last one; find_keys.go has the keys.

const (
	findLabel = "find: "
	// findPause is how long rows that arrive wait until they are looked through, and at
	// least findRest times as long as that takes.
	findPause = 200 * time.Millisecond
	findRest  = 10
	// maxFoldStops bounds the matches in one folded text that enter goes to.
	// ponytail: a letter is a thousand times in a long output; who looks for that types on.
	maxFoldStops = 200
)

// finder is an open search.
type finder struct {
	typed  string
	query  []byte // typed as it is compared, empty for nothing
	exact  bool   // typed has accents, so they count
	known  map[string]string
	foldOf func(link string) (text string, ok bool)
	folds  map[string][]byte // the texts behind the lines as they are compared

	over   bool      // it looks through the page over the conversation
	rows   foundRows // of what it looks through
	page   foundRows // of the page that a folded text is open on
	stops  []findStop
	at     int // the stop that is shown, -1 for none
	origin int // the row that typing looks on from, counted with the dropped ones
	seen   findState
	asked  bool          // for something else than the stops are for
	took   time.Duration // the last look through all rows
	paused *time.Timer
}

// findStop is a place that enter goes to: a match in the rows, or one of the many in the
// text behind a folded line.
type findStop struct {
	off       int // in the text of the rows
	link      string
	nth, many int
}

// findState tells whether there is something new to look through.
type findState struct {
	t, page               *vt
	laid, pageLaid        int
	lines, live, row, col int
	dropped               int
}

// foundRows are the rows of a page as one text to compare with: in lower case, blanks as
// one, a row that goes on with the one above joined to it.
type foundRows struct {
	t     *vt
	laid  int
	base  int   // how many rows were dropped before the first
	at    []int // where each row begins in text, and the end of the last one
	text  []byte
	hits  [][2]int // where the matches begin and end
	folds []foldedRow
}

// foldedRow is a row that stands for a longer text, and the rows of the block around it.
type foldedRow struct {
	link          string
	row, from, to int
}

func addBlank(text []byte) []byte {
	if n := len(text); n > 0 && text[n-1] > ' ' {
		return append(text, ' ')
	}
	return text
}

func addLineEnd(text []byte) []byte {
	if n := len(text); n > 0 && text[n-1] != '\n' {
		return append(text, '\n')
	}
	return text
}

func (f *finder) fold(text string) string {
	if f.exact {
		return norm.NFC.String(strings.ToLower(text))
	}
	return FoldName(text)
}

// addCell adds what stands in a cell to text.
func (f *finder) addCell(text []byte, ch string) []byte {
	switch {
	case ch == "": // the right half of a wide one
		return text
	case len(ch) == 1 && ch[0] > ' ' && ch[0] < utf8.RuneSelf:
		if ch[0] >= 'A' && ch[0] <= 'Z' {
			return append(text, ch[0]+'a'-'A')
		}
		return append(text, ch[0])
	case strings.TrimSpace(ch) == "":
		return addBlank(text)
	}
	folded, ok := f.known[ch]
	if !ok {
		folded = f.fold(ch)
		f.known[ch] = folded
	}
	return append(text, folded...)
}

// lines is text that is in no cells as it is compared.
func (f *finder) lines(text string) []byte {
	var out []byte
	for line := range strings.Lines(TermSafe(text)) {
		out = addLineEnd(out)
		for _, r := range f.fold(line) {
			if unicode.IsSpace(r) {
				out = addBlank(out)
			} else {
				out = utf8.AppendRune(out, r)
			}
		}
	}
	return out
}

// ask sets what is looked for. Accents count only when some are typed.
func (f *finder) ask(typed string) {
	exact := norm.NFC.String(strings.ToLower(typed)) != FoldName(typed)
	if f.known == nil || exact != f.exact {
		f.exact, f.known, f.folds, f.seen = exact, map[string]string{}, map[string][]byte{}, findState{}
	}
	f.typed, f.query, f.at, f.asked = typed, bytes.TrimRight(f.lines(typed), " "), -1, true
}

// read takes the rows of p.
func (r *foundRows) read(f *finder, p *page) {
	t := p.vt
	*r = foundRows{t: t, laid: t.laid, base: t.dropped, at: r.at[:0], text: r.text[:0], hits: r.hits}
	for i := range len(t.lines) - min(p.live, len(t.lines)) {
		l := t.lines[i]
		switch {
		case l.cont:
		case i > 0 && l.block != 0 && l.block == t.lines[i-1].block:
			r.text = addBlank(r.text)
		default:
			r.text = addLineEnd(r.text)
		}
		r.at = append(r.at, len(r.text))
		t.scratch = t.appendCells(t.scratch[:0], i)
		link := uint16(0)
		for _, c := range t.scratch[min(l.pad, len(t.scratch)):] {
			r.text = f.addCell(r.text, c.ch)
			if c.link != 0 && isFold(t.links[c.link]) {
				link = c.link
			}
		}
		if link != 0 {
			r.folds = append(r.folds, foldedRow{t.links[link], i, t.blockEdge(i, -1), t.blockEdge(i, 1)})
		}
	}
	r.at = append(r.at, len(r.text))
}

// search finds the matches in the rows.
func (r *foundRows) search(query []byte) {
	r.hits = r.hits[:0]
	for from := 0; len(query) > 0; {
		i := bytes.Index(r.text[from:], query)
		if i < 0 {
			break
		}
		from += i + len(query)
		r.hits = append(r.hits, [2]int{from - len(query), from})
	}
}

// blockEdge is the last row of the block that row r belongs to, in the direction by.
func (t *vt) blockEdge(r, by int) int {
	id := t.lines[r].block
	for id != 0 && r+by >= 0 && r+by < len(t.lines) && t.lines[r+by].block == id {
		r += by
	}
	return r
}

// rowAt is the row that has the place off of the text.
func (r *foundRows) rowAt(off int) int {
	return max(0, min(sort.SearchInts(r.at, off+1), len(r.at)-1)-1)
}

// offAt is where a row, counted with the dropped ones, begins in the text.
func (r *foundRows) offAt(row int) int {
	return r.at[min(max(0, row-r.base), len(r.at)-1)]
}

// hitsFrom are the matches that end behind off.
func (r *foundRows) hitsFrom(off int) [][2]int {
	return r.hits[sort.Search(len(r.hits), func(i int) bool { return r.hits[i][1] > off }):]
}

// shownOf counts the matches in the rows from up to to that are a part of text, and not the name of the
// command or what it came to.
func (r *foundRows) shownOf(text []byte, from, to int) (n int) {
	for i := from; i < to; i++ {
		row := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(r.text[r.at[i]:r.at[i+1]]), []byte("⎿")))
		row = bytes.TrimSuffix(row, []byte("…")) // one that was cut
		if len(row) > 0 && bytes.Contains(text, row) {
			n += len(r.hitsFrom(r.at[i])) - len(r.hitsFrom(r.at[i+1]))
		}
	}
	return n
}

// places are the stops in the rows, and those in the folded texts that the rows around their lines do not
// show anyway.
func (f *finder) places() []findStop {
	stops := make([]findStop, 0, len(f.rows.hits))
	for _, h := range f.rows.hits {
		stops = append(stops, findStop{off: h[0]})
	}
	if f.over || f.foldOf == nil || len(f.query) == 0 {
		return stops
	}
	for _, d := range f.rows.folds {
		text, ok := f.folds[d.link]
		if !ok {
			if raw, kept := f.foldOf(d.link); kept {
				text = f.lines(raw)
			}
			f.folds[d.link] = text
		}
		// What the rows show of it is its beginning above the line, and its end below.
		many, above := bytes.Count(text, f.query), f.rows.shownOf(text, d.from, d.row)
		below := f.rows.shownOf(text, d.row+1, d.to+1)
		for nth := above; nth < min(many-below, above+maxFoldStops); nth++ {
			stops = append(stops, findStop{off: f.rows.at[d.row], link: d.link, nth: nth, many: many})
		}
	}
	slices.SortStableFunc(stops, func(a, b findStop) int { return cmp.Compare(a.off, b.off) })
	return stops
}

// shown is where the stop that is shown lies: the rows and the match in them, if any.
func (f *finder) shown() (rows *foundRows, hit int, ok bool) {
	if f.at < 0 {
		return nil, 0, false
	}
	stop := f.stops[f.at]
	if stop.link == "" {
		return &f.rows, stop.off, true
	}
	// The name above the text on its page can have matches too, so it is counted from the end.
	n := len(f.page.hits)
	if n == 0 {
		return nil, 0, false
	}
	return &f.page, f.page.hits[min(max(0, n-stop.many+stop.nth), n-1)][0], true
}

// link is the folded text that the stop that is shown lies in, or "".
func (f *finder) link() string {
	if f.at < 0 {
		return ""
	}
	return f.stops[f.at].link
}

// nearest is the first stop from the origin on, or the last one before it.
func (f *finder) nearest() int {
	from := f.rows.offAt(f.origin)
	if i := slices.IndexFunc(f.stops, func(p findStop) bool { return p.off >= from }); i >= 0 {
		return i
	}
	return len(f.stops) - 1
}

// startFind opens the field. foldOf has the text behind a folded line.
func (s *Screen) startFind(foldOf func(link string) (text string, ok bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return
	}
	s.finder = &finder{foldOf: foldOf, over: s.flipped, origin: s.vt.dropped + s.viewTopLocked(s.layoutLocked())}
	s.finder.ask("")
	s.scheduleLocked()
}

// endFind closes the field. The view stays where it is.
func (s *Screen) endFind() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropFinderLocked()
	if s.on {
		s.scheduleLocked()
	}
}

func (s *Screen) dropFinderLocked() {
	if s.finder != nil && s.finder.paused != nil {
		s.finder.paused.Stop()
	}
	s.finder = nil
}

// find looks for what is typed and goes to the match nearest to where the search began, or
// by stops on from the one that is shown. It returns the folded text that has to be open
// before showFound can show the match, or "".
func (s *Screen) find(typed string, by int) (link string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.finder
	if f == nil {
		return ""
	}
	if typed != f.typed {
		f.ask(typed)
	}
	s.lookLocked()
	if n := len(f.stops); by != 0 && f.at >= 0 {
		f.at = (f.at + by + n) % n
		f.origin = f.rows.base + f.rows.rowAt(f.stops[f.at].off)
	} else {
		f.at = f.nearest()
	}
	s.scheduleLocked()
	return f.link()
}

// showFound has the match in view, and holds the view there while text arrives.
func (s *Screen) showFound() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finder == nil {
		return
	}
	s.lookLocked()
	rows, hit, ok := s.finder.shown()
	if !ok || rows.t != s.vt {
		return
	}
	g := s.layoutLocked()
	top, row := s.viewTopLocked(g), rows.rowAt(hit)
	if row < top || row >= top+max(1, g.v-1) { // the last one is where the pill will be
		top = min(max(0, row-g.v/2), max(0, g.c-g.v))
	}
	s.follow, s.topAbs = false, top+s.vt.dropped
	s.scheduleLocked()
}

// holdsLocked reports whether the view stays where a match is, also at the end.
func (s *Screen) holdsLocked() bool { return s.finder != nil && s.finder.at >= 0 }

// soughtLocked are the page that the search looks through and the other one.
func (s *Screen) soughtLocked() (p, other *page) {
	if s.flipped != s.finder.over {
		return &s.other, &s.page
	}
	return &s.page, &s.other
}

func (s *Screen) findStateLocked() findState {
	s.finder.over = s.finder.over && s.paged
	p, other := s.soughtLocked()
	st := findState{
		t: p.vt, laid: p.vt.laid, lines: len(p.vt.lines), live: p.live, row: p.vt.row, col: p.vt.col,
		dropped: p.vt.dropped,
	}
	if s.paged && !s.finder.over && other.vt != nil {
		st.page, st.pageLaid = other.vt, other.vt.laid
	}
	return st
}

// lookLocked finds the matches anew when something changed. The one that is shown stays:
// rows come at the end and go at the top.
func (s *Screen) lookLocked() {
	f, now := s.finder, s.findStateLocked()
	if now == f.seen && !f.asked {
		return
	}
	if f.at >= 0 && f.seen.t == now.t && f.seen.laid == now.laid {
		gone := f.rows.offAt(now.dropped)
		f.at = max(0, f.at-sort.Search(len(f.stops), func(i int) bool { return f.stops[i].off >= gone }))
	}
	if now != f.seen {
		begin := time.Now()
		p, other := s.soughtLocked()
		f.rows.read(f, p)
		if f.page = (foundRows{}); now.page != nil {
			f.page.read(f, other)
		}
		f.seen, f.took = now, time.Since(begin)
	}
	f.rows.search(f.query)
	f.page.search(f.query)
	f.stops, f.asked = f.places(), false
	f.at = min(f.at, len(f.stops)-1)
}

// followFindLocked finds the matches in what changed since the last frame: at once when the
// rows are others now, and after a pause when some arrived, as an answer brings them by the word.
func (s *Screen) followFindLocked() {
	f := s.finder
	if f == nil {
		return
	}
	switch now := s.findStateLocked(); {
	case now == f.seen:
	case now.t != f.seen.t || now.laid != f.seen.laid || now.page != f.seen.page || now.pageLaid != f.seen.pageLaid:
		s.lookLocked()
	case f.paused == nil:
		f.paused = time.AfterFunc(max(findPause, findRest*f.took), func() {
			defer crash.Recover()
			s.mu.Lock()
			defer s.mu.Unlock()
			if f.paused = nil; s.on && s.finder == f {
				s.lookLocked()
				s.scheduleLocked()
			}
		})
	}
}

// paintFoundLocked marks the matches among the cells of row r.
func (s *Screen) paintFoundLocked(r int, cells []cell) {
	f, t := s.finder, s.vt
	rows := &f.rows
	if f.page.t == t {
		rows = &f.page
	}
	i := r + t.dropped - rows.base
	if rows.t != t || rows.laid != t.laid || i < 0 || i+1 >= len(rows.at) {
		return // drawn before it was looked through
	}
	off := rows.at[i]
	hits := rows.hitsFrom(off)
	current, hit, ok := f.shown()
	ok = ok && current == rows
	text := slices.Clone(rows.text[max(0, off-1):off])
	marked, now := false, false
	for c := min(t.lines[r].pad, len(cells)); c < len(cells) && len(hits) > 0; c++ {
		if cells[c].w != 0 { // else it goes with the left half
			from := off
			text = f.addCell(text, cells[c].ch)
			off = rows.at[i] + len(text) - min(1, rows.at[i])
			for len(hits) > 0 && hits[0][1] <= from {
				hits = hits[1:]
			}
			marked = len(hits) > 0 && hits[0][0] < off && from < hits[0][1]
			now = marked && ok && hits[0][0] == hit
		}
		if marked {
			cells[c].st = s.foundStyle(cells[c].st, now)
		}
	}
}

// foundStyle is st for a match, and for the one that is shown.
func (s *Screen) foundStyle(st cellStyle, now bool) cellStyle {
	switch {
	case now && s.styles.NoColor():
		st.attrs |= attrInverse | attrBold
	case now:
		st = pillStyle
	case s.styles.NoColor():
		st.attrs |= attrUnderline
	default:
		st.attrs ^= attrInverse
	}
	return st
}

// line draws the field at most width columns wide, and returns where its caret is.
func (f *finder) line(st Styles, width int) (row string, caret int) {
	count := "type what to find"
	switch n := len(f.stops); {
	case len(f.query) == 0:
	case n == 0 && f.rows.base > 0:
		count = "not in the last " + FormatInt(maxScreenLines) + " lines"
	case n == 0:
		count = "no match"
	case f.at < 0:
		count = FormatInt(n) + " found"
	default:
		count = strconv.Itoa(f.at+1) + " of " + strconv.Itoa(n)
	}
	room := max(1, width-2-len(findLabel))
	typed, w := TermSafe(f.typed), 0
	clusters := splitGraphemes(typed)
	at := len(clusters)
	for at > 0 && w+clusterCols(clusters[at-1]) <= max(8, room/2) {
		at--
		w += clusterCols(clusters[at])
	}
	head := "  " + findLabel
	row = st.Dim(head) + strings.Join(clusters[at:], "")
	hint := []string{count, "esc closes"}
	if len(f.stops) > 1 {
		hint = []string{count, "enter next", "↑ before", "esc closes"}
	}
	if left := room - w - 3; left > minHintLabel {
		row += "   " + st.Dim(fitHint(left, "", hint...))
	}
	return row, len(head) + w
}
