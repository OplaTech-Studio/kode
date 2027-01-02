package ui

import (
	"cmp"
	"errors"
	"image"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// A ```chart block is drawn as bars or lines. The model writes one row for each
// value along the bottom, with a number for each series:
//
//	type: line
//	title: Tokens
//	series: in, out
//	Mon: 12, 3
//	Tue: 18, 5
//
// or a formula: x = 0..10 and y = sin(x), one y for each line. A heatmap has its columns
// in series; a scatter has x and y in each row, a histogram only values. With two ranges
// and z the block is a map.
const chartLang = "chart"

const (
	maxChartRows   = 2000
	maxChartSeries = 6
	maxChartCols   = 100
	chartHeight    = 14
	maxBarCols     = 8
	maxBarLabel    = 28
	chartCurveRes  = 400
	// The pixels of a cell in the picture of a chart.
	chartCellW, chartCellH = 12, 24
)

var chartColors = [maxChartSeries]color.RGBA{
	{74, 158, 236, 255}, {240, 158, 66, 255}, {70, 196, 134, 255}, {226, 108, 184, 255}, {150, 124, 246, 255}, {208, 180, 84, 255},
}

// Without colors the series differ by how dense their bars are.
var chartFills = [maxChartSeries]string{"█", "▓", "▒", "░", "▚", "▞"}

type chart struct {
	spent  int // the steps of formulas that it took, see spend
	title  string
	bars   bool
	series []string
	labels []string
	values [][]float64 // for each series, a value for each label; NaN for none
	lo, hi float64
	// xs are the ends of the x axis when it is one of numbers, in place of labels.
	xs []float64

	xName, yName string // of the axes

	points []planePoint
	arrows []plotArrow
	loops  []chartLoop
	joined bool // the points are a path
	// field is the height of a map, which takes work steps; env is for its own use.
	field func(env map[string]float64, x, y float64) float64
	work  int
	heat  bool // the values are a matrix
}

var errChart = errors.New("nothing to chart")

func parseChart(lines []string) (*chart, error) {
	c := &chart{}
	kind := ""
	var ranges []plotRange
	var defs []plotDef
	var rows []string
	for _, line := range splitDefs(lines) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		// A label may have the sign too: lr = 0.1: 3, 4
		if name, value, ok := cutDef(line); ok && !isWords(line) {
			d := newDef(name, value)
			name, value = d.name, d.text
			if from, to, ok := strings.Cut(value, ".."); ok {
				r, err := parseRange(name, from, to)
				if err != nil {
					return nil, err
				}
				ranges = append(ranges, r)
				continue
			}
			defs = append(defs, d)
			continue
		}
		key, value, colon := strings.Cut(line, ":")
		if title, ok := strings.CutPrefix(line, "title "); ok && !colon { // as mermaid has it
			key, value = "title", title
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "type":
			kind = strings.ToLower(value)
		case "title":
			c.title = value
		case "x", "xlabel", "x-axis", "x axis", "y", "ylabel", "y-axis", "y axis":
			if _, err := numbers([]string{value}); err == nil { // a row that is named so
				rows = append(rows, line)
			} else if key = strings.ToLower(strings.TrimSpace(key)); key[0] == 'x' {
				c.xName = value
			} else {
				c.yName = value
			}
		case "series":
			c.series = append(c.series, columnNames(value)...)
		case "path":
			c.joined = true
			if value != "" {
				rows = append(rows, value)
			}
		default:
			rows = append(rows, line)
		}
	}
	if len(rows) > maxChartRows {
		return nil, errChart
	}
	return c, c.fill(kind, ranges, defs, rows)
}

// fill makes the chart of kind from what the block says.
func (c *chart) fill(kind string, ranges []plotRange, defs []plotDef, rows []string) error {
	if len(ranges) > 0 { // sigmoid: 1/(1+exp(-x))
		rows = slices.DeleteFunc(rows, func(row string) bool {
			name, text, ok := strings.Cut(row, ":")
			_, err := numbers([]string{text})
			if !ok || err == nil || strings.Contains(row, arrowSigns) || strings.Contains(row, "→") {
				return false
			}
			defs = append(defs, plotDef{name: strings.TrimSpace(name), text: strings.TrimSpace(text)})
			return true
		})
	}
	switch {
	case kind == "scatter" || c.joined || len(ranges) == 2 || kind == "contour" || len(ranges) == 1 && len(rows) == 0:
		for _, row := range rows {
			if err := c.addPoint(row); err != nil {
				return err
			}
		}
		return c.plane(ranges, defs)
	case kind == "histogram":
		values, err := numbers(rows)
		if err == nil {
			err = c.histogram(values)
		}
		if err == nil {
			c.scale("bar")
		}
		return err
	}
	return c.table(kind, ranges, defs, rows)
}

// numbers are all that stand in rows, which may have a name each.
func numbers(rows []string) ([]float64, error) {
	var values []float64
	for _, row := range rows {
		_, after, named := strings.Cut(row, ":")
		if !named {
			after = row
		}
		for s := range strings.FieldsFuncSeq(after, func(r rune) bool { return strings.ContainsRune(", ;\t()[]|", r) }) {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil || !hasPlace(v) {
				return nil, errChart
			}
			values = append(values, v)
		}
	}
	return values, nil
}

// table takes a label and its values from each row, or the values of a formula.
func (c *chart) table(kind string, ranges []plotRange, defs []plotDef, rows []string) error {
	if len(rows) > 1 && len(c.series) == 0 && !strings.Contains(rows[0], ":") { // the names of the columns
		c.series = columnNames(rows[0])
		rows = rows[1:]
	}
	if kind != "heatmap" {
		rows = withoutThousands(rows, len(c.series))
	}
	for _, row := range rows {
		label, value, ok := cutLast(row, ":")
		if !ok {
			return errChart
		}
		if err := c.addRow(strings.TrimSpace(label), strings.TrimSpace(value)); err != nil {
			return err
		}
	}
	if len(ranges) == 1 {
		if err := c.sample(ranges[0], defs); err != nil {
			return err
		}
	}
	c.heat = kind == "heatmap"
	most := maxChartSeries
	if c.heat {
		most = maxHeatCols
	}
	if len(c.values) == 0 || len(c.values) > most {
		return errChart
	}
	c.nameColumns()
	if !c.heat {
		c.scale(kind)
	}
	return nil
}

// cutLast is strings.Cut around the last sep.
func cutLast(s, sep string) (before, after string, ok bool) {
	at := strings.LastIndex(s, sep)
	if at < 0 {
		return s, "", false
	}
	return s[:at], s[at+len(sep):], true
}

var thousands = textutil.Lazily(`\b\d{1,3}(?:,\d{3})+\b`)

// withoutThousands is rows with 1200 for 1,200, where that is one number: when the rows have one value
// each then, or as many as there are names, and had not as many before.
func withoutThousands(rows []string, names int) []string {
	values := func(rows []string) int { // in each row, -1 when they differ
		n := 0
		for i, row := range rows {
			_, value, _ := cutLast(row, ":")
			switch has := strings.Count(strings.TrimRight(value, ", "), ",") + 1; {
			case i == 0:
				n = has
			case n != has:
				return -1
			}
		}
		return n
	}
	joined := make([]string, len(rows))
	for i, row := range rows {
		label, value, ok := cutLast(row, ":")
		if !ok {
			return rows
		}
		joined[i] = label + ":" + thousands.Get().ReplaceAllStringFunc(value, func(s string) string { return strings.ReplaceAll(s, ",", "") })
	}
	named := func(n int) bool { return n == names || n == names-1 } // one may be that of the labels
	if was, is := values(rows), values(joined); is < 0 || was == is || names > 1 && named(was) || is > 1 && !named(is) {
		return rows
	}
	return joined
}

// columnNames are the names in a row, where a comma at its end begins no other one.
func columnNames(row string) []string {
	names := strings.Split(strings.TrimRight(row, ", "), ",")
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
	}
	return names
}

// nameColumns names the axes of a table by the names of its columns, which its first row or a line
// of their own may have, and the columns by their places when they have no names: two colors without a
// word are no chart.
func (c *chart) nameColumns() {
	if len(c.series) == len(c.values)+1 && !slices.Contains(c.labels, c.series[0]) { // the first is the one of the labels
		labels := &c.xName
		if c.heat {
			labels = &c.yName
		}
		*labels, c.series = cmp.Or(*labels, c.series[0]), c.series[1:]
	}
	switch {
	case c.heat:
	case len(c.values) == 1 && len(c.series) == 1:
		c.yName = cmp.Or(c.yName, c.series[0])
	case len(c.values) > 1 && len(c.series) != len(c.values):
		c.series = make([]string, len(c.values))
		for i := range c.series {
			c.series[i] = "value " + strconv.Itoa(i+1)
		}
	}
}

func (c *chart) addRow(label, value string) error {
	nums := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' })
	if len(nums) == 0 || len(c.labels) > 0 && len(nums) != len(c.values) {
		return errChart
	}
	for i, s := range nums {
		s = strings.TrimSpace(s)
		v, err := strconv.ParseFloat(strings.TrimRight(strings.TrimLeft(strings.ReplaceAll(s, "_", ""), "$€"), "%"), 64)
		if s == "-" || s == "" {
			v, err = math.NaN(), nil
		}
		if err != nil || !hasPlace(v) && !math.IsNaN(v) {
			return errChart
		}
		if len(c.labels) == 0 {
			c.values = append(c.values, nil)
		}
		c.values[i] = append(c.values[i], v)
	}
	c.labels = append(c.labels, label)
	return nil
}

// isDef reports whether a line with a "=" defines something. A label may have the sign
// too, as in "lr = 0.1: 3, 4", but a formula has a ":" only behind a "?".
func isDef(line string) bool { return !strings.Contains(line, ":") || strings.Contains(line, "?") }

// cutDef parts a definition at its "=", which is not one in brackets: Huber (d = 1) = x^2.
func cutDef(line string) (name, value string, ok bool) {
	depth, at := 0, -1
	for i, r := range line {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case '=':
			if depth > 0 || strings.HasPrefix(line[i+1:], "=") || i > 0 && strings.IndexByte("=<>!", line[i-1]) >= 0 {
				continue
			}
			if at >= 0 { // a name may say for which value it is: Huber d=1 = x^2
				if _, err := constant(line[at+1 : i]); err != nil {
					return line[:at], line[at+1:], isDef(line)
				}
			}
			at = i
		}
	}
	if at < 0 {
		return line, "", false
	}
	return line[:at], line[at+1:], isDef(line)
}

// helpers are the definitions that are there for others and no lines of their own: what
// y is made of, and a number that another one names. The defs stand in their order.
func helpers(defs []plotDef) map[string]bool {
	helps, ofY := map[string]bool{}, map[string]bool{"y": true}
	for i := len(defs) - 1; i >= 0; i-- {
		for _, d := range defs[:i] {
			if defs[i].uses(d.name) && (ofY[defs[i].name] || d.isNumber) {
				helps[d.name], ofY[d.name] = true, ofY[d.name] || ofY[defs[i].name]
			}
		}
	}
	return helps
}

var formulaNames = textutil.Lazily(`[\pL_][\pL\d_]*'*`)

// spend counts steps of formulas before they are taken. The limit is for the picture and not
// for each of its curves.
func (c *chart) spend(steps int) error {
	if c.spent += steps; c.spent > maxPlotSteps {
		return errChart
	}
	return nil
}

// sample turns formulas of x into lines.
func (c *chart) sample(x plotRange, ys []plotDef) error {
	if len(c.labels) > 0 || len(ys) == 0 {
		return errChart
	}
	work, err := compile(ys, []plotRange{x})
	if err == nil {
		err = c.spend(work * (chartCurveRes + 1))
	}
	if err != nil {
		return err
	}
	env := map[string]float64{}
	lines := make([][]float64, len(ys))
	for j := range chartCurveRes + 1 {
		env[x.name] = x.from + (x.to-x.from)*float64(j)/chartCurveRes
		for i, y := range ys { // each behind those that it uses
			v := y.f(env)
			env[y.name] = v
			if !hasPlace(v) {
				v = math.NaN()
			}
			lines[i] = append(lines[i], v)
		}
	}
	given := c.series
	c.series = nil
	helps := helpers(ys)
	var drawn []string
	for i, y := range ys {
		if helps[y.name] {
			continue
		}
		drawn = append(drawn, y.name)
		name := y.name + " = " + y.text
		if uniseg.StringWidth(name) > maxBarLabel && len(ys) > 1 && uniseg.StringWidth(y.name) > 1 {
			name = y.name
		}
		c.values, c.series = append(c.values, lines[i]), append(c.series, name)
	}
	if len(given) == len(c.values) {
		c.series = given
	}
	if len(slices.Compact(drawn)) == 1 { // the axis is that of a function, or of several y
		c.yName = cmp.Or(c.yName, drawn[0])
	}
	c.labels = make([]string, chartCurveRes+1)
	c.xs = []float64{x.from, x.to}
	return nil
}

// scale finds the values at the bottom and at the top. Bars begin at zero.
func (c *chart) scale(kind string) {
	var all []float64
	for _, s := range c.values {
		for _, v := range s {
			if !math.IsNaN(v) {
				all = append(all, v)
			}
		}
	}
	if len(all) == 0 {
		all = []float64{0}
	}
	slices.Sort(all)
	lo, hi := all[0], all[len(all)-1]
	if low, high := all[len(all)/50], all[len(all)-1-len(all)/50]; c.xs != nil && high > low && hi-lo > 6*(high-low) {
		lo, hi = low, high // a pole does not flatten the rest
	}
	c.bars = lo >= 0 && c.xs == nil && (kind == "bar" || kind == "" && len(c.labels) <= 24)
	if c.bars || lo > 0 && lo < (hi-lo)/2 {
		lo = 0
	}
	c.lo, c.hi = widen(lo, hi)
	if steps := c.yTicks(); len(steps) > 1 {
		step := steps[1] - steps[0]
		c.hi = math.Ceil(c.hi/step-1e-9) * step
		c.lo = math.Floor(c.lo/step+1e-9) * step
	}
}

func (c *chart) xTicks() []float64 {
	return c.ticks(c.xs[0], c.xs[1], func(p planePoint) float64 { return p.x })
}

func (c *chart) yTicks() []float64 {
	return c.ticks(c.lo, c.hi, func(p planePoint) float64 { return p.y })
}

// ticks are those from lo to hi, at whole numbers alone where all data are: there is no half of
// an epoch. A curve has a place between them.
func (c *chart) ticks(lo, hi float64, of func(planePoint) float64) []float64 {
	steps := ticks(lo, hi)
	isPart := func(v float64) bool { return math.Abs(v-math.Round(v)) > 1e-9 }
	curved := c.xs != nil && len(c.values) > 0 || c.field != nil || len(c.loops) > 0
	if curved || slices.ContainsFunc(c.ends(), func(p planePoint) bool { return isPart(of(p)) }) {
		return steps
	}
	for _, s := range c.values {
		if slices.ContainsFunc(s, isPart) {
			return steps
		}
	}
	return slices.DeleteFunc(steps, isPart)
}

// drawChart shows c in rows of text, with a picture for its lines where the
// terminal has them.
func (m *markdownStream) drawChart(c *chart) error {
	width := min(m.graphicWidth(), maxChartCols)
	if c.title != "" {
		if err := m.emitWrappedSpans([]styledSpan{{text: c.title, style: spanBold}}, "", 0, "", 0); err != nil {
			return err
		}
	}
	return m.emitRows(append(m.chartRows(c, width), c.legend(m.styles, width)...))
}

// chartRows are the rows of c with the names of its axes, which have rows of their own and take
// no width from it.
func (m *markdownStream) chartRows(c *chart, width int) (rows []string) {
	switch {
	case c.heat:
		rows = c.heatRows(m.styles, width)
	case c.xs != nil:
		rows = m.planeRows(c, width)
	case !c.bars:
		rows = m.lineRows(c, width)
	default:
		if rows = c.columnRows(m.styles, width); rows == nil {
			return c.barRows(m.styles, width)
		}
	}
	if c.yName != "" {
		rows = slices.Insert(rows, 0, m.styles.Dim(ellipsize(TermSafe(c.yName), width)))
	}
	return rows
}

// legendName is what a color of a chart stands for. fill is the series whose sign goes with it
// where there are no colors, and mark another sign, if there is one.
type legendName struct {
	color, fill int
	mark, name  string
}

func (c *chart) legendNames() (names []legendName) {
	add := func(i, fill int, mark, name string) {
		names = append(names, legendName{i % maxChartSeries, fill, mark, name})
	}
	beside := len(c.values)+len(c.loops) > 0 && !c.joined // a line has another color than they
	if groups := c.groups(); len(groups) > 1 || len(groups) == 1 && (groups[0] != "" || beside) {
		for i, name := range groups {
			add(i, 0, "●", cmp.Or(name, "points"))
		}
	}
	if !c.heat && len(c.series) == len(c.values) && (len(c.series) > 1 || c.xs != nil && c.field == nil) {
		for i, name := range c.series {
			add(i+c.lineColor(), i, "", name)
		}
	}
	for i, l := range c.loops {
		add(i+c.loopColor(), i+len(c.values), "", l.name)
	}
	for i, a := range c.arrows {
		if a.name != "" {
			add(i+c.arrowColor(), 0, "→", a.name)
		}
	}
	return names
}

// legend is the row that says which color is which.
func (c *chart) legend(st Styles, width int) []string {
	var names []string
	for _, l := range c.legendNames() {
		names = append(names, chartTint(st, l.color, cmp.Or(l.mark, chartFill(st, l.fill)))+" "+TermSafe(l.name))
	}
	if len(names) == 0 {
		return nil
	}
	rows := []string{names[0]}
	for _, name := range names[1:] {
		if last := rows[len(rows)-1] + "   " + name; visibleWidth(last) <= width {
			rows[len(rows)-1] = last
			continue
		}
		rows = append(rows, name)
	}
	for i := range rows {
		rows[i] = clipStyled(rows[i], width)
	}
	return rows
}

func chartTint(st Styles, series int, s string) string {
	if st.NoColor() {
		return s
	}
	c := chartColors[series]
	return "\x1b[38;2;" + strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B)) + "m" + s + sgrReset
}

func chartNumber(v float64) string {
	if math.IsNaN(v) {
		return ""
	}
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

// barRows are bars from left to right, one below the other, for long labels.
func (c *chart) barRows(st Styles, width int) []string {
	labelW, numW := 0, 0
	top := 0.0 // the longest bar takes all the room
	for _, l := range c.labels {
		labelW = max(labelW, min(maxBarLabel, width*3/5, uniseg.StringWidth(TermSafe(l))))
	}
	for _, s := range c.values {
		for _, v := range s {
			numW = max(numW, len(chartNumber(v)))
			if v > top {
				top = v
			}
		}
	}
	if c.xName != "" { // it stands over the labels, but not in place of the bars
		labelW = max(labelW, min(uniseg.StringWidth(TermSafe(c.xName)), maxBarLabel, width/4))
	}
	room := float64(max(4, width-labelW-numW-3))
	var rows []string
	if c.xName != "" || c.yName != "" {
		name := ellipsize(TermSafe(c.xName), labelW)
		name = strings.Repeat(" ", labelW-uniseg.StringWidth(name)) + name + " " + ellipsize(TermSafe(c.yName), max(1, width-labelW-1))
		rows = append(rows, st.Dim(strings.TrimRight(name, " ")))
	}
	for i, label := range c.labels {
		for k, s := range c.values {
			head := ""
			if k == 0 {
				head = ellipsize(TermSafe(label), labelW)
			}
			eighths := 0
			if s[i] > 0 {
				eighths = int(math.Round(s[i] / top * room * 8))
			}
			bar := strings.Repeat(chartFill(st, k), eighths/8)
			if rest := eighths % 8; rest > 0 && !st.NoColor() {
				bar += string([]rune("▏▎▍▌▋▊▉")[rest-1])
			}
			pad := strings.Repeat(" ", labelW-uniseg.StringWidth(head))
			rows = append(rows, st.Dim(pad+head)+" "+chartTint(st, k, bar)+" "+chartNumber(s[i]))
		}
	}
	return rows
}

func chartFill(st Styles, series int) string {
	if st.NoColor() {
		return chartFills[series]
	}
	return "█"
}

// columnRows are bars that stand side by side, or nil when there is no room for
// them or for their labels.
func (c *chart) columnRows(st Styles, width int) []string {
	axis, axisW := c.axis(chartHeight)
	slot := (width - axisW) / len(c.labels)
	barW := min(maxBarCols, (slot-1)/len(c.values))
	labelW := 0
	for _, l := range c.labels {
		labelW = max(labelW, uniseg.StringWidth(TermSafe(l)))
	}
	if barW < 1 || labelW >= max(barW*len(c.values)+1, slot) {
		return nil
	}
	slot = min(slot, max(barW*len(c.values)+3, labelW+2))
	var rows []string
	for r := range chartHeight {
		var b strings.Builder
		b.WriteString(axis[r])
		for i := range c.labels {
			b.WriteString(strings.Repeat(" ", (slot-barW*len(c.values))/2))
			for k, s := range c.values {
				eighths := 0
				if !math.IsNaN(s[i]) {
					eighths = int(math.Round((s[i]-c.lo)/(c.hi-c.lo)*chartHeight*8)) - (chartHeight-1-r)*8
				}
				cell := " "
				switch {
				case eighths >= 8:
					cell = chartFill(st, k)
				case eighths > 0 && !st.NoColor():
					cell = string([]rune("▁▂▃▄▅▆▇")[eighths-1])
				}
				b.WriteString(chartTint(st, k, strings.Repeat(cell, barW)))
			}
			b.WriteString(strings.Repeat(" ", slot-barW*len(c.values)-(slot-barW*len(c.values))/2))
		}
		rows = append(rows, b.String())
	}
	var foot strings.Builder
	foot.WriteString(strings.Repeat(" ", axisW))
	for _, l := range c.labels {
		l = TermSafe(l)
		left := (slot - uniseg.StringWidth(l)) / 2
		foot.WriteString(strings.Repeat(" ", left) + l + strings.Repeat(" ", max(0, slot-left-uniseg.StringWidth(l))))
	}
	rows = append(rows, st.Dim(strings.TrimRight(foot.String(), " ")))
	return append(rows, axisName(st, c.xName, axisW, slot*len(c.labels), width)...)
}

// axis is the left edge of each of h rows, with the round values on it.
func (c *chart) axis(h int) (rows []string, width int) {
	steps := c.yTicks()
	texts := make(map[int]string, len(steps))
	for _, v := range steps {
		row := min(h-1, int(math.Floor((c.hi-v)/(c.hi-c.lo)*float64(h))))
		texts[row] = tickText(v, steps)
		width = max(width, len(texts[row]))
	}
	for r := range h {
		mark := " │"
		if texts[r] != "" {
			mark = " ┤"
		}
		rows = append(rows, strings.Repeat(" ", width-len(texts[r]))+texts[r]+mark)
	}
	return rows, width + 2
}

// lineRows are lines over an axis, with labels below as many as have room.
func (m *markdownStream) lineRows(c *chart, width int) []string {
	axis, axisW := c.axis(chartHeight)
	cols := max(8, width-axisW)
	var area []string
	if m.links.imagesOn() && m.links.inCells.Load() {
		cols = min(cols, len(cellMarks))
		if data := encodeFast(c.linePicture(cols, chartHeight)); *m.imgBudget >= len(data) {
			*m.imgBudget -= len(data)
			area = kittyCells(data, cols, chartHeight)
		}
	}
	if area == nil {
		area = c.brailleRows(m.styles, cols, chartHeight)
	}
	rows := make([]string, 0, chartHeight+1)
	for i, row := range area {
		// The picture is given to the terminal before the first row, not within it.
		rows = append(rows, m.styles.Dim(axis[i])+row)
	}
	rows = append(rows, m.styles.Dim(strings.Repeat(" ", axisW)+c.bottom(cols)))
	return append(rows, axisName(m.styles, c.xName, axisW, cols, width)...)
}

// axisName is the row with the name of the x axis, under the middle of its cols columns. It may
// be longer than they are, up to width.
func axisName(st Styles, name string, before, cols, width int) []string {
	if name == "" {
		return nil
	}
	name = ellipsize(TermSafe(name), max(cols, width-before))
	return []string{strings.Repeat(" ", before+max(0, cols-uniseg.StringWidth(name))/2) + st.Dim(name)}
}

// bottom is the row of labels under cols columns.
func (c *chart) bottom(cols int) string {
	type mark struct {
		at   int
		text string
	}
	var marks []mark
	if c.xs != nil {
		steps := c.xTicks()
		for _, v := range steps {
			marks = append(marks, mark{int((v - c.xs[0]) / (c.xs[1] - c.xs[0]) * float64(cols-1)), tickText(v, steps)})
		}
	} else {
		for i, l := range c.labels {
			marks = append(marks, mark{i * (cols - 1) / max(1, len(c.labels)-1), TermSafe(l)})
		}
	}
	var b strings.Builder
	used := 0
	for _, k := range marks {
		w := uniseg.StringWidth(k.text)
		at := min(max(0, k.at-w/2), cols-w)
		if at < used || at < 0 {
			continue
		}
		b.WriteString(strings.Repeat(" ", at-used) + k.text)
		used = at + w + 2
		b.WriteString("  ")
	}
	return strings.TrimRight(b.String(), " ")
}

// curve are the places of series k on a field of w x h.
func (c *chart) curve(k int, w, h float64) []spot {
	out := make([]spot, len(c.values[k]))
	for i, v := range c.values[k] {
		out[i] = spot{x: float64(i) / float64(max(1, len(out)-1)) * w, y: (c.hi - v) / (c.hi - c.lo) * h}
	}
	return out
}

func (s spot) shown(h float64) bool { return !math.IsNaN(s.y) && s.y >= -1 && s.y <= h+1 }

// linePicture draws the lines smooth, over a grid, with a shade under one alone.
func (c *chart) linePicture(cols, rows int) *image.RGBA {
	const smooth = 2
	w, h := cols*chartCellW*smooth, rows*chartCellH*smooth
	p := &plotCanvas{img: image.NewRGBA(image.Rect(0, 0, w, h)), pen: 2 * smooth}
	for _, v := range c.yTicks() {
		y := min(float64(h-1), (c.hi-v)/(c.hi-c.lo)*float64(h))
		p.line(spot{y: y}, spot{x: float64(w), y: y}, 1, color.RGBA{70, 74, 84, 255})
	}
	inset := float64(3 * smooth) // so that a line at the very top keeps its width
	for k := range c.values {
		pts := c.curve(k, float64(w)-2*inset, float64(h)-2*inset)
		for i := range pts {
			pts[i].x, pts[i].y = pts[i].x+inset, pts[i].y+inset
		}
		if len(c.values) == 1 {
			p.shade(pts, h, chartColors[k])
		}
		for i := range len(pts) - 1 {
			if pts[i].shown(float64(h)) && pts[i+1].shown(float64(h)) {
				p.line(pts[i], pts[i+1], 2.2*p.pen/2, chartColors[k])
			}
		}
		if len(pts) <= 40 {
			for _, s := range pts {
				if s.shown(float64(h)) {
					p.disc(s, 1.9*p.pen, chartColors[k])
				}
			}
		}
	}
	return downscale(p.img, w/smooth, h/smooth)
}

// shade colors what is under a line, less the deeper it is.
func (c *plotCanvas) shade(pts []spot, h int, col color.RGBA) {
	for i := range len(pts) - 1 {
		a, b := pts[i], pts[i+1]
		if math.IsNaN(a.y) || math.IsNaN(b.y) {
			continue
		}
		for x := int(a.x); x < int(b.x); x++ {
			top := a.y + (b.y-a.y)*(float64(x)-a.x)/(b.x-a.x)
			for y := max(0, int(top)); y < h; y++ {
				alpha := 0.34 * (1 - float64(y)/float64(h))
				c.set(x, y, color.RGBA{uint8(float64(col.R) * alpha), uint8(float64(col.G) * alpha), uint8(float64(col.B) * alpha), uint8(255 * alpha)})
			}
		}
	}
}

// brailleRows draws the lines with dots, two by four in a cell, and the points as they are.
func (c *chart) brailleRows(st Styles, cols, rows int) []string {
	dots, owner, marks := make([]uint8, cols*rows), make([]int, cols*rows), make([]bool, cols*rows)
	w, h := cols*2, rows*4
	stroke := func(a, b spot, of int) {
		if !a.shown(float64(h)) || !b.shown(float64(h)) {
			return
		}
		for at := range placesBetween(a, b, float64(w), float64(h), float64(w)) { // what is beside the field lies on its edge
			x, y := min(w-1, max(0, int(math.Round(at.x)))), min(h-1, max(0, int(math.Round(at.y))))
			dots[y/4*cols+x/2] |= brailleBit[y&3][x&1]
			owner[y/4*cols+x/2] = of
		}
	}
	for k := range c.values {
		pts := c.curve(k, float64(w-1), float64(h-1))
		for i := range len(pts) - 1 {
			stroke(pts[i], pts[i+1], (k+c.lineColor())%maxChartSeries)
		}
	}
	for i, l := range c.loops {
		for _, leg := range l.legs {
			stroke(c.placed(leg[0], float64(w-1), float64(h-1)), c.placed(leg[1], float64(w-1), float64(h-1)), (i+c.loopColor())%maxChartSeries)
		}
	}
	for i, a := range c.arrows {
		from := c.placed(planePoint{x: a.from.x, y: a.from.y}, float64(w-1), float64(h-1))
		to := c.placed(planePoint{x: a.to.x, y: a.to.y}, float64(w-1), float64(h-1))
		of := (i + c.arrowColor()) % maxChartSeries
		stroke(from, to, of)
		for _, end := range arrowHead(from, to, 6) {
			stroke(to, end, of)
		}
	}
	names := c.groups()
	for i, p := range c.points {
		at := c.placed(p, float64(w-1), float64(h-1))
		if c.joined && i > 0 {
			stroke(c.placed(c.points[i-1], float64(w-1), float64(h-1)), at, 0)
		}
		if x, y := int(at.x), int(at.y); x >= 0 && x < w && y >= 0 && y < h {
			marks[y/4*cols+x/2], owner[y/4*cols+x/2] = true, slices.Index(names, p.of)%maxChartSeries
		}
	}
	out := make([]string, rows)
	for r := range out {
		var b strings.Builder
		for i := r * cols; i < (r+1)*cols; i++ {
			switch {
			case marks[i]:
				b.WriteString(chartTint(st, owner[i], "●"))
			case dots[i] == 0:
				b.WriteByte(' ')
			default:
				b.WriteString(chartTint(st, owner[i], string(0x2800+rune(dots[i]))))
			}
		}
		out[r] = strings.TrimRight(b.String(), " ")
	}
	return out
}
