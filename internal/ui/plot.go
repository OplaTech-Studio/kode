package ui

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// A ```plot3d block is drawn as a picture. The model writes what to draw:
//
//	x = -3..3
//	y = -3..3
//	z = sin(x) * cos(y)
//
// One name with a range draws a curve, two draw a surface, any other name is a
// helper, a second z is a second surface, and a row of three numbers is a point. The
// points after the line "path" are joined, and one of two numbers lies on the surface.
const plotLang = "plot3d"

const (
	maxPlotLines   = 5000
	maxPathPoints  = 2000 // each is a line and two discs
	plotSurfaceRes = 60
	plotCurveRes   = 600
)

// plot is what a block says, sampled, before it is turned and drawn.
type plot struct {
	spent int // the steps of formulas that it took, of all its parts
	title string
	axes  []string // the names of the axes, as "x: weight"
	// formulas are the lines that define x, y and z, as they were written.
	formulas []string
	grids    [][][]vec3 // surfaces: rows of points
	curves   [][]vec3
	points   []vec3
	of       []string // the group of each point
	arrows   []plotArrow
	paths    [][]vec3 // points that are joined
	lo, hi   vec3
	// size is how far the box reaches from its middle along each axis.
	size vec3
}

var errPlot = errors.New("nothing to plot")

type plotDef struct {
	name, text string
	of         []string // the names in brackets behind the name: f(x)
	f          formula
	calls      map[string]int // how often f works out other curves
	steps      int            // how much f works out itself
	names      []string       // all names in text
	isNumber   bool           // text is a number, and no curve
}

// newDef reads what stands on both sides of a "=".
func newDef(name, text string) plotDef {
	d := plotDef{name: strings.TrimSpace(name), text: strings.TrimSpace(text)}
	if head := functionHead.Get().FindStringSubmatch(d.name); head != nil {
		d.name, d.of = head[1], formulaNames.Get().FindAllString(head[2], -1)
	}
	return d
}

// functionHead is f(x) or z(x, y), but not a label such as Huber (d = 1) or ln(p/q).
var functionHead = textutil.Lazily(`^([\pL_][\pL\d_]*'*)\s*\(([\pL\d_,\s]*)\)$`)

type plotRange struct {
	name     string
	from, to float64
}

// parsePlot reads the lines of a block. A line that it does not understand is
// an error: the block is shown as text then, not as half a picture.
func parsePlot(lines []string) (*plot, error) {
	if len(lines) > maxPlotLines {
		return nil, errPlot
	}
	p, err := parseShape(lines)
	if err != nil {
		return parseShapes(lines)
	}
	return p, nil
}

// parseShapes reads the shapes of a block that a blank line keeps apart, such as a curve
// and a ball, each with parameters of its own.
func parseShapes(lines []string) (*plot, error) {
	all := &plot{size: vec3{1, 1, 1}}
	parts := 0
	for part := range strings.SplitSeq(strings.Join(lines, "\n"), "\n\n") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		p, err := parseShape(strings.Split(part, "\n"))
		if err != nil {
			return nil, err
		}
		parts++
		all.title = cmp.Or(all.title, p.title)
		all.axes = append(all.axes, p.axes...)
		all.formulas = append(all.formulas, p.formulas...)
		all.grids, all.curves, all.paths = append(all.grids, p.grids...), append(all.curves, p.curves...), append(all.paths, p.paths...)
		if !all.spend(p.spent) {
			return nil, errPlot
		}
		all.points, all.of, all.arrows = append(all.points, p.points...), append(all.of, p.of...), append(all.arrows, p.arrows...)
	}
	if parts < 2 {
		return nil, errPlot
	}
	return all, all.fit()
}

func parseShape(lines []string) (*plot, error) {
	p := &plot{size: vec3{1, 1, 0.75}}
	var ranges []plotRange
	var defs []plotDef
	for _, line := range splitDefs(lines) {
		line = strings.TrimSpace(line)
		if p.takeWords(line) || line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := cutDef(line)
		if xyz := triple(cmp.Or(value, line)); xyz != nil { // r(t) = (cos(t), sin(t), t)
			for i, axis := range []string{"x", "y", "z"} {
				defs = append(defs, plotDef{name: axis, text: xyz[i]})
				p.formulas = append(p.formulas, axis+" = "+xyz[i])
			}
			continue
		}
		if !ok {
			if err := p.addPoint(line); err != nil {
				return nil, err
			}
			continue
		}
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
		if name == "x" || name == "y" || name == "z" {
			p.formulas = append(p.formulas, name+" = "+value)
		}
	}
	work, err := compile(defs, ranges)
	if err != nil {
		return nil, err
	}
	if err := p.sample(ranges, defs, work); err != nil {
		return nil, err
	}
	if err := p.fit(); err != nil {
		return nil, err
	}
	p.keepForm(ranges)
	return p, nil
}

// takeWords keeps the title or the name of an axis, and reports false for any other line.
func (p *plot) takeWords(line string) bool {
	if !isWords(line) {
		return false
	}
	key, words, _ := strings.Cut(line, ":")
	if words = strings.TrimSpace(words); strings.EqualFold(strings.TrimSpace(key), "title") {
		p.title = words
	} else if words != "" {
		p.axes = append(p.axes, strings.ToLower(key[:1])+": "+words)
	}
	return true
}

// keepForm makes the axes equally long for a shape that is given by its parameters, such as
// a sphere, and for vectors, which keep their angles.
func (p *plot) keepForm(ranges []plotRange) {
	if len(p.arrows) > 0 && len(ranges) == 0 || len(p.grids) > 0 && !slices.ContainsFunc(ranges, func(r plotRange) bool { return r.name == "x" || r.name == "y" }) {
		dx, dy, dz := p.hi.x-p.lo.x, p.hi.y-p.lo.y, p.hi.z-p.lo.z
		longest := max(dx, dy, dz)
		p.size = vec3{max(0.1, dx/longest), max(0.1, dy/longest), max(0.1, dz/longest)}
	}
}

// triple parts x, y and z that are given as formulas in one line, or returns nil: three
// numbers are a point.
func triple(s string) []string {
	s = strings.TrimSpace(s)
	if mathWhole(s) {
		s = s[1 : len(s)-1]
	}
	depth, from := 0, 0
	var out []string
	for i, r := range s {
		switch {
		case r == '(':
			depth++
		case r == ')':
			depth--
		case r == ',' && depth == 0:
			out, from = append(out, strings.TrimSpace(s[from:i])), i+1
		}
	}
	out = append(out, strings.TrimSpace(s[from:]))
	if len(out) != 3 || !strings.Contains(s, "(") || strings.Contains(s, arrowSigns) || strings.Contains(s, ":") {
		return nil
	}
	return out
}

// moreDefs is where a line goes on with another definition: u = 0..1, v = 0..2, or
// type: line, title: Tokens.
var moreDefs = textutil.Lazily(`[,;]\s*(?:[\pL_][\pL\d_]*'*\s*(?:\([^()]*\)\s*)?=|(?:type|title|series|[xyz]label)\s*:)`)

// isWords reports whether a line is a title or the name of an axis, which may say x = 3 and
// is no formula.
func isWords(line string) bool {
	key, _, ok := strings.Cut(line, ":")
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "title", "xlabel", "ylabel", "zlabel":
		return ok
	}
	return false
}

// splitDefs gives each definition a line of its own, with one sign for a prime.
func splitDefs(lines []string) []string {
	var out []string
	primes := strings.NewReplacer("′", "'", "’", "'", "″", "''")
	for _, line := range lines {
		line = primes.Replace(line)
		from := 0
		for _, at := range moreDefs.Get().FindAllStringIndex(line, -1) {
			if isWords(line[from:at[0]]) && line[at[1]-1] == '=' {
				continue
			}
			out = append(out, line[from:at[0]])
			from = at[0] + 1
		}
		out = append(out, line[from:])
	}
	return out
}

func parseRange(name, from, to string) (plotRange, error) {
	lo, err := constant(from)
	if err != nil {
		return plotRange{}, err
	}
	hi, err := constant(to)
	if err != nil || lo >= hi {
		return plotRange{}, errPlot
	}
	return plotRange{name: name, from: lo, to: hi}, nil
}

// maxPlotDefs is how many formulas a picture may have. Each is held against all others.
const maxPlotDefs = 50

// compile parses the formulas, which may use each other's names, and puts each behind
// those that it uses. work is how many steps they take together for one place of a picture.
func compile(defs []plotDef, ranges []plotRange) (work int, err error) {
	if len(defs) > maxPlotDefs {
		return 0, errPlot
	}
	for i, d := range defs {
		_, err := constant(d.text)
		defs[i].isNumber, defs[i].names = err == nil, formulaNames.Get().FindAllString(d.text, -1)
	}
	for i, d := range defs {
		scope := scopeOf(d.name, defs, ranges)
		f, err := parseFormulaAmong(d.text, scope)
		if err != nil {
			return 0, err
		}
		defs[i].f, defs[i].calls, defs[i].steps = f, scope.calls, scope.steps
	}
	left := slices.Clone(defs)
	for i := range defs {
		next := slices.IndexFunc(left, func(d plotDef) bool {
			return !slices.ContainsFunc(left, func(other plotDef) bool { return d.uses(other.name) })
		})
		if next < 0 { // they go round in a circle
			return 0, errPlot
		}
		defs[i] = left[next]
		left = slices.Delete(left, next, next+1)
	}
	return workOf(defs), nil
}

// scopeOf is what the formula of the definition name may use: all others, but not itself.
func scopeOf(name string, defs []plotDef, ranges []plotRange) *formulaScope {
	isRange := func(s string) bool {
		return slices.ContainsFunc(ranges, func(r plotRange) bool { return r.name == s })
	}
	scope := &formulaScope{calls: map[string]int{}}
	if len(ranges) == 1 {
		scope.over = ranges[0].name
	}
	scope.known = func(s string) bool {
		return isRange(s) || s != name && slices.ContainsFunc(defs, func(d plotDef) bool { return d.name == s })
	}
	scope.curve = func(s string) curveAt {
		at := slices.IndexFunc(defs, func(d plotDef) bool { return s != name && d.name == s && !d.isNumber })
		if at < 0 {
			return nil
		}
		over := scope.over
		if of := defs[at].of; len(of) == 1 && isRange(of[0]) {
			over = of[0]
		}
		return func(v float64, env map[string]float64) float64 {
			if over == "" { // of x or of y? A guess would be a wrong picture.
				return math.NaN()
			}
			return valueAt(defs, s, over, v, env)
		}
	}
	return scope
}

// valueAt is the curve name where the variable over is v. The defs stand in their order.
func valueAt(defs []plotDef, name, over string, v float64, env map[string]float64) float64 {
	// What stood in env goes back when it is done. A copy of env would take longer than most
	// curves do.
	var was [maxPlotDefs + 1]float64
	was[maxPlotDefs], env[over] = env[over], v
	n := 0
	for n < len(defs) {
		d := defs[n]
		was[n], env[d.name] = env[d.name], d.f(env)
		if n++; d.name == name {
			break
		}
	}
	v = env[name]
	for n--; n >= 0; n-- {
		env[defs[n].name] = was[n]
	}
	env[over] = was[maxPlotDefs]
	return v
}

const (
	// maxPlotSteps is how many steps of formulas a picture may take, about a tenth of a second.
	maxPlotSteps = 4_000_000
	// curveSteps is what it takes to ask a curve elsewhere, beside working it out.
	curveSteps = 8
)

// workOf counts the steps of all defs for one place of a picture. Curves may ask each other so
// often that the terminal would stand still: each that takes two values of the one before it
// doubles the work.
func workOf(defs []plotDef) int {
	work := 0
	upTo := map[string]int{}
	for _, d := range defs {
		work += 1 + d.steps
		for name, times := range d.calls {
			if cost, ok := upTo[name]; ok { // sin is none of the defs
				work = min(work+times*(curveSteps+len(defs)+cost), maxPlotSteps+1)
			}
		}
		upTo[d.name] = work
	}
	return work
}

// uses reports whether the formula of d, which is compiled, has name in it, or its slope.
func (d plotDef) uses(name string) bool {
	return d.name != name && slices.ContainsFunc(d.names, func(s string) bool {
		return s == name || strings.TrimRight(s, "'") == name
	})
}

func constant(s string) (float64, error) {
	f, err := parseFormula(s, func(string) bool { return false })
	if err != nil {
		return 0, err
	}
	if v := f(nil); hasPlace(v) {
		return v, nil
	}
	return 0, errPlot
}

// addPoint reads a row of numbers, or the line after which they are a path.
func (p *plot) addPoint(line string) error {
	if len(p.paths) > 0 && len(p.paths[len(p.paths)-1]) > maxPathPoints || strings.Count(line, arrowSigns) > maxPathPoints {
		return errPlot
	}
	if after, ok := strings.CutPrefix(line, "path"); ok {
		p.paths = append(p.paths, nil)
		if line = strings.Trim(after, ": "); line == "" {
			return nil
		}
	}
	if n := len(p.paths); n > 0 { // a way may be written in one line: 0, 0 -> 1, 2 -> 3, 1
		steps := strings.Split(strings.ReplaceAll(line, "→", arrowSigns), arrowSigns)
		for _, step := range steps[:len(steps)-1] {
			pt, err := parsePoint(strings.TrimSpace(step))
			if err != nil {
				return err
			}
			p.paths[n-1] = append(p.paths[n-1], pt)
		}
		line = strings.TrimSpace(steps[len(steps)-1])
	}
	if a, ok, err := parseArrow(line, 3); ok {
		p.arrows = append(p.arrows, a)
		return err
	}
	group := ""
	if at := strings.LastIndex(line, ":"); at >= 0 {
		group, line = strings.TrimSpace(line[:at]), strings.TrimSpace(line[at+1:])
	}
	pt, err := parsePoint(line)
	if err != nil {
		return err
	}
	if n := len(p.paths); n > 0 {
		p.paths[n-1] = append(p.paths[n-1], pt)
	} else {
		p.points, p.of = append(p.points, pt), append(p.of, group)
	}
	return nil
}

// groups are the names of the groups of points, in the order they came.
func (p *plot) groups() []string {
	var names []string
	for _, of := range p.of {
		if !slices.Contains(names, of) {
			names = append(names, of)
		}
	}
	return names
}

// parsePoint reads x, y and z. Without a z it is not a number until lift finds it.
func parsePoint(line string) (vec3, error) {
	f := strings.FieldsFunc(strings.Trim(line, "()[]"), func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == ';' })
	if len(f) != 2 && len(f) != 3 {
		return vec3{}, errPlot
	}
	v := [3]float64{2: math.NaN()}
	for i := range f {
		n, err := strconv.ParseFloat(f[i], 64)
		if err != nil || !hasPlace(n) {
			return vec3{}, errPlot
		}
		v[i] = n
	}
	return vec3{v[0], v[1], v[2]}, nil
}

// spend counts steps of formulas before they are taken, and reports whether the picture may.
func (p *plot) spend(steps int) bool {
	p.spent += steps
	return p.spent <= maxPlotSteps
}

// sample turns the formulas into points, each of which takes work steps.
func (p *plot) sample(ranges []plotRange, defs []plotDef, work int) error {
	zs := 0
	for _, d := range defs {
		if d.name == "z" {
			zs++
		}
	}
	if zs == 0 && len(p.points)+len(p.paths)+len(p.arrows) > 0 && len(ranges) == 0 {
		return nil
	}
	if zs == 0 || len(ranges) < 1 || len(ranges) > 2 || !p.spend(work*p.places(len(ranges))*zs) {
		return errPlot
	}
	env := map[string]float64{}
	for nth := range zs {
		at := func() vec3 {
			seen := 0
			for _, d := range defs {
				if d.name == "z" {
					if seen++; seen != nth+1 {
						continue
					}
				}
				env[d.name] = d.f(env)
			}
			return vec3{env["x"], env["y"], env["z"]}
		}
		row := func(r plotRange, res int) []vec3 {
			pts := make([]vec3, res+1)
			for i := range pts {
				env[r.name] = r.from + (r.to-r.from)*float64(i)/float64(res)
				pts[i] = at()
			}
			return pts
		}
		if len(ranges) == 1 {
			p.curves = append(p.curves, row(ranges[0], plotCurveRes))
			continue
		}
		grid := make([][]vec3, plotSurfaceRes+1)
		for i := range grid {
			env[ranges[0].name] = ranges[0].from + (ranges[0].to-ranges[0].from)*float64(i)/plotSurfaceRes
			grid[i] = row(ranges[1], plotSurfaceRes)
		}
		p.grids = append(p.grids, grid)
		if nth == 0 && ranges[0].name+ranges[1].name == "xy" {
			p.lift(func(x, y float64) float64 {
				env["x"], env["y"] = x, y
				return at().z
			})
		}
	}
	return nil
}

// places is how often each formula is worked out for a curve, or for a surface over two ranges.
func (p *plot) places(ranges int) int {
	if ranges == 1 {
		return plotCurveRes + 1
	}
	n := (plotSurfaceRes + 1) * (plotSurfaceRes + 1)
	for _, pts := range append(p.paths, p.points) {
		n += len(pts) // they may lie on the surface
	}
	return n
}

// lift puts the points without a z on the surface.
func (p *plot) lift(z func(x, y float64) float64) {
	for _, pts := range append([][]vec3{p.points}, p.paths...) {
		for i, v := range pts {
			if math.IsNaN(v.z) {
				pts[i].z = z(v.x, v.y)
			}
		}
	}
}

func (v vec3) finite() bool { return hasPlace(v.x) && hasPlace(v.y) && hasPlace(v.z) }

// hasPlace reports whether v is a number that has a place in a picture. The distance of two
// of them, and its square, are numbers as well: a larger one would end in no place at all.
func hasPlace(v float64) bool { return math.Abs(v) < 1e150 }

// fit finds the box of the plot. A formula that shoots up at a pole does not
// flatten the rest: z ends where nearly all of its values are.
func (p *plot) fit() error {
	var xs, ys, zs []float64
	add := func(pts []vec3) {
		for _, v := range pts {
			if v.finite() {
				xs, ys, zs = append(xs, v.x), append(ys, v.y), append(zs, v.z)
			}
		}
	}
	for _, g := range p.grids {
		for _, row := range g {
			add(row)
		}
	}
	for _, c := range p.curves {
		add(c)
	}
	for _, pts := range p.paths {
		add(pts)
	}
	add(p.points)
	for _, a := range p.arrows {
		add([]vec3{a.from, a.to})
	}
	if len(zs) == 0 {
		return errPlot
	}
	slices.Sort(xs)
	slices.Sort(ys)
	slices.Sort(zs)
	low, high := zs[0], zs[len(zs)-1]
	if len(p.points)+len(p.paths)+len(p.arrows) == 0 {
		low, high = steady(zs)
	}
	p.lo.x, p.hi.x = widen(xs[0], xs[len(xs)-1])
	p.lo.y, p.hi.y = widen(ys[0], ys[len(ys)-1])
	p.lo.z, p.hi.z = widen(low, high)
	return nil
}

// steady are the ends of nearly all of the sorted values, or of all when the rest does not
// go far beyond.
func steady(sorted []float64) (low, high float64) {
	n := len(sorted)
	low, high = sorted[n/50], sorted[n-1-n/50]
	if all := sorted[n-1] - sorted[0]; high <= low || all < 6*(high-low) {
		return sorted[0], sorted[n-1]
	}
	return low, high
}

func widen(lo, hi float64) (float64, float64) {
	if hi-lo > 1e-9*max(1, math.Abs(lo), math.Abs(hi)) {
		return lo, hi
	}
	by := max(1, math.Abs(lo)/2)
	return lo - by, hi + by
}

// unit is where v is in the box, from -1 to 1 along each axis.
func (p *plot) unit(v vec3) vec3 {
	return vec3{
		2*(v.x-p.lo.x)/(p.hi.x-p.lo.x) - 1,
		2*(v.y-p.lo.y)/(p.hi.y-p.lo.y) - 1,
		2*(v.z-p.lo.z)/(p.hi.z-p.lo.z) - 1,
	}
}

// ticks are three to six round values from lo to hi.
func ticks(lo, hi float64) []float64 {
	step := math.Pow(10, math.Floor(math.Log10((hi-lo)/3)))
	for _, f := range []float64{1, 2, 5, 10} {
		if (hi-lo)/(step*f) <= 5.001 {
			step *= f
			break
		}
	}
	var out []float64
	for v := math.Ceil(lo/step-1e-9) * step; v <= hi+step*1e-9 && len(out) < 12; v += step {
		if math.Abs(v) < step/1e6 {
			v = 0
		}
		out = append(out, v)
	}
	return out
}
