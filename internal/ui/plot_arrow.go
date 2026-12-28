package ui

import (
	"image/color"
	"math"
	"slices"
	"strings"
)

// Arrows are the vectors of a chart or a 3D plot, a line each: "v: 0, 0 -> 2, 1". Without
// a start it is the origin.

type plotArrow struct {
	name     string
	from, to vec3
}

const arrowSigns = "->"

// parseArrow reads a line with dims numbers at each end, and reports false for a line
// that is no arrow.
func parseArrow(line string, dims int) (a plotArrow, ok bool, err error) {
	line = strings.NewReplacer("-->", arrowSigns, "→", arrowSigns).Replace(line)
	from, to, ok := strings.Cut(line, arrowSigns)
	if !ok {
		return a, false, nil
	}
	if at := strings.LastIndex(from, ":"); at >= 0 {
		a.name, from = strings.TrimSpace(from[:at]), from[at+1:]
	}
	end := func(s string) (vec3, error) {
		v, err := parsePoint(strings.TrimSpace(s))
		if err == nil && math.IsNaN(v.z) != (dims == 2) {
			err = errPlot
		}
		if dims == 2 {
			v.z = 0
		}
		return v, err
	}
	if strings.TrimSpace(from) != "" {
		if a.from, err = end(from); err != nil {
			return a, true, err
		}
	}
	a.to, err = end(to)
	return a, true, err
}

// arrow draws a line from a to b with a head at b.
func (c *plotCanvas) arrow(a, b spot, thick float64, col color.RGBA) {
	c.line(a, b, thick, col)
	for _, side := range arrowHead(a, b, 5*thick) {
		c.line(b, side, thick, col)
	}
}

// arrowHead are the ends of the two lines that make the head of an arrow from a to b.
func arrowHead(a, b spot, size float64) []spot {
	long := math.Hypot(b.x-a.x, b.y-a.y)
	if long == 0 {
		return nil
	}
	size = min(size, long/2)
	back := math.Atan2(a.y-b.y, a.x-b.x)
	var ends []spot
	for _, turn := range []float64{-0.45, 0.45} {
		sin, cos := math.Sincos(back + turn)
		ends = append(ends, spot{x: b.x + size*cos, y: b.y + size*sin})
	}
	return ends
}

// evenScale widens the plane until a step to the right is as long as one up, so that
// vectors keep their angles. An axis whose ends were given stays, when the other is free.
func (c *chart) evenScale(xGiven, yGiven bool, wide float64) {
	w, h := c.xs[1]-c.xs[0], c.hi-c.lo
	grow := func(lo, hi, by float64) (float64, float64) { return lo - by/2, hi + by/2 }
	switch {
	case xGiven && yGiven:
	case w > h*wide && !yGiven:
		c.lo, c.hi = grow(c.lo, c.hi, w/wide-h)
	case w < h*wide && !xGiven:
		c.xs[0], c.xs[1] = grow(c.xs[0], c.xs[1], h*wide-w)
	}
}

// groupColor is the color of a point among those of several groups.
func groupColor(names []string, of string) color.RGBA {
	return chartColors[max(0, slices.Index(names, of))%maxChartSeries]
}
