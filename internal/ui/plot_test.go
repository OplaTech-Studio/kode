package ui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFormula(t *testing.T) {
	env := map[string]float64{"x": 3, "y": 2, "r2": 5}
	tests := map[string]float64{
		"1 + 2*3":            7,
		"-x^2":               -9,
		"2^3^2":              512,
		"2^-1":               0.5,
		"10 / 4 / 5":         0.5,
		"10 - 4 - 5":         1,
		"2x(y + 1)":          18,
		"x²·y − 1":           17,
		"sin(pi/2) + cos(0)": 2,
		"max(x, y) * r2":     15,
		"x**2 + 1e-3*0":      9,
		"3e0 + 2e":           3 + 2*math.E,
		"atan2(0, 1)":        0,
		"sign(-4)abs(-4)":    -4,
		".5x":                1.5,
	}
	known := func(s string) bool { _, ok := env[s]; return ok }
	for text, want := range tests {
		f, err := parseFormula(text, known)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		if got := f(env); math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v, want %v", text, got, want)
		}
	}
	for _, text := range []string{"", "1 +", "(x", "q", "sin x", "sin(x, y)", "max(x)", "x y)", "1..2", "$", "nope(x)", strings.Repeat("(", 5000), strings.Repeat("-", 5000)} {
		if _, err := parseFormula(text, known); err == nil {
			t.Errorf("%.20q was taken for a formula", text)
		}
	}
}

const wavePlot = "```plot3d\nx = -3..3\ny = -3..3\nz = sin(x) * cos(y)\n```\n"

func TestParsePlot(t *testing.T) {
	good := map[string]struct {
		src                   string
		grids, curves, points int
		caption               string
	}{
		"surface":      {"x = -1..1\ny = 0..pi\nz(x, y) = x*y", 1, 0, 0, "z = x*y"},
		"two surfaces": {"x = -1..1\ny = -1..1\nz = x\nz = -x", 2, 0, 0, "z = x, z = -x"},
		"shape":        {"u = 0..2pi\nv = 0..pi\nx = sin(v)cos(u)\ny = sin(v)sin(u)\nz = cos(v)", 1, 0, 0, "x = sin(v)cos(u), y = sin(v)sin(u), z = cos(v)"},
		"its axes":     {"title: Loss at b = 3, zlabel: loss\nx = -1..1\ny = -1..1\nz = x*y\nxLabel: weight\nylabel:", 1, 0, 0, "Loss at b = 3 · z: loss, x: weight"},
		"curve":        {"title: A spring\nt = 0..6pi\nx = cos(t)\ny = sin(t)\nz = t", 0, 1, 0, "A spring"},
		"points":       {"# measured\n1 2 3\n(4, 5, 6)\n7;8;9", 0, 0, 3, ""},
		"on one line":  {"u = 0..3.14, v = 0..6.28\nx = sin(u)*cos(v), y = max(u, v); z = cos(u)", 1, 0, 0, "x = sin(u)*cos(v), y = max(u, v), z = cos(u)"},
		"helper":       {"x = -8..8\ny = -8..8\nr = hypot(x, y)\nz = sin(r)/r", 1, 0, 0, "z = sin(r)/r"},
	}
	for name, tt := range good {
		p, err := parsePlot(strings.Split(tt.src, "\n"))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(p.grids) != tt.grids || len(p.curves) != tt.curves || len(p.points) != tt.points || p.caption() != tt.caption {
			t.Errorf("%s: %d surfaces, %d curves, %d points, caption %q", name, len(p.grids), len(p.curves), len(p.points), p.caption())
		}
	}
	for _, src := range []string{
		"", "hello", "1 2", "1 2 x", "z = x", "x = 1..0\ny = 0..1\nz = x", "x = 0..1\ny = 0..1", "x = 0..q\nz = x",
		"a = 0..1\nb = 0..1\nc = 0..1\nz = a", "x = 0..1\ny = 0..1\nz = ln(-1)", "x = 0..1/0\nz = x", "1 2 NaN",
	} {
		if _, err := parsePlot(strings.Split(src, "\n")); err == nil {
			t.Errorf("%q was taken for a plot", src)
		}
	}
}

// A pole does not flatten the rest of a surface, and a sphere is as high as wide.
func TestPlotBox(t *testing.T) {
	pole, err := parsePlot([]string{"x = -2..2", "y = -2..2", "z = 1/(x*y)"})
	if err != nil || pole.hi.z > 100 {
		t.Errorf("z goes up to %v (%v)", pole.hi.z, err)
	}
	ball, err := parsePlot([]string{"u = 0..2pi", "v = 0..pi", "x = sin(v)cos(u)", "y = sin(v)sin(u)", "z = cos(v)"})
	if err != nil || math.Abs(ball.size.x-ball.size.z) > 0.01 {
		t.Errorf("the ball is %v (%v)", ball.size, err)
	}
}

func TestTicksAreRound(t *testing.T) {
	for _, tt := range []struct {
		lo, hi float64
		want   string
	}{{-3, 3, "-2 0 2"}, {0, 1, "0.0 0.2 0.4 0.6 0.8 1.0"}, {0, 250000, "0 5e4 1e5 1.5e5 2e5 2.5e5"}, {5, 5.02, "5.000 5.005 5.010 5.015 5.020"}} {
		all := ticks(tt.lo, tt.hi)
		var got []string
		for _, v := range all {
			got = append(got, tickText(v, all))
		}
		if s := strings.Join(got, " "); s != tt.want {
			t.Errorf("%v to %v: %s, want %s", tt.lo, tt.hi, s, tt.want)
		}
	}
}

// What cannot be drawn is shown as it was written.
func TestPlotBlocksThatStayText(t *testing.T) {
	show := func(src string, noColor bool) string {
		var b bytes.Buffer
		m := newMarkdownStream(&b, NewStyles(noColor), func() int { return 80 }, nil, nil)
		if err := m.Write(src); err != nil {
			t.Fatal(err)
		}
		if err := m.Flush(); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if got := show(wavePlot, true); !strings.Contains(got, "z = sin(x) * cos(y)") || strings.Contains(got, "▀") {
		t.Errorf("without colors: %q", got)
	}
	if got := show("```plot3d\nz = what(x)\n```\n", false); !strings.Contains(stripSGR(got), "z = what(x)") || strings.Contains(got, "▀") {
		t.Errorf("no formula: %q", got)
	}
	got := show(wavePlot+"\nAfter.\n", false)
	rows := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if strings.Count(got, "▀") < 200 || !strings.Contains(got, "After.") || strings.TrimSpace(stripSGR(rows[1])) == "" {
		t.Errorf("no picture of characters: %d rows\n%s", len(rows), got)
	}
	for _, row := range rows {
		if w := visibleWidth(row); w > 79 {
			t.Errorf("a row is %d wide", w)
		}
	}
}

func TestADragTurnsAPlot(t *testing.T) {
	t.Parallel()
	_, resolve := imageWorkspace(t)
	r := newFullscreenRig(t, 90, 44)
	out := NewRenderer(r.scr, NewStyles(true))
	out.SetInteractive(func() int { return 90 })
	out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: true})
	out.SetFullscreen(true)
	streamImages(out, wavePlot+"\nAfter.\n", 0)
	rows := r.waitScreen(t, "the plot", shows("After."))
	if !strings.Contains(strings.Join(rows, "\n"), "z = sin(x) * cos(y) · drag to turn it") {
		t.Error("the plot has no caption, or does not say that it turns")
	}
	x, y := 0, 0
	for i, row := range rows {
		if at := strings.Index(row, imageCell); at >= 0 {
			x, y = 12, i+6
			break
		}
	}
	sent := regexp.MustCompile(`(?s)\x1b_Ga=T,U=1,(i=\d+),[^;]*;.*?m=0;[^\x1b]*`)
	all := func() [][]string { return sent.FindAllStringSubmatch(r.buf.String(), -1) }
	if len(all()) != 1 || y == 0 {
		t.Fatalf("sent %d pictures, cells at row %d", len(all()), y)
	}
	r.scr.mouse(mouseEvent{press: true, x: x, y: y})
	r.scr.mouse(mouseEvent{drag: true, x: x + 9, y: y + 2})
	r.scr.mouse(mouseEvent{release: true, x: x + 9, y: y + 2})
	idle := func() bool {
		r.scr.plotMu.Lock()
		defer r.scr.plotMu.Unlock()
		return !r.scr.drawing && r.scr.turning == nil
	}
	for end := time.Now().Add(20 * time.Second); !idle(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the turned plot was not drawn")
		}
	}
	got := all()
	last := got[len(got)-1]
	if len(got) < 2 || last[1] != got[0][1] || last[0] == got[0][0] {
		t.Fatalf("sent %d pictures, the last one as %s, the first as %s", len(got), last[1], got[0][1])
	}
	var data []byte
	for _, chunk := range regexp.MustCompile(`\x1b_G[^;]*;([^\x1b]*)`).FindAllStringSubmatch(last[0], -1) {
		b, err := base64.StdEncoding.DecodeString(chunk[1])
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	if im, err := png.Decode(bytes.NewReader(data)); err != nil || im.Bounds().Dx() != plotWidthPx {
		t.Errorf("the last picture: %v", err)
	}
	r.scr.mu.Lock()
	selected := r.scr.sel.shown || r.scr.sel.held
	r.scr.mu.Unlock()
	if selected {
		t.Error("the drag selected text")
	}
	// It still turns when much was said after it and the user has scrolled back.
	writeLines(r.scr, 1, 3000)
	r.scr.scrollToTop()
	before := len(all())
	r.scr.mouse(mouseEvent{press: true, x: x, y: y})
	r.scr.mouse(mouseEvent{drag: true, x: x + 3, y: y})
	r.scr.mouse(mouseEvent{release: true, x: x + 3, y: y})
	for end := time.Now().Add(20 * time.Second); len(all()) == before || !idle(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("an old plot does not turn any more")
		}
	}
	got = all()
	// Printed again, as after /rewind, it stays as it was turned. A second one like it is
	// another plot, which nobody has turned.
	n := len(got)
	r.scr.ClearConversation()
	streamImages(out, wavePlot, 0)
	if again := all(); len(again) != n {
		t.Errorf("sent again: %d, before %d", len(again), n)
	}
	streamImages(out, wavePlot, 0)
	if again := all(); len(again) != n+1 || again[n][1] == again[0][1] {
		t.Errorf("the second one: %d pictures, before %d", len(again), n)
	}
}

// A block may hold several shapes, and a way in one line.
func TestShapesOfTheirOwnParameters(t *testing.T) {
	p, err := parsePlot(strings.Split("t = 0..18.85\nx = 2*cos(t)\ny = 2*sin(t)\nz = 0.3*t\n\nu = 0..6.283\nv = 0..3.1416\nx = sin(v)*cos(u)\ny = sin(v)*sin(u)\nz = cos(v)", "\n"))
	if err != nil || len(p.curves) != 1 || len(p.grids) != 1 {
		t.Fatalf("a spiral and a ball: %v, %+v", err, p)
	}
	for _, src := range []string{"t = 0..6\nr(t) = (cos(t), sin(t), t)", "u = 0..5, v = 0..10\nu*sin(v), u*cos(v), 0.3*(v + u)"} {
		if p, err := parsePlot(strings.Split(src, "\n")); err != nil || len(p.curves)+len(p.grids) != 1 {
			t.Errorf("%s: %v", src, err)
		}
	}
	p, err = parsePlot([]string{"x = -2..2", "y = -2..2", "z = x^2 - y^2", "path", "-2, -2 -> -0.5, -1.8 → 0.8, -1.4", "1, 1"})
	if err != nil || len(p.paths) != 1 || len(p.paths[0]) != 4 || math.Abs(p.paths[0][2].z+1.32) > 1e-9 {
		t.Fatalf("a way in one line: %v, %+v", err, p)
	}
}

func TestPathLiesOnTheSurface(t *testing.T) {
	p, err := parsePlot(strings.Split("x = -3..3\ny = -3..3\nz = x^2 + 3y^2\n1, 1, 9\npath\n2, 1\n1, 0\n0 0", "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.points) != 1 || len(p.paths) != 1 || !slices.Equal(p.paths[0], []vec3{{2, 1, 7}, {1, 0, 1}, {0, 0, 0}}) {
		t.Fatalf("points %v, paths %v", p.points, p.paths)
	}
	red := 0
	img := p.draw(plotFront, 300, 200, 1)
	for y := range 200 {
		for x := range 300 {
			if img.RGBAAt(x, y) == pathColor {
				red++
			}
		}
	}
	if red < 40 {
		t.Errorf("only %d dots of the path can be seen", red)
	}
}

func TestVectorsAndGroupsInSpace(t *testing.T) {
	src := "cat: 1, 1, 2\ncat: 1.2, 0.8, 2.2\ndog: 3, 2, 0.5\nking: 0,0,0 -> 2, 1, 1\nqueen: -> 1, 2.5, 1.5"
	p, err := parsePlot(strings.Split(src, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.points) != 3 || !slices.Equal(p.groups(), []string{"cat", "dog"}) || len(p.arrows) != 2 || p.arrows[1].to != (vec3{1, 2.5, 1.5}) {
		t.Fatalf("points %v of %v, arrows %v", p.points, p.of, p.arrows)
	}
	seen := map[int]bool{}
	img := p.draw(plotFront, 300, 200, 1)
	for y := range 200 {
		for x := range 300 {
			seen[slices.Index(chartColors[:], img.RGBAAt(x, y))] = true
		}
	}
	for i := range 4 {
		if !seen[i] {
			t.Errorf("color %d is not in the picture", i)
		}
	}
	if got := showBlock(t, "plot3d", src, false, 90); !strings.Contains(got, "● cat   ● dog   → king   → queen") {
		t.Errorf("the names are missing:\n%s", got)
	}
	if _, err := parsePlot([]string{"0, 0 -> 1, 1"}); err == nil {
		t.Error("a vector in a plane was taken for one in space")
	}
}

// The ways in which a model writes the functions of a course.
func TestFormulasAsTheyAreWritten(t *testing.T) {
	env := map[string]float64{"x": 0.5, "y": 3}
	for text, want := range map[string]float64{
		"x - x^3/3! + x^5/5!": 0.479427, "np.exp(-x)": math.Exp(-0.5), "math.sin(x)^2": 0.229849, "sin^2(x)": 0.229849,
		"exp(-x²/2)/√(2π)": 0.352065, "√y": math.Sqrt(3), "2πx": math.Pi, "xy": 1.5, "log_2(8)": 3, "arctan(1)": math.Pi / 4,
		"sigmoid(0)": 0.5, "relu(-2)": 0, "softplus(0)": math.Ln2, "step(x)": 1, "clip(y, 0, 1)": 1, "max(x, y, 2)": 3,
		"x > 0 ? x : 0": 0.5, "x if x > 1 else y": 3, "(x > 0) * y": 3, "(x >= 0.5) + (x == 1)": 1, "0 < x < 1": 1, "1 < x < 2": 0,
		"0.5x² if |x": math.NaN(), "where(x < 1, 7, 8)": 7, "if(x < 1, 7, 8)": 7, "x ≤ 0 ? 0 : x < 1 ? x : 1": 0.5, "3!": 6, "x != 2": 1,
	} {
		f, err := parseFormula(text, func(n string) bool { _, ok := env[n]; return ok })
		switch {
		case math.IsNaN(want):
			if err == nil {
				t.Errorf("%s was understood", text)
			}
		case err != nil:
			t.Errorf("%s: %v", text, err)
		case math.Abs(f(env)-want) > 1e-5:
			t.Errorf("%s = %v, want %v", text, f(env), want)
		}
	}
	for _, text := range []string{"", "x if", "x if x", "x ?", "x ? 1", "max(x", "clip(1, 2)", "sin()", "sin x", "x <", "!", "√", "foo", "sin^(x)"} {
		if _, err := parseFormula(text, func(n string) bool { return n == "x" }); err == nil {
			t.Errorf("%q was understood", text)
		}
	}
}

// Nothing of the picture is cut off, from wherever the plot is seen, and it is as large
// as the picture lets it be.
func TestThePlotFillsItsPictureFromEverySide(t *testing.T) {
	t.Parallel()
	p, err := parsePlot([]string{"z = 1000*(x^2 + y^2)", "x = -3..3", "y = -3..3"})
	if err != nil {
		t.Fatal(err)
	}
	const w, h = 300, 210
	for yaw := 0.0; yaw < 2*math.Pi; yaw += 0.3 {
		for _, pitch := range []float64{-1.5, -0.8, -0.1, 0, 0.1, 0.5, 1.2, 1.5} {
			img := p.draw(plotView{yaw: yaw, pitch: pitch}, w, h, 1)
			drawn := image.Rectangle{Min: image.Pt(w, h)}
			for y := range h {
				for x := range w {
					if img.RGBAAt(x, y).A > 0 {
						drawn = drawn.Union(image.Rect(x, y, x+1, y+1))
					}
				}
			}
			if drawn.Min.X <= 0 || drawn.Min.Y <= 0 || drawn.Max.X >= w || drawn.Max.Y >= h {
				t.Errorf("yaw %.1f, pitch %.1f: the picture is cut off at %v", yaw, pitch, drawn)
			}
			if drawn.Dx() < w*3/5 && drawn.Dy() < h*3/5 {
				t.Errorf("yaw %.1f, pitch %.1f: only %v of the picture is used", yaw, pitch, drawn)
			}
		}
	}
}

// The first number of one axis does not go where that of another one is.
func TestANumberTakesItsPlace(t *testing.T) {
	t.Parallel()
	c := &plotCanvas{img: image.NewRGBA(image.Rect(0, 0, 200, 200)), pen: 1}
	c.text(spot{x: 100, y: 100}, "0.0")
	for at, free := range map[spot]bool{{x: 100, y: 100}: false, {x: 125, y: 104}: false, {x: 100, y: 125}: true, {x: 160, y: 100}: true} {
		if got := c.isFree(at, "0.0"); got != free {
			t.Errorf("at %v: free %v, want %v", at, got, free)
		}
	}
}

// Without pictures the axes have no numbers that one could read, so the caption has them.
func TestAPlotOfHalfBlocksSaysItsRanges(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	m := newMarkdownStream(&b, NewStyles(false), func() int { return 80 }, nil, nil)
	if err := errors.Join(m.Write("```plot3d\nx = 1990..2025\ny = 0..1\nz = 2*x + y\n```\n"), m.Flush()); err != nil {
		t.Fatal(err)
	}
	got := stripSGR(b.String())
	if want := "z = 2*x + y · x 1990 to 2025 · y 0 to 1 · z 3980 to 4051"; !strings.Contains(got, want) {
		t.Errorf("no %q in\n%s", want, got)
	}
}

// The limit on the work is for the picture: parts that are each allowed do not add up to a
// pause. The slope of a function of its own costs as much as the values that it takes.
func TestAPictureHasOneBudget(t *testing.T) {
	t.Parallel()
	heavy := strings.TrimSuffix(strings.Repeat("sin(x*y) + ", 120), " + ")
	part := "z = " + heavy + "\nx = -1..1\ny = -1..1"
	lines := func(parts int) []string {
		return strings.Split(strings.TrimSuffix(strings.Repeat(part+"\n\n", parts), "\n\n"), "\n")
	}
	one, err := parsePlot(lines(1))
	if err != nil {
		t.Fatal(err)
	}
	fits := maxPlotSteps / one.spent
	if fits < 2 || fits > 20 {
		t.Fatalf("one part takes %d steps, so this shows nothing", one.spent)
	}
	if _, err := parsePlot(lines(fits)); err != nil {
		t.Errorf("%d parts, which are within the limit: %v", fits, err)
	}
	if _, err := parsePlot(lines(fits + 1)); err == nil {
		t.Errorf("%d parts are drawn, over the limit", fits+1)
	}

	work := func(formula string) int {
		n, err := compile([]plotDef{{name: "y", text: formula}}, []plotRange{{name: "x", from: 0, to: 1}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if plain, slope, second := work("sin(x)"), work("sin'(x)"), work("sin''(x)"); slope != plain+1 || second != plain+3 {
		t.Errorf("sin takes %d steps, its slope %d and the slope of that %d", plain, slope, second)
	}
}

func TestAChartHasOneBudget(t *testing.T) {
	t.Parallel()
	circle := "x^2 + y^2 = 4" + strings.Repeat(" + sin(1)", 20)
	var curves []string
	for i := range 8 {
		curves = append(curves, fmt.Sprintf("f%d = %d", i, i)+strings.Repeat(" + sin(x)", 200))
	}
	spent := func(lines ...string) int {
		c, err := parseChart(append(lines, "x = -5..5", "y = -5..5"))
		if err != nil {
			return 0
		}
		return c.spent
	}
	one, line := spent(circle), spent(curves...)
	fits := maxPlotSteps / max(1, one)
	if one == 0 || line == 0 || fits*one+line <= maxPlotSteps {
		t.Fatalf("a circle takes %d steps and the lines %d, so this shows nothing", one, line)
	}
	circles := slices.Repeat([]string{circle}, fits)
	if got := spent(circles...); got != fits*one {
		t.Errorf("%d circles take %d steps, want %d", fits, got, fits*one)
	}
	if got := spent(append(circles, curves...)...); got != 0 {
		t.Errorf("the lines are drawn beside them, with %d steps in all", got)
	}
}
