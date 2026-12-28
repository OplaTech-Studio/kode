package ui

import (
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
// helper, a second z is a second surface, and a row of three numbers is a point.
const plotLang = "plot3d"

const (
	maxPlotLines   = 5000
	plotSurfaceRes = 60
	plotCurveRes   = 600
)

// plot is what a block says, sampled, before it is turned and drawn.
type plot struct {
	title string
	// formulas are the lines that define x, y and z, as they were written.
	formulas []string
	grids    [][][]vec3 // surfaces: rows of points
	curves   [][]vec3
	points   []vec3
	lo, hi   vec3
	// size is how far the box reaches from its middle along each axis.
	size vec3
}

var errPlot = errors.New("nothing to plot")

type plotDef struct {
	name, text string
	f          formula
}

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
	p := &plot{size: vec3{1, 1, 0.75}}
	var ranges []plotRange
	var defs []plotDef
	for _, line := range splitDefs(lines) {
		line = strings.TrimSpace(line)
		if title, ok := strings.CutPrefix(line, "title:"); ok {
			p.title = strings.TrimSpace(title)
			continue
		}
		if line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			pt, err := parsePoint(line)
			if err != nil {
				return nil, err
			}
			p.points = append(p.points, pt)
			continue
		}
		name, _, _ = strings.Cut(name, "(") // z(x, y) = ...
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if from, to, ok := strings.Cut(value, ".."); ok {
			r, err := parseRange(name, from, to)
			if err != nil {
				return nil, err
			}
			ranges = append(ranges, r)
			continue
		}
		defs = append(defs, plotDef{name: name, text: value})
		if name == "x" || name == "y" || name == "z" {
			p.formulas = append(p.formulas, name+" = "+value)
		}
	}
	if err := compile(defs, ranges); err != nil {
		return nil, err
	}
	if err := p.sample(ranges, defs); err != nil {
		return nil, err
	}
	if err := p.fit(); err != nil {
		return nil, err
	}
	// A shape that is given by its parameters, such as a sphere, keeps its form.
	if len(p.grids) > 0 && !slices.ContainsFunc(ranges, func(r plotRange) bool { return r.name == "x" || r.name == "y" }) {
		dx, dy, dz := p.hi.x-p.lo.x, p.hi.y-p.lo.y, p.hi.z-p.lo.z
		longest := max(dx, dy, dz)
		p.size = vec3{max(0.1, dx/longest), max(0.1, dy/longest), max(0.1, dz/longest)}
	}
	return p, nil
}

// moreDefs is where a line goes on with another definition: u = 0..1, v = 0..2.
var moreDefs = textutil.Lazily(`[,;]\s*[\pL_][\pL\d_]*\s*(?:\([^()]*\)\s*)?=`)

// splitDefs gives each definition a line of its own.
func splitDefs(lines []string) []string {
	var out []string
	for _, line := range lines {
		from := 0
		for _, at := range moreDefs.Get().FindAllStringIndex(line, -1) {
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

// compile parses the formulas, which may use each other's names.
func compile(defs []plotDef, ranges []plotRange) error {
	known := func(s string) bool {
		return slices.ContainsFunc(defs, func(d plotDef) bool { return d.name == s }) ||
			slices.ContainsFunc(ranges, func(r plotRange) bool { return r.name == s })
	}
	for i, d := range defs {
		f, err := parseFormula(d.text, known)
		if err != nil {
			return err
		}
		defs[i].f = f
	}
	return nil
}

func constant(s string) (float64, error) {
	f, err := parseFormula(s, func(string) bool { return false })
	if err != nil {
		return 0, err
	}
	if v := f(nil); !math.IsNaN(v) && !math.IsInf(v, 0) {
		return v, nil
	}
	return 0, errPlot
}

func parsePoint(line string) (vec3, error) {
	f := strings.FieldsFunc(strings.Trim(line, "()[]"), func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == ';' })
	if len(f) != 3 {
		return vec3{}, errPlot
	}
	var v [3]float64
	for i := range v {
		n, err := strconv.ParseFloat(f[i], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return vec3{}, errPlot
		}
		v[i] = n
	}
	return vec3{v[0], v[1], v[2]}, nil
}

// sample turns the formulas into points.
func (p *plot) sample(ranges []plotRange, defs []plotDef) error {
	zs := 0
	for _, d := range defs {
		if d.name == "z" {
			zs++
		}
	}
	if zs == 0 && len(p.points) > 0 && len(ranges) == 0 {
		return nil
	}
	if zs == 0 || len(ranges) < 1 || len(ranges) > 2 {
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
	}
	return nil
}

func (v vec3) finite() bool {
	s := v.x + v.y + v.z
	return !math.IsNaN(s) && !math.IsInf(s, 0)
}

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
	add(p.points)
	if len(zs) == 0 {
		return errPlot
	}
	slices.Sort(xs)
	slices.Sort(ys)
	slices.Sort(zs)
	low, high := zs[len(zs)/50], zs[len(zs)-1-len(zs)/50]
	if all := zs[len(zs)-1] - zs[0]; len(p.points) > 0 || high <= low || all < 6*(high-low) {
		low, high = zs[0], zs[len(zs)-1]
	}
	p.lo.x, p.hi.x = widen(xs[0], xs[len(xs)-1])
	p.lo.y, p.hi.y = widen(ys[0], ys[len(ys)-1])
	p.lo.z, p.hi.z = widen(low, high)
	return nil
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
