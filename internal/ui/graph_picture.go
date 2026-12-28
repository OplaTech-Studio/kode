package ui

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"
)

// On a terminal that shows pictures in cells the graph is one: round nodes with
// light on them and thin lines that fade with the distance. The labels stay text.
const (
	graphCellW, graphCellH = 12, 24
	// The number of the picture. imageNumber gives only odd ones.
	graphPictureNumber = 0xA17000
	cellsPerLabel      = 170 // so that the labels leave room for the picture
)

var (
	graphPictureKeys = fmt.Sprintf("U=1,i=%d,", graphPictureNumber)
	graphPictureGone = fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", graphPictureNumber)
)

var graphGroupRGB = [graphGroupStyles]color.RGBA{
	{64, 156, 240, 255}, {232, 110, 190, 255}, {62, 200, 130, 255}, {240, 158, 66, 255}, {150, 120, 250, 255}, {214, 186, 84, 255},
}

// asPicture reports whether the frame is one: there are marks for so many cells.
func (r *GraphRenderer) asPicture() bool {
	return r.pictures && r.w <= len(cellMarks) && r.h <= len(cellMarks)
}

type graphPicture struct{ img *image.RGBA }

func (g *graphPicture) blend(x, y int, c color.RGBA, a float64) {
	if a <= 0 || !image.Pt(x, y).In(g.img.Rect) {
		return
	}
	a = min(1, a)
	i := g.img.PixOffset(x, y)
	px := g.img.Pix[i : i+4 : i+4]
	mix := func(old uint8, new uint8) uint8 { return uint8(float64(old)*(1-a) + float64(new)*a) }
	px[0], px[1], px[2], px[3] = mix(px[0], c.R), mix(px[1], c.G), mix(px[2], c.B), mix(px[3], 255)
}

// line is a soft line whose color goes from ca to cb.
func (g *graphPicture) line(ax, ay, bx, by, thick float64, ca, cb color.RGBA, aa, ab float64) {
	dx, dy := bx-ax, by-ay
	l2 := dx*dx + dy*dy
	if l2 == 0 {
		return
	}
	pad := thick + 1
	for y := int(min(ay, by) - pad); y <= int(max(ay, by)+pad); y++ {
		// Only the columns near the line in this row.
		x0, x1 := min(ax, bx)-pad, max(ax, bx)+pad
		if math.Abs(dy) > 1 {
			t0, t1 := (float64(y)-pad-ay)/dy, (float64(y)+pad-ay)/dy
			x0, x1 = max(x0, min(ax+t0*dx, ax+t1*dx)-pad), min(x1, max(ax+t0*dx, ax+t1*dx)+pad)
		}
		for x := int(x0); x <= int(x1)+1; x++ {
			px, py := float64(x)+0.5-ax, float64(y)+0.5-ay
			t := min(1, max(0, (px*dx+py*dy)/l2))
			d := math.Hypot(px-t*dx, py-t*dy)
			g.blend(x, y, mixColor(ca, cb, t), (aa+(ab-aa)*t)*min(1, max(0, thick/2+0.5-d)))
		}
	}
}

// ball is a node: a sphere lit from the upper left, with a glow around it.
func (g *graphPicture) ball(cx, cy, r, glow float64, c color.RGBA, a float64) {
	white, dark := color.RGBA{255, 255, 255, 255}, color.RGBA{10, 14, 24, 255}
	reach := r * (1 + glow)
	for y := int(cy - reach); y <= int(cy+reach)+1; y++ {
		for x := int(cx - reach); x <= int(cx+reach)+1; x++ {
			dx, dy := (float64(x)+0.5-cx)/r, (float64(y)+0.5-cy)/r
			d := math.Hypot(dx, dy)
			if d > 1 && glow > 0 {
				f := max(0, 1-(d-1)/glow)
				g.blend(x, y, c, 0.35*a*f*f)
			}
			edge := min(1, max(0, (1-d)*r+0.5))
			if edge == 0 {
				continue
			}
			z := math.Sqrt(max(0, 1-d*d))
			light := max(0, -0.5*dx-0.6*dy+0.62*z)
			shaded := mixColor(dark, c, 0.35+0.65*min(1, light+0.25))
			shine := math.Pow(max(0, light), 14)
			g.blend(x, y, mixColor(shaded, white, 0.75*shine), a*edge)
		}
	}
}

// drawPicture draws the scene that is in r.pts.
func (r *GraphRenderer) drawPicture(d *graphData, refs []graphEdgeRef, focus int32) {
	g := &graphPicture{img: image.NewRGBA(image.Rect(0, 0, r.w*graphCellW, r.h*graphCellH))}
	at := func(i int32) (x, y, depth float64) {
		p := r.pts[i]
		if p.fx == 0 && p.fy == 0 {
			p.fx, p.fy = float64(p.x)+0.5, float64(p.y)+0.5
		}
		return p.fx * graphCellW / 2, p.fy * graphCellH / 4, min(1, max(0, (p.z+1)/2))
	}
	colorOf := func(i int32) color.RGBA {
		if d.nodes[i].Dim {
			return color.RGBA{120, 128, 142, 255}
		}
		return graphGroupRGB[d.nodes[i].Group%graphGroupStyles]
	}
	for _, ref := range refs {
		if !r.pts[ref.a].shown || !r.pts[ref.b].shown {
			continue
		}
		ax, ay, az := at(ref.a)
		bx, by, bz := at(ref.b)
		strong, thick := 0.6, 1.6
		if ref.a == focus || ref.b == focus {
			strong, thick = 0.95, 2.2
		}
		g.line(ax, ay, bx, by, thick, colorOf(ref.a), colorOf(ref.b), strong*(0.25+0.75*az), strong*(0.25+0.75*bz))
	}
	grow := min(1.7, max(1, math.Sqrt(float64(r.w*r.h)/4800))) // larger in a larger window
	for _, i := range r.order {
		x, y, z := at(i)
		size := 7 + 11*math.Sqrt(float64(d.nodes[i].Weight)/float64(max(1, d.maxWeight)))
		size *= (0.62 + 0.55*z) * grow
		glow := 0.9
		if i == focus {
			glow = 2.4
		}
		g.ball(x, y, size, glow, colorOf(i), 0.45+0.55*z)
	}
	r.frame.picture = kittyImage(encodeFast(g.img), graphPictureKeys, r.w, r.h)
}

// pictureCells writes the frame: labels as text, all other cells as the picture.
func (r *GraphRenderer) pictureCells() {
	const n = graphPictureNumber
	picture := fmt.Sprintf("\x1b[38;2;%d;%d;%dm", n>>16, n>>8&0xff, n&0xff)
	for row := range r.h {
		var b strings.Builder
		cur := ""
		for col := range r.w {
			c := &r.cells[row*r.w+col]
			if c.occ&occCont != 0 {
				continue
			}
			sgr, text := "", ""
			if c.text != "" {
				sgr, text = graphSGR[c.style], c.text
			} else {
				sgr, text = picture, imageCell+string(cellMarks[row])+string(cellMarks[col])
			}
			if sgr != cur {
				b.WriteString(sgrReset + sgr)
				cur = sgr
			}
			b.WriteString(text)
		}
		r.frame.Lines = append(r.frame.Lines, b.String()+sgrReset)
	}
}
