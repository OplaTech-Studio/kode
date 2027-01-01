package ui

import (
	"cmp"
	"image"
	"image/color"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// The kinds of a chart for those who work with data and functions: points in a plane with
// the line through them, a function of x and y as a map with lines of equal height, a
// histogram, and a matrix as a map of colors.

const (
	planeRows     = 18
	planeCols     = 64
	planeLevels   = 9
	maxHeatCols   = 64
	maxHistBins   = 20
	heatCellBlank = 3
)

type planePoint struct {
	x, y float64
	of   string // the group it belongs to
}

// addPoint reads "1.5, 2" or "group: 1.5, 2". In "1.5: 2, 3" the points at 1.5 are one of
// each series.
func (c *chart) addPoint(line string) error {
	if a, ok, err := parseArrow(line, 2); ok {
		c.arrows = append(c.arrows, a)
		return err
	}
	p := planePoint{}
	if key, ys, ok := strings.Cut(line, ":"); ok {
		if x, err := strconv.ParseFloat(strings.TrimSpace(key), 64); err == nil && hasPlace(x) {
			values, err := numbers([]string{ys})
			for i, y := range values {
				of := ""
				if i < len(c.series) {
					of = c.series[i]
				}
				c.points = append(c.points, planePoint{x: x, y: y, of: of})
			}
			return err
		}
	}
	if at := strings.LastIndex(line, ":"); at >= 0 {
		p.of, line = strings.TrimSpace(line[:at]), line[at+1:]
	}
	values, err := numbers([]string{line})
	if err != nil || len(values) == 0 || len(values)%2 != 0 {
		return errChart
	}
	for i := 0; i < len(values); i += 2 { // a row may have many: A: 1, 2, 3, 4 or A: (1, 2), (3, 4)
		p.x, p.y = values[i], values[i+1]
		c.points = append(c.points, p)
	}
	return nil
}

// plane finds what a scatter or a map covers, and samples its lines.
func (c *chart) plane(ranges []plotRange, defs []plotDef) error {
	marks := len(c.points) + len(c.arrows)
	if len(ranges) > 2 || len(ranges) == 0 && marks == 0 {
		return errChart
	}
	xGiven, yGiven := len(ranges) > 0, len(ranges) == 2
	defs, err := c.loopsOf(ranges, defs)
	if err != nil {
		return err
	}
	isMap := yGiven && len(defs) > 0 && defs[len(defs)-1].name == "z"
	lo, hi := vec3{x: math.Inf(1), y: math.Inf(1)}, vec3{x: math.Inf(-1), y: math.Inf(-1)}
	reach := func(x, y float64) {
		lo.x, hi.x, lo.y, hi.y = min(lo.x, x), max(hi.x, x), min(lo.y, y), max(hi.y, y)
	}
	for _, p := range c.ends() {
		reach(p.x, p.y)
	}
	if len(c.loops) > 0 && ranges[0].name != "x" { // a parameter is no axis
		ranges = nil
	}
	if math.IsInf(lo.x, 1) && len(c.loops) > 0 {
		return errChart // no point of the plane fits the equation
	}
	if len(ranges) == 0 {
		by := (hi.x - lo.x) / 20 // so that no point lies on the edge
		ranges = []plotRange{{name: "x", from: lo.x - by, to: hi.x + by}}
		if by == 0 {
			ranges[0].from, ranges[0].to = widen(lo.x, hi.x)
		}
	}
	work, err := compile(defs, ranges)
	if err != nil {
		return err
	}
	x := ranges[0]
	c.xs = []float64{x.from, x.to}
	c.xName = cmp.Or(c.xName, x.name)
	switch {
	case yGiven:
		c.yName = cmp.Or(c.yName, ranges[1].name)
	case marks+len(c.loops) > 0:
		c.yName = cmp.Or(c.yName, "y")
	}
	switch {
	case isMap:
		return c.mapOf(x, ranges[1], defs, work)
	case marks+len(defs)+len(c.loops) == 0:
		return errChart
	case yGiven:
		defer func() { c.lo, c.hi = ranges[1].from, ranges[1].to }() // as the author wants it
	}
	if err := c.sample(x, defs); err != nil && len(defs) > 0 {
		return err
	}
	// A line may leave the field of the points, but does not press them flat.
	low, high := math.Inf(-1), math.Inf(1)
	if marks+len(c.loops) > 0 {
		low, high = lo.y-(hi.y-lo.y)/3, hi.y+(hi.y-lo.y)/3
	}
	if marks+len(c.loops) == 0 {
		low, high = c.together()
	}
	for _, line := range c.values {
		for _, v := range line {
			if !math.IsNaN(v) {
				reach(x.from, min(high, max(low, v)))
			}
		}
	}
	by := (hi.y - lo.y) / 12
	c.lo, c.hi = widen(lo.y-by, hi.y+by)
	if len(c.arrows)+len(c.loops) > 0 {
		c.evenScale(xGiven && (yGiven || len(c.loops) == 0), yGiven, float64(planeCols*chartCellW)/float64(planeRows*chartCellH))
	}
	return nil
}

// together are the ends between which all lines can be seen. One that shoots up, at a pole
// or as a polynomial beside the sine that it stands for, would press the others flat.
func (c *chart) together() (low, high float64) {
	const most = 12 // times as high as the flattest line
	low, high = math.Inf(1), math.Inf(-1)
	least, from, to := math.Inf(1), 0.0, 0.0
	for _, line := range c.values {
		line = slices.DeleteFunc(slices.Clone(line), math.IsNaN)
		if len(line) == 0 {
			continue
		}
		slices.Sort(line)
		lo, hi := steady(line)
		low, high = min(low, lo), max(high, hi)
		if hi > lo && hi-lo < least {
			least, from, to = hi-lo, lo, hi
		}
	}
	if high-low > most*least {
		return max(low, from-least*most/6), min(high, to+least*most/6)
	}
	return low, high
}

// mapOf makes c a map of z over x and y.
func (c *chart) mapOf(x, y plotRange, defs []plotDef, work int) error {
	if err := c.spend(2 * work * (2*planeCols + 1) * (2*planeRows + 1)); err != nil { // its heights are found twice
		return err
	}
	c.work = work
	c.field = func(env map[string]float64, px, py float64) float64 {
		env[x.name], env[y.name] = px, py
		for _, d := range defs {
			env[d.name] = d.f(env)
		}
		return env["z"]
	}
	c.lo, c.hi = y.from, y.to
	if c.title == "" {
		c.title = "z = " + defs[len(defs)-1].text
	}
	return nil
}

// groups are the names of the kinds of points, in the order they came.
func (c *chart) groups() []string {
	var names []string
	for _, p := range c.points {
		if !slices.Contains(names, p.of) {
			names = append(names, p.of)
		}
	}
	return names
}

// placed is where a point is on a field of w x h.
func (c *chart) placed(p planePoint, w, h float64) spot {
	return spot{x: (p.x - c.xs[0]) / (c.xs[1] - c.xs[0]) * w, y: (c.hi - p.y) / (c.hi - c.lo) * h}
}

// planeRows draws the plane between its axes.
func (m *markdownStream) planeRows(c *chart, width int) []string {
	axis, axisW := c.axis(planeRows)
	cols := min(planeCols, max(8, width-axisW), len(cellMarks))
	var area []string
	if m.links.imagesOn() && m.links.inCells.Load() {
		if data := encodeFast(c.planePicture(cols, planeRows, 2)); *m.imgBudget >= len(data) {
			*m.imgBudget -= len(data)
			area = kittyCells(data, cols, planeRows)
		}
	}
	switch {
	case area != nil:
	case c.field != nil:
		area = halfBlocks(c.planePicture(cols, planeRows, 2), cols)
	default:
		area = c.brailleRows(m.styles, cols, planeRows)
	}
	rows := make([]string, 0, planeRows+2)
	for i, row := range area[:min(len(area), len(axis))] {
		rows = append(rows, m.styles.Dim(axis[i])+row)
	}
	rows = append(rows, m.styles.Dim(strings.Repeat(" ", axisW)+c.bottom(cols)))
	rows = append(rows, axisName(m.styles, c.xName, axisW, cols, width)...)
	if c.field != nil {
		lo, hi := c.heights(cols, planeRows)
		rows = append(rows, strings.Repeat(" ", axisW)+heatScale(m.styles, lo, hi))
	}
	return rows
}

// heights are the lowest and the highest value of the map.
func (c *chart) heights(cols, rows int) (lo, hi float64) {
	lo, hi = math.Inf(1), math.Inf(-1)
	env := map[string]float64{}
	for i := range cols*2 + 1 {
		for j := range rows*2 + 1 {
			v := c.field(env, c.xs[0]+(c.xs[1]-c.xs[0])*float64(i)/float64(cols*2), c.lo+(c.hi-c.lo)*float64(j)/float64(rows*2))
			if hasPlace(v) {
				lo, hi = min(lo, v), max(hi, v)
			}
		}
	}
	return widen(lo, hi)
}

// planePicture draws the plane without its axes, with lines of about pen pixels.
func (c *chart) planePicture(cols, rows int, pen float64) *image.RGBA {
	const smooth = 2
	w, h := cols*chartCellW*smooth, rows*chartCellH*smooth
	p := &plotCanvas{img: image.NewRGBA(image.Rect(0, 0, w, h)), pen: pen * smooth}
	if c.field != nil {
		c.paintField(p.img, cols, rows)
	} else {
		grid := func(a, b spot, v float64) {
			col, thick := color.RGBA{70, 74, 84, 255}, 1.0
			if v == 0 {
				col, thick = plotInk, 2
			}
			p.line(a, b, thick, col)
		}
		for _, v := range c.xTicks() {
			x := (v - c.xs[0]) / (c.xs[1] - c.xs[0]) * float64(w)
			grid(spot{x: x}, spot{x: x, y: float64(h)}, v)
		}
		for _, v := range c.yTicks() {
			y := (c.hi - v) / (c.hi - c.lo) * float64(h)
			grid(spot{y: y}, spot{x: float64(w), y: y}, v)
		}
	}
	for k := range c.values {
		pts := c.curve(k, float64(w), float64(h))
		for i := range len(pts) - 1 {
			if pts[i].shown(float64(h)) && pts[i+1].shown(float64(h)) {
				p.line(pts[i], pts[i+1], 1.1*p.pen, chartColors[(k+c.lineColor())%maxChartSeries])
			}
		}
	}
	c.drawLoops(p, float64(w), float64(h))
	names := c.groups()
	for i := range c.points {
		if at := c.placed(c.points[i], float64(w), float64(h)); c.joined && i > 0 {
			p.line(c.placed(c.points[i-1], float64(w), float64(h)), at, 1.1*p.pen, pathColor)
		}
	}
	for i, pt := range c.points {
		at, r := c.placed(pt, float64(w), float64(h)), 2.1*p.pen
		col := groupColor(names, pt.of)
		if c.joined {
			col = pathColor
			if i == 0 || i == len(c.points)-1 {
				r = 3 * p.pen // where it began and where it came to
			}
		}
		p.disc(at, r+0.6*p.pen, color.RGBA{20, 22, 28, 255})
		p.disc(at, r, col)
	}
	for i, a := range c.arrows {
		at := func(v vec3) spot { return c.placed(planePoint{x: v.x, y: v.y}, float64(w), float64(h)) }
		p.arrow(at(a.from), at(a.to), 1.4*p.pen, chartColors[(i+c.arrowColor())%maxChartSeries])
	}
	return downscale(p.img, w/smooth, h/smooth)
}

// The colors go to the groups of points first, then to the lines, then to the arrows.
func (c *chart) lineColor() int  { return len(c.groups()) }
func (c *chart) loopColor() int  { return c.lineColor() + len(c.values) }
func (c *chart) arrowColor() int { return c.loopColor() + len(c.loops) }

// maxMapSteps is how many steps of formulas a map may take, which the processors share.
const maxMapSteps = 60_000_000

// paintField colors each place by its height and draws lines of equal height. For a formula
// that takes long, places beside each other share a height.
func (c *chart) paintField(img *image.RGBA, cols, rows int) {
	lo, hi := c.heights(cols, rows)
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	share := 1
	for (w/share)*(h/share)*c.work > maxMapSteps {
		share++
	}
	bands := runtime.GOMAXPROCS(0)
	var wg sync.WaitGroup
	for i := range bands {
		wg.Go(func() {
			defer crash.Recover()
			c.paintBand(img, lo, hi, share, h*i/bands, h*(i+1)/bands)
		})
	}
	wg.Wait()
}

// paintBand paints the rows of img from from to to.
func (c *chart) paintBand(img *image.RGBA, lo, hi float64, share, from, to int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	env := map[string]float64{}
	height, level, above := make([]float64, w), make([]int, w), make([]int, w)
	for y := max(0, from-1); y < to; y++ { // the row before the first says where lines are
		copy(above, level)
		if y%share == 0 || y < from {
			for x := range w {
				if x%share > 0 {
					height[x], level[x] = height[x-1], level[x-1]
					continue
				}
				v := c.field(env, c.xs[0]+(c.xs[1]-c.xs[0])*float64(x)/float64(w), c.hi-(c.hi-c.lo)*float64(y-y%share)/float64(h))
				t := (v - lo) / (hi - lo)
				if height[x], level[x] = t, int(t*planeLevels); !hasPlace(v) {
					height[x], level[x] = math.NaN(), -1 // nothing is there
				}
			}
		}
		if y < from {
			continue
		}
		for x, at := range level {
			if math.IsNaN(height[x]) {
				continue
			}
			col := mixColor(plotColor(height[x]), color.RGBA{24, 26, 34, 255}, 0.18)
			if x > 0 && level[x-1] >= 0 && at != level[x-1] || y > 0 && above[x] >= 0 && at != above[x] {
				col = mixColor(col, color.RGBA{255, 255, 255, 255}, 0.45)
			}
			img.SetRGBA(x, y, col)
		}
	}
}

// histogram turns the values into bars: how many there are in each step.
func (c *chart) histogram(values []float64) error {
	if len(values) < 2 {
		return errChart
	}
	if len(c.series) == 1 {
		c.xName = cmp.Or(c.xName, c.series[0])
	}
	c.yName = cmp.Or(c.yName, "count")
	lo, hi := widen(slices.Min(values), slices.Max(values))
	want := min(maxHistBins, int(math.Ceil(2*math.Cbrt(float64(len(values))))))
	step := math.Pow(10, math.Floor(math.Log10((hi-lo)/float64(want))))
	part := slices.ContainsFunc(values, func(v float64) bool { return v != math.Trunc(v) })
	if !part { // whole numbers are counted in whole steps
		step = max(1, step)
	}
	for _, f := range []float64{1, 2, 2.5, 5, 10} {
		if (hi-lo)/(step*f) <= float64(want) && (part || step*f != 2.5) {
			step *= f
			break
		}
	}
	from := math.Floor(lo/step) * step
	n := max(1, int(math.Ceil((hi-from)/step+1e-9)))
	c.values, c.labels = [][]float64{make([]float64, n)}, make([]string, n)
	edges := []float64{from, from + step}
	for i := range n {
		c.labels[i] = tickText(from+float64(i)*step, edges)
	}
	for _, v := range values {
		c.values[0][min(n-1, int((v-from)/step+1e-9))]++
	}
	return nil
}

// heatRows draws a matrix: a row for each label, a column for each series, the number in
// its color where there is room for it.
func (c *chart) heatRows(st Styles, width int) []string {
	lo, hi := math.Inf(1), math.Inf(-1)
	digits := 0
	for _, col := range c.values {
		for _, v := range col {
			if !math.IsNaN(v) {
				lo, hi = min(lo, v), max(hi, v)
			}
			_, after, _ := strings.Cut(chartNumber(v), ".")
			digits = max(digits, len(strings.TrimRight(after, "kMGT")))
		}
	}
	number := func(v float64) string {
		if math.Abs(v) >= 1000 || math.IsNaN(v) {
			return chartNumber(v)
		}
		return strconv.FormatFloat(v, 'f', digits, 64)
	}
	numW := 0
	for _, col := range c.values {
		for _, v := range col {
			numW = max(numW, len(number(v)))
		}
	}
	lo, hi = widen(lo, hi)
	labelW, headW := 0, 0
	for _, l := range c.labels {
		labelW = max(labelW, min(maxBarLabel, uniseg.StringWidth(TermSafe(l))))
	}
	for _, s := range c.series {
		headW = max(headW, uniseg.StringWidth(s))
	}
	room := (width - labelW - 1) / len(c.values)
	cellW, numbers := max(numW, min(headW, 10))+2, true
	if cellW > room {
		cellW, numbers = min(heatCellBlank, room), false
	}
	if cellW < 1 {
		return nil
	}
	var rows []string
	if len(c.series) == len(c.values) && cellW >= 3 {
		head := strings.Repeat(" ", labelW+1)
		for _, s := range c.series {
			head += centered(ellipsize(TermSafe(s), cellW-1), cellW)
		}
		rows = append(rows, st.Dim(strings.TrimRight(head, " ")))
	}
	for i, l := range c.labels {
		l = ellipsize(TermSafe(l), labelW)
		row := st.Dim(strings.Repeat(" ", labelW-uniseg.StringWidth(l))+l) + " "
		for _, col := range c.values {
			text := ""
			if numbers || st.NoColor() {
				text = number(col[i])
			}
			row += heatCell(st, centered(text, cellW), (col[i]-lo)/(hi-lo))
		}
		rows = append(rows, row)
	}
	rows = append(rows, axisName(st, c.xName, labelW+1, cellW*len(c.values), width)...)
	return append(rows, strings.Repeat(" ", labelW+1)+heatScale(st, lo, hi))
}

// heatCell is text on the color for t, dark or light so that it can be read.
func heatCell(st Styles, text string, t float64) string {
	if st.NoColor() || math.IsNaN(t) {
		return text
	}
	c := plotColor(t)
	ink := "255;255;255"
	if 0.3*float64(c.R)+0.59*float64(c.G)+0.11*float64(c.B) > 140 {
		ink = "20;22;28"
	}
	return "\x1b[48;2;" + strconv.Itoa(int(c.R)) + ";" + strconv.Itoa(int(c.G)) + ";" + strconv.Itoa(int(c.B)) + ";38;2;" + ink + "m" + text + sgrReset
}

// heatScale says which color is which number.
func heatScale(st Styles, lo, hi float64) string {
	ends := []float64{lo, hi}
	if st.NoColor() {
		return "from " + chartNumber(ends[0]) + " to " + chartNumber(ends[1])
	}
	const steps = 20
	var b strings.Builder
	for i := range steps {
		b.WriteString(heatCell(st, " ", (float64(i)+0.5)/steps))
	}
	return st.Dim(chartNumber(lo)+" ") + b.String() + st.Dim(" "+chartNumber(hi))
}
