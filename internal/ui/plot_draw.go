package ui

import (
	"cmp"
	"image"
	"image/color"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	plotWidthPx  = 1200
	plotHeightPx = 840
	// Edges are smooth because the picture is drawn this many times as large.
	plotSmooth = 2
)

// plotView is the direction that a plot is seen from, in radians.
type plotView struct{ yaw, pitch float64 }

var plotFront = plotView{yaw: 0.62, pitch: 0.5}

// plotColors go from the lowest z to the highest: dark enough and light enough
// to be told apart on a dark terminal and on a light one.
var plotColors = []color.RGBA{
	{84, 70, 160, 255}, {58, 110, 180, 255}, {38, 150, 160, 255}, {70, 185, 120, 255}, {160, 210, 70, 255}, {250, 215, 60, 255},
}

var (
	plotGrid = color.RGBA{128, 134, 146, 255}
	plotInk  = color.RGBA{150, 156, 168, 255}
	// pathColor is none of the colors of a height.
	pathColor = color.RGBA{255, 84, 84, 255}
	pathEdge  = color.RGBA{60, 16, 24, 255}
)

// plotNear is how much nearer than it is a point counts, or the surface that it lies on
// would hide half of it.
const plotNear = 0.12

func plotColor(t float64) color.RGBA {
	t = min(1, max(0, t)) * float64(len(plotColors)-1)
	i := min(int(t), len(plotColors)-2)
	return mixColor(plotColors[i], plotColors[i+1], t-float64(i))
}

func mixColor(a, b color.RGBA, t float64) color.RGBA {
	mix := func(a, b uint8) uint8 { return uint8(float64(a) + (float64(b)-float64(a))*t) }
	return color.RGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 255}
}

// spot is a point of the plot on the picture; far grows away from the viewer.
type spot struct{ x, y, far float64 }

// plotCanvas draws a plot from one side.
type plotCanvas struct {
	img                    *image.RGBA
	sinY, cosY, sinP, cosP float64
	size                   vec3
	scale                  float64           // pixels for a unit
	pen                    float64           // pixels for a thin line
	written                []image.Rectangle // where there is text
}

// draw is the picture of p seen from v, w x h pixels, on nothing.
func (p *plot) draw(v plotView, w, h, smooth int) *image.RGBA {
	c := &plotCanvas{img: image.NewRGBA(image.Rect(0, 0, w*smooth, h*smooth)), size: p.size}
	c.sinY, c.cosY = math.Sincos(v.yaw)
	c.sinP, c.cosP = math.Sincos(v.pitch)
	c.pen = float64(h*smooth) / 560
	// As large as there is room for at this height of the eye, however it is turned.
	flat := math.Hypot(p.size.x, p.size.y)
	tall := p.size.z*math.Abs(c.cosP) + flat*math.Abs(c.sinP)
	numbers := max(c.widest(ticks(p.lo.x, p.hi.x)), c.widest(ticks(p.lo.y, p.hi.y)), c.widest(ticks(p.lo.z, p.hi.z)))
	c.scale = min((float64(w*smooth)/2-38*c.pen-numbers)/flat, (float64(h*smooth)/2-45*c.pen)/tall)
	c.frame(p)
	shapes := p.shapes(c)
	slices.SortStableFunc(shapes, func(a, b plotShape) int { return cmp.Compare(b.far, a.far) })
	for _, s := range shapes {
		c.shape(s)
	}
	for _, s := range shapes { // what is behind the surface shows as a thin line
		switch {
		case s.path && len(s.at) == 2:
			c.line(s.at[0], s.at[1], 1.3*c.pen, pathColor)
		case s.path:
			c.disc(s.at[0], 2*c.pen, pathColor)
		}
	}
	if smooth == 1 {
		return c.img
	}
	return downscale(c.img, w, h)
}

func (c *plotCanvas) spot(v vec3) spot {
	v = vec3{v.x * c.size.x, v.y * c.size.y, v.z * c.size.z}
	x, y, z := v.x*c.cosY-v.y*c.sinY, v.x*c.sinY+v.y*c.cosY, v.z
	b := c.img.Bounds()
	return spot{
		x:   float64(b.Dx())/2 + x*c.scale,
		y:   float64(b.Dy())/2 - (z*c.cosP+y*c.sinP)*c.scale,
		far: y*c.cosP - z*c.sinP,
	}
}

// plotShape is a piece of a surface, a piece of a curve or a point: four, two
// or one spots.
type plotShape struct {
	at    []spot
	far   float64
	color color.RGBA
	arrow bool
	path  bool
	end   bool // the first or the last point of a path
}

// placed is the shape between the points at, if all of them are within the box.
func (p *plot) placed(c *plotCanvas, shade float64, at []vec3) (s plotShape, ok bool) {
	height := 0.0
	for _, v := range at {
		u := p.unit(v)
		if !v.finite() || math.Abs(u.z) > 1.0001 {
			return s, false
		}
		sp := c.spot(u)
		s.at = append(s.at, sp)
		s.far += sp.far / float64(len(at))
		height += u.z / float64(len(at))
	}
	s.color = mixColor(color.RGBA{}, plotColor((height+1)/2), shade)
	return s, true
}

func (p *plot) shapes(c *plotCanvas) []plotShape {
	var out []plotShape
	add := func(shade float64, at ...vec3) {
		if s, ok := p.placed(c, shade, at); ok {
			out = append(out, s)
		}
	}
	for _, g := range p.grids {
		for i := range len(g) - 1 {
			for j := range len(g[i]) - 1 {
				a, b, d, e := g[i][j], g[i+1][j], g[i+1][j+1], g[i][j+1]
				add(p.light(a, b, d, e), a, b, d, e)
			}
		}
	}
	for _, line := range p.curves {
		for i := range len(line) - 1 {
			add(1, line[i], line[i+1])
		}
	}
	p.marks(func(s plotShape) { out = append(out, s) }, c)
	return out
}

// marks are the points, the vectors and the paths.
func (p *plot) marks(add func(plotShape), c *plotCanvas) {
	names := p.groups()
	for i, v := range p.points {
		if s, ok := p.placed(c, 1, []vec3{v}); ok {
			s.far -= plotNear
			if len(names) > 1 {
				s.color = groupColor(names, p.of[i])
			}
			add(s)
		}
	}
	for i, a := range p.arrows {
		if s, ok := p.placed(c, 1, []vec3{a.from, a.to}); ok {
			s.arrow, s.far, s.color = true, s.far-plotNear, chartColors[(len(names)+i)%maxChartSeries]
			add(s)
		}
	}
	for _, line := range p.paths {
		for i := range line {
			if i > 0 {
				if s, ok := p.placed(c, 1, line[i-1:i+1]); ok {
					s.path, s.far = true, s.far-plotNear
					add(s)
				}
			}
			if s, ok := p.placed(c, 1, line[i:i+1]); ok { // over the lines that it joins
				s.path, s.end, s.far = true, i == 0 || i == len(line)-1, s.far-1.25*plotNear
				add(s)
			}
		}
	}
}

// light is how bright a piece of a surface is: most where it faces a light
// from the upper left.
func (p *plot) light(a, b, c, d vec3) float64 {
	ua, ub, uc, ud := p.unit(a), p.unit(b), p.unit(c), p.unit(d)
	s, t := vec3{uc.x - ua.x, uc.y - ua.y, uc.z - ua.z}, vec3{ud.x - ub.x, ud.y - ub.y, ud.z - ub.z}
	n := vec3{s.y*t.z - s.z*t.y, s.z*t.x - s.x*t.z, s.x*t.y - s.y*t.x}
	size := math.Sqrt(n.x*n.x + n.y*n.y + n.z*n.z)
	if size == 0 || math.IsNaN(size) {
		return 1
	}
	return 0.62 + 0.38*math.Abs(-0.45*n.x-0.35*n.y+0.82*n.z)/size
}

func (c *plotCanvas) shape(s plotShape) {
	switch {
	case s.path:
		c.path(s)
		return
	case s.arrow:
		c.arrow(s.at[0], s.at[1], 4*c.pen, s.color)
		return
	}
	switch len(s.at) {
	case 1:
		c.disc(s.at[0], 6*c.pen, mixColor(color.RGBA{}, s.color, 0.55))
		c.disc(s.at[0], 4.8*c.pen, s.color)
	case 2:
		c.line(s.at[0], s.at[1], 3*c.pen, s.color)
	default:
		c.triangle(s.at[0], s.at[1], s.at[2], s.color)
		c.triangle(s.at[0], s.at[2], s.at[3], s.color)
		edge := mixColor(color.RGBA{}, s.color, 0.78)
		c.line(s.at[0], s.at[1], 0.7*c.pen, edge)
		c.line(s.at[0], s.at[3], 0.7*c.pen, edge)
	}
}

// path draws a piece of a path or a point on it.
func (c *plotCanvas) path(s plotShape) {
	if len(s.at) == 2 {
		c.line(s.at[0], s.at[1], 5*c.pen, pathEdge)
		c.line(s.at[0], s.at[1], 3.2*c.pen, pathColor)
		return
	}
	r := 3.6 * c.pen
	if s.end {
		r = 6 * c.pen
	}
	c.disc(s.at[0], r+1.2*c.pen, pathEdge)
	c.disc(s.at[0], r, pathColor)
}

func (c *plotCanvas) set(x, y int, col color.RGBA) {
	if image.Pt(x, y).In(c.img.Rect) {
		c.img.SetRGBA(x, y, col)
	}
}

func (c *plotCanvas) disc(at spot, r float64, col color.RGBA) {
	for y := int(at.y - r); y <= int(at.y+r)+1; y++ {
		for x := int(at.x - r); x <= int(at.x+r)+1; x++ {
			if dx, dy := float64(x)-at.x, float64(y)-at.y; dx*dx+dy*dy <= r*r {
				c.set(x, y, col)
			}
		}
	}
}

// line draws from a to b as a row of discs, thick pixels wide.
func (c *plotCanvas) line(a, b spot, thick float64, col color.RGBA) {
	size := c.img.Rect.Size()
	for at := range placesBetween(a, b, float64(size.X), float64(size.Y), thick) {
		if thick < 2 {
			c.set(int(at.x), int(at.y), col)
			continue
		}
		c.disc(at, thick/2, col)
	}
}

// placesBetween steps from a to b, a pixel at a time, as far as that is on a field of w x h or
// at most margin beside it: a line is as long as the numbers that a model writes are large.
func placesBetween(a, b spot, w, h, margin float64) iter.Seq[spot] {
	return func(yield func(spot) bool) {
		n := math.Floor(max(math.Abs(b.x-a.x), math.Abs(b.y-a.y))) + 1
		from, to := 0.0, 1.0
		for _, way := range [2][3]float64{{a.x, b.x - a.x, w}, {a.y, b.y - a.y, h}} {
			start, by, end := way[0], way[1], way[2]
			if by != 0 {
				in, out := (-margin-1-start)/by, (end+margin+1-start)/by
				from, to = max(from, min(in, out)), min(to, max(in, out))
			}
		}
		for i := math.Floor(from * n); i <= min(n, math.Floor(to*n)+1); i++ {
			if t := i / n; !yield(spot{x: a.x + (b.x-a.x)*t, y: a.y + (b.y-a.y)*t}) {
				return
			}
			if i+1 == i {
				return // the steps are smaller than such a number can tell
			}
		}
	}
}

func (c *plotCanvas) triangle(p, q, r spot, col color.RGBA) {
	area := (q.x-p.x)*(r.y-p.y) - (q.y-p.y)*(r.x-p.x)
	if area == 0 {
		return
	}
	for y := int(min(p.y, q.y, r.y)); y <= int(max(p.y, q.y, r.y))+1; y++ {
		for x := int(min(p.x, q.x, r.x)); x <= int(max(p.x, q.x, r.x))+1; x++ {
			fx, fy := float64(x), float64(y)
			u := ((q.x-fx)*(r.y-fy) - (q.y-fy)*(r.x-fx)) / area
			v := ((r.x-fx)*(p.y-fy) - (r.y-fy)*(p.x-fx)) / area
			if u >= -0.001 && v >= -0.001 && u+v <= 1.001 {
				c.set(x, y, col)
			}
		}
	}
}

// frame draws the three walls behind the plot with their grids, and the
// numbers along the edges in front of them.
func (c *plotCanvas) frame(p *plot) {
	side := func(v float64) float64 {
		if v < 0 {
			return -1
		}
		return 1
	}
	// The walls are on the sides that are farther away.
	wx, wy, wz := side(c.sinY*c.cosP), side(c.cosY*c.cosP), -side(c.sinP)
	c.walls(wx, wy, wz)
	xs, ys, zs := ticks(p.lo.x, p.hi.x), ticks(p.lo.y, p.hi.y), ticks(p.lo.z, p.hi.z)
	thin := func(a, b vec3) { c.line(c.spot(a), c.spot(b), 0.8*c.pen, plotGrid) }
	for _, v := range xs {
		x := p.unit(vec3{x: v}).x
		thin(vec3{x, -1, wz}, vec3{x, 1, wz})
		thin(vec3{x, wy, -1}, vec3{x, wy, 1})
	}
	for _, v := range ys {
		y := p.unit(vec3{y: v}).y
		thin(vec3{-1, y, wz}, vec3{1, y, wz})
		thin(vec3{wx, y, -1}, vec3{wx, y, 1})
	}
	// The z axis stands on the edge that is at the left end of the picture.
	zx, zy := wx, -wy
	if c.spot(vec3{-wx, wy, 0}).x < c.spot(vec3{wx, -wy, 0}).x {
		zx, zy = -wx, wy
	}
	for _, v := range zs {
		z := p.unit(vec3{z: v}).z
		thin(vec3{-1, wy, z}, vec3{1, wy, z})
		thin(vec3{wx, -1, z}, vec3{wx, 1, z})
	}
	c.edge("x", xs, func(v float64) vec3 { return vec3{p.unit(vec3{x: v}).x, -wy, wz} })
	c.edge("y", ys, func(v float64) vec3 { return vec3{-wx, p.unit(vec3{y: v}).y, wz} })
	// The end of another axis is where z ends at its floor.
	c.edge("z", slices.DeleteFunc(zs, func(v float64) bool { return p.unit(vec3{z: v}).z*wz > 0.93 }), func(v float64) vec3 {
		return vec3{zx, zy, p.unit(vec3{z: v}).z}
	})
	thick := func(a, b vec3) { c.line(c.spot(a), c.spot(b), 1.6*c.pen, plotInk) }
	thick(vec3{-1, -wy, wz}, vec3{1, -wy, wz})
	thick(vec3{-wx, -1, wz}, vec3{-wx, 1, wz})
	thick(vec3{zx, zy, -1}, vec3{zx, zy, 1})
}

// edge writes the values beside the edge that at goes along, on the side away from the
// middle of the box, and the name of the axis farther out. The distances are those of
// the picture, so that nothing lies on another when the edge is seen from its side.
func (c *plotCanvas) edge(name string, values []float64, at func(v float64) vec3) {
	if len(values) == 0 {
		return
	}
	a, b := c.spot(at(values[0])), c.spot(at(values[len(values)-1]))
	middle, center := spot{x: (a.x + b.x) / 2, y: (a.y + b.y) / 2}, c.spot(vec3{})
	out := spot{x: a.y - b.y, y: b.x - a.x}
	if long := math.Hypot(out.x, out.y); long > c.pen {
		out.x, out.y = out.x/long, out.y/long
	} else { // seen from its end
		out = spot{y: 1}
	}
	if out.x*(middle.x-center.x)+out.y*(middle.y-center.y) < 0 {
		out.x, out.y = -out.x, -out.y
	}
	beside := func(p spot, s string, far float64) spot {
		far += math.Abs(out.x)*c.textWidth(s)/2 + math.Abs(out.y)*3*plotUnit*c.pen
		return spot{x: p.x + out.x*far, y: p.y + out.y*far}
	}
	text := c.widest(values)
	high := 6 * plotUnit * c.pen
	apart := 6*c.pen + math.Abs(out.y)*text + math.Abs(out.x)*high
	last := spot{x: math.Inf(-1)}
	for _, v := range values {
		s, p := tickText(v, values), c.spot(at(v))
		// The first number of another axis may be there, at the corner of the two.
		if to := beside(p, s, 9*c.pen); math.Hypot(p.x-last.x, p.y-last.y) >= apart && c.isFree(to, s) {
			c.text(to, s)
			last = p
		}
	}
	c.text(beside(middle, name, 22*c.pen+math.Abs(out.x)*text+math.Abs(out.y)*high), name)
}

// widest is how wide the widest of values is as text.
func (c *plotCanvas) widest(values []float64) (w float64) {
	for _, v := range values {
		w = max(w, c.textWidth(tickText(v, values)))
	}
	return w
}

// walls draws the outlines of the three walls.
func (c *plotCanvas) walls(wx, wy, wz float64) {
	outline := func(v ...vec3) {
		for i := range v {
			c.line(c.spot(v[i]), c.spot(v[(i+1)%len(v)]), 0.8*c.pen, plotGrid)
		}
	}
	outline(vec3{-1, -1, wz}, vec3{1, -1, wz}, vec3{1, 1, wz}, vec3{-1, 1, wz})
	outline(vec3{-1, wy, -1}, vec3{1, wy, -1}, vec3{1, wy, 1}, vec3{-1, wy, 1})
	outline(vec3{wx, -1, -1}, vec3{wx, 1, -1}, vec3{wx, 1, 1}, vec3{wx, -1, 1})
}

func tickText(v float64, all []float64) string {
	digits := 0
	if len(all) > 1 {
		digits = max(0, -int(math.Floor(math.Log10(all[1]-all[0])+1e-9)))
	}
	if a := max(math.Abs(all[0]), math.Abs(all[len(all)-1])); a >= 1e5 || digits > 4 {
		return strings.Replace(strconv.FormatFloat(v, 'g', 3, 64), "e+0", "e", 1)
	}
	return strconv.FormatFloat(v, 'f', digits, 64)
}

// plotStrokes are the characters of the axes as lines on a field of 4 x 6,
// each point a digit for x and one for y from the top.
var plotStrokes = map[rune]string{
	'0': "10 30 41 45 36 16 05 01 10", '1': "11 20 26|16 36", '2': "01 10 30 41 42 06 46",
	'3': "01 10 30 41 42 33 23|33 44 45 36 16 05", '4': "36 30 04 44", '5': "40 00 03 33 44 45 36 16 05",
	'6': "40 20 02 05 16 36 45 44 33 03", '7': "00 40 16", '8': "10 30 41 42 33 13 02 01 10|13 04 05 16 36 45 44 33",
	'9': "06 26 44 41 30 10 01 02 13 43", '-': "13 33", '.': "25 26", 'e': "04 44 43 32 12 03 05 16 36",
	'x': "02 46|42 06", 'y': "02 24|42 24 16 06", 'z': "02 42 06 46",
}

// plotUnit is the side of that field's squares, in thin lines.
const plotUnit = 2.1

func (c *plotCanvas) textWidth(s string) float64 { return float64(len(s)*6-2) * plotUnit * c.pen }

// place is where s stands with its middle at at, and a little around it.
func (c *plotCanvas) place(at spot, s string) image.Rectangle {
	w, h := c.textWidth(s)/2+3*c.pen, 3*plotUnit*c.pen+2*c.pen
	return image.Rect(int(at.x-w), int(at.y-h), int(at.x+w), int(at.y+h))
}

func (c *plotCanvas) isFree(at spot, s string) bool {
	return !slices.ContainsFunc(c.written, c.place(at, s).Overlaps)
}

// text writes s with its middle at at.
func (c *plotCanvas) text(at spot, s string) {
	c.written = append(c.written, c.place(at, s))
	unit := plotUnit * c.pen
	x := at.x - c.textWidth(s)/2
	for _, ch := range s {
		for _, stroke := range strings.Split(plotStrokes[ch], "|") {
			points := strings.Fields(stroke)
			for i := range max(0, len(points)-1) {
				a, b := points[i], points[i+1]
				on := func(p string) spot {
					return spot{x: x + float64(p[0]-'0')*unit, y: at.y + (float64(p[1]-'0')-3)*unit}
				}
				c.line(on(a), on(b), 1.5*c.pen, plotInk)
			}
		}
		x += 6 * unit
	}
}
