package ui

import (
	"time"
	"unicode/utf8"
)

// TimelineMark is an instant on the timeline bar where a fact starts or ends.
type TimelineMark struct {
	At time.Time
	// End marks the fact being invalidated or superseded at At.
	End bool
}

// Timeline bar glyphs.
const (
	tlTrack  = '─'
	tlTick   = '┼'
	tlLeft   = '├'
	tlRight  = '┤'
	tlStart  = '▴'
	tlEnd    = '▾'
	tlBoth   = '◆'
	tlCursor = '●'
)

// timelineBar is a timeline row under construction: the track, one glyph and
// one style per column, over the range it covers.
type timelineBar struct {
	from, to time.Time
	span     time.Duration
	track    []rune
	styles   []graphStyle
}

// newTimelineBar is a bar of tw columns, starting as bare line.
func newTimelineBar(from, to time.Time, span time.Duration, tw int) timelineBar {
	b := timelineBar{from: from, to: to, span: span}
	b.track = make([]rune, tw)
	b.styles = make([]graphStyle, tw)
	for i := range b.track {
		b.track[i], b.styles[i] = tlTrack, gsEdgeMid
	}
	return b
}

// column is the track column of an instant; ok is false outside the range.
func (b *timelineBar) column(t time.Time) (int, bool) {
	if t.Before(b.from) || t.After(b.to) {
		return 0, false
	}
	if b.span <= 0 || len(b.track) == 1 {
		return 0, true
	}
	return int((float64(t.Sub(b.from))/float64(b.span))*float64(len(b.track)-1) + 0.5), true
}

// markTicks puts a tick at every round date inside the range, leaving the two
// edge columns to the range ends.
func (b *timelineBar) markTicks() {
	tw := len(b.track)
	timelineTicks(b.from, b.to, tw, func(t time.Time) {
		if p, ok := b.column(t); ok && p > 0 && p < tw-1 {
			b.track[p] = tlTick
		}
	})
	if tw >= 2 {
		b.track[0], b.track[tw-1] = tlLeft, tlRight
	}
}

// markFacts puts a marker at every fact's instant, over the ticks.
func (b *timelineBar) markFacts(marks []TimelineMark) {
	for _, m := range marks {
		p, ok := b.column(m.At)
		if !ok {
			continue
		}
		b.track[p], b.styles[p] = factMark(b.track[p], m.End)
	}
}

// factMark is the glyph and style of a fact starting or ending on a column
// that already shows on: the two together become one diamond.
func factMark(on rune, end bool) (rune, graphStyle) {
	if (on == tlStart && end) || (on == tlEnd && !end) || on == tlBoth {
		return tlBoth, gsEdgeMid
	}
	if end {
		return tlEnd, gsTimeEnd
	}
	return tlStart, gsTimeStart
}

// markCursor puts the cursor over whatever its column shows.
func (b *timelineBar) markCursor(cursor time.Time) {
	if p, ok := b.column(cursor); ok {
		b.track[p], b.styles[p] = tlCursor, gsFocus
	}
}

// render draws the text left of the track, the track with a colour change
// only where the style changes, the text right of it, and the cursor's date.
func (b *timelineBar) render(st Styles, left, right, at string) string {
	var out []byte
	out = append(out, left...)
	cur := gsNone
	for i, g := range b.track {
		s := b.styles[i]
		if st.NoColor() {
			s = gsNone
		}
		if s != cur {
			if cur != gsNone {
				out = append(out, sgrReset...)
			}
			out = append(out, graphSGR[s]...)
			cur = s
		}
		out = utf8.AppendRune(out, g)
	}
	if cur != gsNone {
		out = append(out, sgrReset...)
	}
	out = append(out, right...)
	if at != "" {
		out = append(out, st.Bold(at)...)
	}
	return string(out)
}

// RenderTimeline draws one row exactly width columns wide: the start date,
// a track from `from` to `to` with ticks at round dates, markers where facts
// start (▴) and end (▾), the cursor (●) at the selected instant, the end
// date, and the cursor's date.
func RenderTimeline(st Styles, width int, from, to, cursor time.Time, marks []TimelineMark) string {
	if width <= 0 {
		return ""
	}
	span := to.Sub(from)
	left, right := timelineEdge(from, span)+" ", " "+timelineEdge(to, span)
	at := "  at " + timelineCursor(cursor, span)
	tw := width - len(left) - len(right) - len(at)
	if tw < 8 {
		at = ""
		tw = width - len(left) - len(right)
	}
	if tw < 8 {
		left, right, tw = "", "", width
	}
	bar := newTimelineBar(from, to, span, tw)
	bar.markTicks()
	bar.markFacts(marks)
	bar.markCursor(cursor)
	return bar.render(st, left, right, at)
}

// timelineEdge formats a range end as compactly as the span allows.
func timelineEdge(t time.Time, span time.Duration) string {
	switch {
	case span >= 365*24*time.Hour:
		return t.Format("Jan 2006")
	case span >= 2*24*time.Hour:
		return t.Format("02 Jan 06")
	}
	return t.Format("02 Jan 15:04")
}

func timelineCursor(t time.Time, span time.Duration) string {
	if span >= 2*24*time.Hour {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04")
}

// tickStep is a calendar step for timeline ticks.
type tickStep struct {
	unit   byte // 'h' hour, 'd' day, 'm' month, 'y' year
	n      int
	approx time.Duration
}

var tickSteps = func() []tickStep {
	const day = 24 * time.Hour
	return []tickStep{
		{'h', 1, time.Hour}, {'h', 6, 6 * time.Hour},
		{'d', 1, day}, {'d', 7, 7 * day},
		{'m', 1, 30 * day}, {'m', 3, 91 * day}, {'m', 6, 182 * day},
		{'y', 1, 365 * day}, {'y', 2, 730 * day}, {'y', 5, 1826 * day},
		{'y', 10, 3652 * day}, {'y', 50, 18262 * day}, {'y', 100, 36525 * day},
	}
}()

// timelineTicks calls fn at round dates between from and to, choosing the
// finest calendar step that leaves at least six columns between ticks.
func timelineTicks(from, to time.Time, tw int, fn func(time.Time)) {
	span := to.Sub(from)
	if span <= 0 {
		return
	}
	limit := tw / 6
	for _, s := range tickSteps {
		if int(span/s.approx) > limit {
			continue
		}
		y, m, d := from.Date()
		loc := from.Location()
		var t time.Time
		switch s.unit {
		case 'h':
			t = time.Date(y, m, d, from.Hour()-from.Hour()%s.n, 0, 0, 0, loc)
		case 'd':
			t = time.Date(y, m, d, 0, 0, 0, 0, loc)
		case 'm':
			t = time.Date(y, m-(m-1)%time.Month(s.n), 1, 0, 0, 0, 0, loc)
		default:
			t = time.Date(y-y%s.n, 1, 1, 0, 0, 0, 0, loc)
		}
		for i := 0; i <= limit+2 && !t.After(to); i++ {
			if t.After(from) {
				fn(t)
			}
			switch s.unit {
			case 'h':
				t = t.Add(time.Duration(s.n) * time.Hour)
			case 'd':
				t = t.AddDate(0, 0, s.n)
			case 'm':
				t = t.AddDate(0, s.n, 0)
			default:
				t = t.AddDate(s.n, 0, 0)
			}
		}
		return
	}
}

// RenderLegend draws one row exactly width columns wide: each group's mark
// and name, then how current and superseded facts are drawn. Groups that do
// not fit are left out; the line kinds always come last.
func RenderLegend(st Styles, width int, groups []string) string {
	if width <= 0 {
		return ""
	}
	const kinds = "─ current  ┄ superseded"
	kindsW := utf8.RuneCountInString(kinds)
	reserve := kindsW
	if width < kindsW {
		reserve = 0
	}
	var b []byte
	used := 0
	var clusters []labelCluster
	for i, g := range groups {
		var lab graphLabel
		lab, clusters = appendLabel(clusters[:0], g)
		end, w, ell := cutLabel(lab, clusters, 16)
		item := 2 + w + 2 // mark, space, name, gap
		if used+item+reserve > width {
			break
		}
		mark := string(groupGlyph(i, false))
		if !st.NoColor() {
			mark = graphSGR[groupStyle(i, 1)] + mark + sgrReset
		}
		b = append(b, mark...)
		b = append(b, ' ')
		for k := lab.c0; k < end; k++ {
			b = append(b, lab.text[clusters[k].start:clusters[k].end]...)
		}
		if ell {
			b = append(b, "…"...)
		}
		b = append(b, "  "...)
		used += item
	}
	if used+kindsW <= width {
		b = append(b, st.Dim("─ current")...)
		b = append(b, "  "...)
		old := "┄ superseded"
		if !st.NoColor() {
			old = graphSGR[gsEdgeOld] + old + sgrReset
		}
		b = append(b, old...)
		used += kindsW
	}
	for ; used < width; used++ {
		b = append(b, ' ')
	}
	return string(b)
}
