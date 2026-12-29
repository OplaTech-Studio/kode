package ui

import (
	"math"
	"slices"
	"strings"
)

// chartLoop is a line that is no function of x: a circle, by its equation x^2 + y^2 = 9 or
// by its parameter, x = cos(t) and y = sin(t).
type chartLoop struct {
	name string
	legs [][2]planePoint
}

const (
	loopRes  = 180 // steps along each axis in which an equation is followed
	paramRes = 600
)

// equation reads a definition whose left side is a formula of y, and reports false for one
// whose left side is a name. An equation that cannot be read is an error, since what stands
// behind its "=" alone would be another line.
func equation(d plotDef, besideY bool) (f formula, ok bool, err error) {
	names := formulaNames.Get().FindAllString(d.name, -1)
	has := func(axis string) bool { // xy is x times y
		return slices.ContainsFunc(names, func(n string) bool { return strings.Trim(n, "xy") == "" && strings.Contains(n, axis) })
	}
	if !has("y") || d.name == "y" || besideY && !has("x") || strings.Contains(d.name, "=") {
		return nil, false, nil // y = ..., -y^2 as the name of a line beside y, or y=1: -ln(x)
	}
	known := func(s string) bool { return s == "x" || s == "y" }
	left, err := parseFormula(d.name, known)
	if err != nil {
		if has("x") {
			return nil, false, errChart
		}
		return nil, false, nil
	}
	right, err := parseFormula(d.text, known)
	if err != nil {
		return nil, false, err
	}
	return func(env map[string]float64) float64 { return left(env) - right(env) }, true, nil
}

// loops takes the equations and the curves of a parameter out of defs, follows them, and
// returns the rest.
func (c *chart) loopsOf(ranges []plotRange, defs []plotDef) ([]plotDef, error) {
	named := func(name string) bool {
		return slices.ContainsFunc(defs, func(d plotDef) bool { return d.name == name })
	}
	if len(ranges) == 1 && ranges[0].name != "x" && ranges[0].name != "y" && named("x") && named("y") {
		return nil, c.followParameter(ranges[0], defs)
	}
	var rest []plotDef
	for _, d := range defs {
		f, ok, err := equation(d, named("y"))
		switch {
		case err != nil:
			return nil, err
		case !ok:
			rest = append(rest, d)
			continue
		case len(ranges) == 0 || ranges[0].name != "x" || len(ranges) == 2 && ranges[1].name != "y":
			return nil, errChart
		}
		x, y := ranges[0], ranges[len(ranges)-1]
		c.loops = append(c.loops, chartLoop{name: d.name + " = " + d.text, legs: zeroLine(f, x, y)})
	}
	return rest, nil
}

func (c *chart) followParameter(t plotRange, defs []plotDef) error {
	if err := compile(defs, []plotRange{t}); err != nil {
		return err
	}
	name := ""
	for _, d := range defs {
		switch {
		case d.name == "x":
			name = "x = " + d.text + name
		case d.name == "y":
			name += ", y = " + d.text
		case !slices.ContainsFunc(defs, func(other plotDef) bool { return other.uses(d.name) }):
			return errChart // a second line, over another axis
		}
	}
	loop := chartLoop{name: name}
	env := map[string]float64{}
	var last planePoint
	for i := range paramRes + 1 {
		env[t.name] = t.from + (t.to-t.from)*float64(i)/paramRes
		for _, d := range defs {
			env[d.name] = d.f(env)
		}
		at := planePoint{x: env["x"], y: env["y"]}
		if i > 0 && at.finite() && last.finite() {
			loop.legs = append(loop.legs, [2]planePoint{last, at})
		}
		last = at
	}
	c.loops = append(c.loops, loop)
	return nil
}

// drawLoops puts the loops on p, a field of w x h.
func (c *chart) drawLoops(p *plotCanvas, w, h float64) {
	for k, l := range c.loops {
		for _, leg := range l.legs {
			p.line(c.placed(leg[0], w, h), c.placed(leg[1], w, h), 1.1*p.pen, chartColors[(k+c.loopColor())%maxChartSeries])
		}
	}
}

// ends are all points that the plane has to show, a line of a formula left aside.
func (c *chart) ends() []planePoint {
	all := slices.Clone(c.points)
	for _, a := range c.arrows {
		all = append(all, planePoint{x: a.from.x, y: a.from.y}, planePoint{x: a.to.x, y: a.to.y})
	}
	for _, l := range c.loops {
		for _, leg := range l.legs {
			all = append(all, leg[0], leg[1])
		}
	}
	return all
}

func (p planePoint) finite() bool { return !math.IsNaN(p.x+p.y) && !math.IsInf(p.x+p.y, 0) }

// zeroLine is where f of x and y is zero, in short pieces: one through each cell of a grid
// whose corners lie on both sides of the line.
func zeroLine(f formula, x, y plotRange) (legs [][2]planePoint) {
	env := map[string]float64{}
	corner := func(i, j int) (planePoint, float64) {
		p := planePoint{x: x.from + (x.to-x.from)*float64(i)/loopRes, y: y.from + (y.to-y.from)*float64(j)/loopRes}
		env["x"], env["y"] = p.x, p.y
		return p, f(env)
	}
	for i := range loopRes {
		for j := range loopRes {
			var cut []planePoint
			a, va := corner(i, j)
			for _, next := range [4][2]int{{i + 1, j}, {i + 1, j + 1}, {i, j + 1}, {i, j}} {
				b, vb := corner(next[0], next[1])
				if (va < 0) != (vb < 0) && !math.IsNaN(va+vb) && !math.IsInf(va-vb, 0) {
					t := va / (va - vb)
					cut = append(cut, planePoint{x: a.x + (b.x-a.x)*t, y: a.y + (b.y-a.y)*t})
				}
				a, va = b, vb
			}
			for k := 0; k+1 < len(cut); k += 2 {
				legs = append(legs, [2]planePoint{cut[k], cut[k+1]})
			}
		}
	}
	return legs
}
