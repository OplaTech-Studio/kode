package ui

import (
	"bytes"
	"cmp"
	"fmt"
	"image"
	"image/png"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	maxPlotCols  = 76
	maxPlotRows  = 26
	halfPlotCols = 72
	// maxShownPlots bounds the plots that can still be turned.
	maxShownPlots = 50
	// A drag over one cell turns a plot by so many radians.
	turnPerCol = 0.045
	turnPerRow = 0.075
)

// shownPlot is a plot in the conversation of a Screen, which can turn it.
type shownPlot struct {
	number     uint32
	plot       *plot
	view       plotView
	cols, rows int
}

func (p *shownPlot) turn(cols, rows int) {
	p.view.yaw = math.Remainder(p.view.yaw+float64(cols)*turnPerCol, 2*math.Pi)
	p.view.pitch = min(1.5, max(-1.5, p.view.pitch+float64(rows)*turnPerRow))
}

func (p *plot) png(v plotView, smooth int) []byte {
	return encodeFast(p.draw(v, plotWidthPx, plotHeightPx, smooth))
}

func encodeFast(img image.Image) []byte {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	_ = enc.Encode(&b, img) // a Buffer takes everything
	return b.Bytes()
}

// plots reports whether a plot can be drawn here: as a picture or in colors.
func (m *markdownStream) plots() bool { return m.links.imagesOn() || !m.styles.NoColor() }

func (m *markdownStream) drawPlot(p *plot) error {
	rows, hint := m.plotRows(p)
	// Its groups and arrows are named as those of a chart are.
	names := &chart{arrows: p.arrows}
	for _, of := range p.of {
		names.points = append(names.points, planePoint{of: of})
	}
	if err := m.emitRows(append(rows, names.legend(m.styles, m.graphicWidth())...)); err != nil {
		return err
	}
	return m.emitWrappedSpans([]styledSpan{{text: strings.TrimPrefix(p.caption()+hint, " · "), style: spanDim}}, "", 0, "", 0)
}

// plotRows are the rows of the picture, and what else to say below it.
func (m *markdownStream) plotRows(p *plot) (rows []string, hint string) {
	width := m.graphicWidth()
	var data []byte
	if m.links.imagesOn() {
		data = p.png(plotFront, plotSmooth)
	}
	if len(data) == 0 || *m.imgBudget < len(data) { // the numbers at its axes cannot be read
		return halfBlocks(p.draw(plotFront, plotWidthPx, plotHeightPx, 1), min(width, halfPlotCols)), p.ranges()
	}
	*m.imgBudget -= len(data)
	cols, high := imageCells(plotWidthPx, plotHeightPx, min(width, maxPlotCols), maxPlotRows)
	if m.links.fullscreen.Load() {
		number := imageNumber(data, cols, high)
		if m.links.screen != nil {
			number = m.links.screen.keepPlot(&shownPlot{number: number, plot: p, view: plotFront, cols: cols, rows: high})
			hint = " · drag to turn it"
		}
		return numberedCells(number, data, cols, high), hint
	}
	if m.onImageRows != nil {
		m.onImageRows(high - 1)
	}
	if m.links.images == ImageKitty {
		return []string{kittyImage(data, "", cols, high)}, ""
	}
	return []string{iterm2Image(data, cols, high)}, ""
}

// keepPlot keeps p to be turned, and returns its number: one of its own when the
// conversation has the same plot already.
func (s *Screen) keepPlot(p *shownPlot) (number uint32) {
	s.plotMu.Lock()
	defer s.plotMu.Unlock()
	for same := p.number; slices.Contains(s.plotsHere, p.number); {
		same = (same*31 + 2) & 0xffffff
		p.number = same | 1
	}
	s.plotsHere = append(s.plotsHere, p.number)
	for _, old := range s.plots {
		if old.number == p.number {
			return p.number // the conversation is printed again: it stays as it was turned
		}
	}
	if s.plots = append(s.plots, p); len(s.plots) > maxShownPlots {
		s.plots = s.plots[1:]
	}
	return p.number
}

// forgetPlaces is for a conversation that is printed anew.
func (s *Screen) forgetPlaces() {
	s.plotMu.Lock()
	defer s.plotMu.Unlock()
	s.plotsHere = nil
}

// grabPlotLocked begins to turn the plot at p, if there is one.
func (s *Screen) grabPlotLocked(p selPoint, x, y int) bool {
	s.plotMu.Lock()
	defer s.plotMu.Unlock()
	shown := s.plotOf(s.cellLocked(p))
	if shown == nil {
		return false
	}
	s.turning, s.turnX, s.turnY = shown, x, y
	return true
}

// plotOf is the plot that a cell shows a part of. The caller holds plotMu.
func (s *Screen) plotOf(c cell) *shownPlot {
	if !strings.HasPrefix(c.ch, imageCell) {
		return nil
	}
	for _, shown := range s.plots {
		if shown.number == c.st.fg&^colorRGB {
			return shown
		}
	}
	return nil
}

// turnPlot turns the plot under the mouse to follow it; done draws it as fine
// as it was. It reports false when none is held.
func (s *Screen) turnPlot(x, y int, done bool) bool {
	s.plotMu.Lock()
	defer s.plotMu.Unlock()
	p := s.turning
	if p == nil {
		return false
	}
	if done {
		s.turning = nil
	} else {
		p.turn(x-s.turnX, y-s.turnY)
		s.turnX, s.turnY = x, y
	}
	if !s.drawing {
		s.drawing = true
		go func() {
			defer crash.Recover()
			s.drawTurned(p)
		}()
	}
	return true
}

// drawTurned draws p until the picture is the one of its last view: while the
// mouse moves, views come faster than pictures.
func (s *Screen) drawTurned(p *shownPlot) {
	for {
		s.plotMu.Lock()
		view, smooth := p.view, 1
		if s.turning != p {
			smooth = plotSmooth
		}
		s.plotMu.Unlock()
		data := p.plot.png(view, smooth)
		key := fmt.Sprintf("i=%d", p.number)
		s.replaceImage(key, []byte(kittyImage(data, "U=1,"+key+",", p.cols, p.rows)))
		s.plotMu.Lock()
		if view == p.view && (s.turning == p || smooth == plotSmooth) {
			s.drawing = false
			s.plotMu.Unlock()
			return
		}
		s.plotMu.Unlock()
	}
}

// ranges is how far the plot goes along each axis, as words of its caption.
func (p *plot) ranges() string {
	var b strings.Builder
	for _, axis := range []struct {
		name   string
		lo, hi float64
	}{{"x", p.lo.x, p.hi.x}, {"y", p.lo.y, p.hi.y}, {"z", p.lo.z, p.hi.z}} {
		_, _ = fmt.Fprintf(&b, " · %s %.6g to %.6g", axis.name, axis.lo, axis.hi)
	}
	return b.String()
}

// caption is the title of a plot, or its formulas, and what its axes are: the picture has room
// for their letters only.
func (p *plot) caption() string {
	said := cmp.Or(p.title, strings.Join(p.formulas, ", "))
	if len(p.axes) > 0 {
		said += " · " + strings.Join(p.axes, ", ")
	}
	return said
}

// halfBlocks draws img with two pixels in each cell, for a terminal that shows
// no pictures.
func halfBlocks(img *image.RGBA, cols int) []string {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	small := downscale(img, cols, max(2, cols*h/w)&^1)
	color := func(x, y int, code string) string {
		c := small.RGBAAt(x, y)
		if c.A < 90 {
			return ""
		}
		scale := func(v uint8) string { return strconv.Itoa(min(255, int(v)*255/int(c.A))) }
		return code + ";2;" + scale(c.R) + ";" + scale(c.G) + ";" + scale(c.B)
	}
	var out []string
	for y := 0; y < small.Bounds().Dy(); y += 2 {
		var b strings.Builder
		for x := range cols {
			top, bottom := color(x, y, "38"), color(x, y+1, "48")
			switch {
			case top == "" && bottom == "":
				b.WriteString(" ")
			case top == "":
				b.WriteString("\x1b[" + color(x, y+1, "38") + "m▄" + sgrReset)
			case bottom == "":
				b.WriteString("\x1b[" + top + "m▀" + sgrReset)
			default:
				b.WriteString("\x1b[" + top + ";" + bottom + "m▀" + sgrReset)
			}
		}
		if row := strings.TrimRight(b.String(), " "); row != "" || len(out) > 0 {
			out = append(out, row)
		}
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}
