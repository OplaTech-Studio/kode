package ui

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func showChart(t *testing.T, src string, noColor bool, width int) string {
	t.Helper()
	return showBlock(t, "chart", src, noColor, width)
}

// showBlock is what an answer shows of a code block.
func showBlock(t *testing.T, lang, src string, noColor bool, width int) string {
	t.Helper()
	return showText(t, "```"+lang+"\n"+src+"\n```\n", noColor, width)
}

func showText(t *testing.T, src string, noColor bool, width int) string {
	t.Helper()
	var b bytes.Buffer
	m := newMarkdownStream(&b, NewStyles(noColor), func() int { return width }, nil, nil)
	if err := m.Write(src); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	return stripSGR(b.String())
}

func TestCharts(t *testing.T) {
	for _, tt := range []struct {
		name, src string
		noColor   bool
		width     int
		want      []string
		not       string
	}{
		{"columns", "title: Tokens\nseries: in, out\nMon: 12, 3\nTue: 18, 5\nWed: -, 2", false, 80, []string{"⏺ Tokens", "20 ┤", " 0 ┤", "Mon", "Wed", "█ in   █ out"}, "```"},
		{"without colors the series differ", "series: in, out\nMon: 12, 3\nTue: 18, 5", true, 80, []string{"█ in   ▓ out", "▓"}, "▃"},
		{"long names lie on their side", "Repair the login of the shop: $4.12\nWrite the tests: $2.5\nNothing: 0", false, 60, []string{"Repair the login of the shop █", "█ 4.12", "             Write the tests █", "Nothing  0"}, "┤"},
		{"many rows are bars when asked", "type: bar\n" + strings.Repeat("a: 1\n", 60), false, 60, []string{"a █"}, "┤"},
		{"a line", "type: line\n00h: 12\n12h: 31\n24h: 13", false, 60, []string{"┤", "00h", "12h", "24h", "⠉"}, "█"},
		{"formulas", "x = 0..10\ny = sin(x)\ny = x^2/50", false, 70, []string{" 1 ┤", "-1 ┤", "█ y = sin(x)   █ y = x^2/50"}, "```"},
		{"below zero there are no bars", "a: -3\nb: 4\nc: 1", false, 60, []string{"-4 ┤", "4 ┤"}, "█"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := showChart(t, tt.src, tt.noColor, tt.width)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q is missing in\n%s", w, got)
				}
			}
			if strings.Contains(got, tt.not) {
				t.Errorf("%q is in\n%s", tt.not, got)
			}
			for _, row := range strings.Split(got, "\n") {
				if w := visibleWidth(row); w >= tt.width {
					t.Errorf("a row is %d wide: %q", w, row)
				}
			}
		})
	}
}

func TestChartsThatStayText(t *testing.T) {
	for _, src := range []string{"hello", "a: b", "a: 1\nb: 1, 2", "title: x", "x = 0..1", "x = 0..1\ny = q", "x = 0..1\ny = x\na: 1", "a: 1,2,3,4,5,6,7"} {
		if got := showChart(t, src, false, 60); !strings.Contains(got, strings.Split(src, "\n")[0]) || strings.Contains(got, "┤") {
			t.Errorf("%q became\n%s", src, got)
		}
	}
}

// Where the terminal shows pictures in cells the lines are one, between the text of the axes.
func TestALineChartIsAPictureInFullscreen(t *testing.T) {
	t.Parallel()
	_, resolve := imageWorkspace(t)
	r := newFullscreenRig(t, 70, 24)
	out := NewRenderer(r.scr, NewStyles(true))
	out.SetInteractive(func() int { return 70 })
	out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: true})
	out.SetFullscreen(true)
	streamImages(out, "```chart\ntype: line\nMon: 1\nTue: 3\nWed: 2\n```\n\nAfter.\n", 0)
	rows := r.waitScreen(t, "the chart", shows("After."))
	cells := 0
	for _, row := range rows {
		if strings.Contains(row, "│"+imageCell) || strings.Contains(row, "┤"+imageCell) {
			cells++
		}
	}
	if cells != chartHeight || !strings.Contains(strings.Join(rows, "\n"), "Tue") {
		t.Errorf("%d rows of the picture stand at the axis", cells)
	}
}

func TestChartsOfDataAndFunctions(t *testing.T) {
	show := func(src string) string { return stripSGR(showChart(t, src, false, 90)) }
	for name, tt := range map[string]struct {
		src  string
		want []string
	}{
		"matrix":                {"type: heatmap\ntitle: Attention\nseries: a, b\na: 0.9, 0.1\nb: 0.25, 0.75", []string{"Attention", "a     b", "a  0.90  0.10", "b  0.25  0.75", "0.1 ", " 0.9"}},
		"points and their line": {"type: scatter\nx = 0..5\ny = 2x + 1\nA: 1, 3.2\nB: 4, 8.8", []string{"●", "● A   ● B", "y = 2x + 1", "10 ┤"}},
		"keys in one line, a value for each series": {"type: scatter, title: Điểm: giờ học, series: dữ liệu, dự đoán\n1: 2, 2.8\n2: 4, 3.4", []string{"Điểm: giờ học\n", "● dữ liệu   ● dự đoán"}},
		"many points in a row":                      {"type: scatter\nA: 1, 1, 2, 3\nB: (3, 2), (4, 0)", []string{"● A   ● B", "3 ┤", "0 ┤"}},
		"the ends of both axes":                     {"type: scatter\nx = 0..7\ny = 40..80\ny = 4.9x + 46.4\n1, 52\n6, 75", []string{"●", "80 ┤", "40 ┤", "y = 4.9x + 46.4"}},
		"points alone":                              {"type: scatter\n1, 1\n2, 3\n(3, 2)", []string{"●", "3 ┤", "\n                                    x\n"}},
		"histogram":                                 {"type: histogram\nseries: marks\n5, 6, 6, 7, 7, 7, 8, 8, 9", []string{"3 ┤", "5", "9"}},
		"map":                                       {"x = -3..3\ny = -2..2\nz = x^2 + y^2\npath\n2, 1\n1, 0.5\n0, 0", []string{"z = x^2 + y^2", "▀", "-2 ┤", "13"}},
	} {
		got := show(tt.src)
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: %q is missing in\n%s", name, want, got)
			}
		}
	}
	for _, src := range []string{"type: scatter\n1, 2, 3", "type: scatter", "type: histogram\n1", "type: histogram\na, b", "x = 0..1\ny = 0..1", "type: heatmap\na: x", "type: heatmap"} {
		if got := show(src); !strings.Contains(got, strings.Split(src, "\n")[0]) {
			t.Errorf("%q is not shown as it was written:\n%s", src, got)
		}
	}
}

func TestHistogramCountsEachValueOnce(t *testing.T) {
	c := &chart{}
	values := []float64{0, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1}
	if err := c.histogram(values); err != nil {
		t.Fatal(err)
	}
	sum := 0.0
	for _, n := range c.values[0] {
		sum += n
	}
	if int(sum) != len(values) || len(c.labels) != len(c.values[0]) {
		t.Errorf("%v values in %v at %v", sum, c.values[0], c.labels)
	}
}

func TestVectorsAndNamesOfAxes(t *testing.T) {
	got := showChart(t, "type: scatter\nx: weight\ny: height\nv1 (n = 3): 0, 0 -> 1, 1\nv2: -> 1, -1\nu: 1,0 → 2, 1", true, 90)
	for _, want := range []string{"→ v1 (n = 3)   → v2   → u", "⏺ height\n", "      weight\n", " 1 ┤", "-1 ┤"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing in\n%s", want, got)
		}
	}
	got = showChart(t, "type: line\nx: Epoch\nseries: lr = 0.1, lr = 1\n1: 2, 3\n2: 1, 4", true, 60)
	if !strings.Contains(got, "Epoch") || !strings.Contains(got, "4 ┤") {
		t.Errorf("a line chart with a named axis:\n%s", got)
	}
	got = showChart(t, "type: heatmap\nseries: a, b\nlr = 0.1: 1, 2\nx: 3, 4", true, 60)
	if !strings.Contains(got, "lr = 0.1  1  2") || !strings.Contains(got, "x  3  4") {
		t.Errorf("labels with a sign, and one that is x:\n%s", got)
	}
	// A step to the right is as long as one up, so a right angle stays one.
	c, err := parseChart([]string{"type: scatter", "0, 0 -> 3, 1", "0, 0 -> -1, 3"})
	if err != nil {
		t.Fatal(err)
	}
	w, h := float64(planeCols*chartCellW), float64(planeRows*chartCellH)
	a, b := c.placed(planePoint{x: 3, y: 1}, w, h), c.placed(planePoint{x: -1, y: 3}, w, h)
	o := c.placed(planePoint{}, w, h)
	if dot := (a.x-o.x)*(b.x-o.x) + (a.y-o.y)*(b.y-o.y); math.Abs(dot) > 1 {
		t.Errorf("the angle is not right: %v", dot)
	}
	for _, src := range []string{"type: scatter\n0, 0 -> 1", "type: scatter\n1, 2, 3 -> 1, 2, 3", "type: scatter\na -> b"} {
		if got := showChart(t, src, true, 60); !strings.Contains(got, "type: scatter") {
			t.Errorf("%q is not shown as it was written:\n%s", src, got)
		}
	}
}

// What a chart does not say of its axes and colors kode adds, where it is certain.
func TestAChartExplainsItself(t *testing.T) {
	const bars = "1: 12\n2: 18\n"
	for name, tt := range map[string]struct {
		src  string
		want string // the name of y, that of x, and the legend
	}{
		"both are given":              {"type: line\nxlabel: Epoch\nylabel: Loss\nseries: train, val\n1: 3, 4\n2: 1, 2", "Loss|Epoch|train, val"},
		"both in one line":            {"type: line, title: lr, m = 5, xlabel: Epoch, ylabel: Loss, n = 2\n" + bars, "Loss, n = 2|Epoch|"},
		"bars without names":          {bars, "||"},
		"bars of one series":          {"series: visits\n" + bars, "visits||"},
		"the head of a table":         {"day, visits, sales\nMon: 1, 2\nTue: 2, 1", "|day|visits, sales"},
		"series that are its rows":    {"series: cats, dogs\ncats: 3\ndogs: 5", "||"},
		"a name for the labels too":   {"type: line\nseries: Epoch, train, val\n1: 3, 4\n2: 1, 2", "|Epoch|train, val"},
		"a comma at the end":          {"series: a, b,\nMon: 1, 2", "||a, b"},
		"two values without names":    {"Mon: 1, 2\nTue: 2, 1", "||value 1, value 2"},
		"fewer names than values":     {"series: a\nMon: 1, 2\nTue: 2, 1", "||value 1, value 2"},
		"one function":                {"x = 0..3\nloss = x^2", "loss|x|loss = x^2"},
		"another variable":            {"p = 0..1\nH = -p*ln(p)", "H|p|H = -p*ln(p)"},
		"two functions":               {"x = 0..3\na = x\nb = 2x", "|x|a = x, b = 2x"},
		"two that are called y":       {"x = 0..3\ny = x\ny = 2x", "y|x|y = x, y = 2x"},
		"a name for what has none":    {"x = 0..3\nylabel: Mark\na = x\nb = 2x", "Mark|x|a = x, b = 2x"},
		"points":                      {"type: scatter\n1, 2\n2, 3", "y|x|"},
		"points and a function":       {"type: scatter\n1, 2\n2, 3\nx = 0..3\nfit = x + 1", "y|x|points, fit = x + 1"},
		"points beside those of a":    {"type: scatter\n1, 2\na: 2, 3", "y|x|points, a"},
		"a curve of a parameter":      {"t = 0..6\nx = cos(t)\ny = sin(t)", "y|x|x = cos(t), y = sin(t)"},
		"a map over other names":      {"w = -3..3\nb = -2..2\nz = w^2 + b^2", "b|w|"},
		"a histogram":                 {"type: histogram\nseries: marks\n5, 6, 7", "count|marks|"},
		"a matrix whose corner talks": {"type: heatmap\nactual, cat, dog\ncat: 9, 1\ndog: 2, 8", "actual||"},
	} {
		c, err := parseChart(strings.Split(tt.src, "\n"))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var legend []string
		for _, l := range c.legendNames() {
			legend = append(legend, l.name)
		}
		if got := c.yName + "|" + c.xName + "|" + strings.Join(legend, ", "); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

// Models write 1,200 for a number of a thousand and more, which was two numbers: the chart of one series
// became one of two, or none.
func TestThousandsInAChart(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{
		"2023: 1,200\n2024: 2,500,000":                  "[[1200 2.5e+06]]",
		"May: -12\nJune: 1,200\nJuly: 300":              "[[-12 1200 300]]",
		"series: in, out\nMon: 1,200, 3,400\nTue: 5, 6": "[[1200 5] [3400 6]]",
		"Month, Sales\nMay: $1,200\nJune: $900":         "[[1200 900]]",
		"series: in, out\nMon: 1,200\nTue: 3,400":       "[[1 3] [200 400]]",
		"series: a, b, c\nMon: 1,200,300\nTue: 4,5,6":   "[[1 4] [200 5] [300 6]]",
		"Mon: 12, 300\nTue: 18, 500":                    "[[12 18] [300 500]]",
		"type: heatmap\na: 50,300\nb: 5,440":            "[[50 5] [300 440]]",
	} {
		c, err := parseChart(strings.Split(src, "\n"))
		if err != nil {
			t.Errorf("%q: %v", src, err)
			continue
		}
		if got := fmt.Sprint(c.values); got != want {
			t.Errorf("%q: %s, want %s", src, got, want)
		}
	}
}

// A label can be a sign that shows nothing by itself: it is drawn as its escape, and has the
// room for that.
func TestALabelThatShowsNothingHasRoom(t *testing.T) {
	const label = "\u3000\ufe0f" // the selector is no escape yet behind the space, which goes
	for name, src := range map[string]string{
		"bars":       strings.Repeat("a: 1\n", 17) + label + ": 2",
		"lying bars": strings.Repeat(label+": 2\n", 24),
		"a matrix":   "type: heatmap\nseries: a, b\n" + label + ": 1, 2",
	} {
		for _, width := range []int{24, 80} {
			if got := showChart(t, TermSafe(src), true, width); !strings.Contains(got, `\ufe0f`) {
				t.Errorf("%s in %d columns:\n%s", name, width, got)
			}
		}
	}
}

// The names of the axes take rows of their own: the plot is as wide as without them, and no row
// leaves the terminal.
func TestNamesOfAxesDoNotPushThePlotOut(t *testing.T) {
	const long = "a name that is far longer than a narrow terminal has columns to show it in one row"
	for name, src := range map[string]string{
		"bars":          "Mon: 1\nTue: 2",
		"lying bars":    "the first of the long labels: 1\nthe second of the long labels: 2",
		"lines":         "type: line\n1: 1\n2: 2",
		"a function":    "x = 0..1\ny = x",
		"a map":         "x = 0..1\ny = 0..1\nz = x*y",
		"a matrix":      "type: heatmap\nseries: a, b\na: 1, 2\nb: 3, 4",
		"a tiny matrix": "type: heatmap\na: 1\nb: 3",
	} {
		for _, width := range []int{24, 40, 80} {
			rows := func(src string) (widest, count int) {
				all := strings.Split(strings.TrimRight(showChart(t, src, true, width), "\n"), "\n")
				for _, row := range all {
					widest = max(widest, visibleWidth(strings.TrimRight(row, " ")))
				}
				return widest, len(all)
			}
			_, before := rows(src)
			widest, after := rows("xlabel: " + long + "\nylabel: " + long + "\n" + src)
			if widest >= width || after > before+2 {
				t.Errorf("%s in %d columns: %d wide, %d rows in place of %d", name, width, widest, after, before)
			}
		}
	}
	got := showChart(t, "xlabel: Language\nylabel: Share of all who were asked\nsomething with a long name: 12\nGo: 30", true, 60)
	if !strings.Contains(got, "                  Language Share of all who were asked\n") || !strings.Contains(got, "  something with a long name ███") {
		t.Errorf("the names over bars that lie:\n%s", got)
	}
	got = showChart(t, "type: heatmap\nxlabel: Predicted\nylabel: Actual\nseries: cat, dog\ncat: 9, 1\ndog: 2, 8", true, 60)
	if !strings.Contains(got, "Actual\n") || !strings.Contains(got, "\n      Predicted\n") {
		t.Errorf("the names of a matrix:\n%s", got)
	}
}

// There is no half of an epoch, of a visitor or of a count.
func TestWholeNumbersHaveWholeTicks(t *testing.T) {
	whole := []string{"a: 0\nb: 2\nc: 1", "type: line\n1: 1\n2: 2\n3: 1", "type: scatter\n1, 1\n2, 3\n3, 2", "type: scatter\n0, 0 -> 1, 2",
		"type: histogram\n1, 1, 2, 2, 3", "type: histogram\n" + strings.Repeat("0, 1, 1, ", 300) + "0", "a: 1\nb: -"}
	parts := []string{"a: 0.5\nb: 2", "type: line\n1: 1\n2: 1.5", "type: scatter\n1, 1\n1.5, 2.5", "x = 0..1\ny = x", "type: scatter\n0, 0\n1, 1\nx = 0..1\ny = x", "x = -1..1\nx^2 + y^2 = 1"}
	for i, src := range append(whole, parts...) {
		c, err := parseChart(strings.Split(src, "\n"))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		steps := c.yTicks()
		if c.xs != nil {
			steps = append(steps, c.xTicks()...)
		}
		for _, label := range c.labels {
			if v, err := strconv.ParseFloat(label, 64); err == nil {
				steps = append(steps, v)
			}
		}
		part := slices.ContainsFunc(steps, func(v float64) bool { return math.Abs(v-math.Round(v)) > 1e-9 })
		if len(steps) < 2 || part != (i >= len(whole)) {
			t.Errorf("%.60s: ticks at %v", src, steps)
		}
	}
}

func TestCurvesHaveNames(t *testing.T) {
	for src, want := range map[string]string{
		"x = -6..6\nsigmoid = 1/(1+exp(-x))\nReLU = max(0, x)":                        "█ sigmoid = 1/(1+exp(-x))   ▓ ReLU = max(0, x)",
		"type: line\nx = -6..6\nsigmoid: 1/(1+exp(-x))\nslope: sigmoid*(1-sigmoid)":   "█ sigmoid: ",
		"x = 0..5\na = 2\nb = a + 1\ny = a*x + b":                                     "█ y = a*x + b",
		"x = -2..2\nseries: Huber\nd = 1\nloss = x^2/2 if abs(x) < d else abs(x)-0.5": "█ Huber",
		"type: scatter\nx = 0..5\nfit: 2x + 1\nA: 1, 3\nB: 2, 5.2":                    "● A   ● B   █ fit",
		"x = -1..1\ny = x > 0 ? x : 0":                                                "█ y = x > 0 ? x : 0",
	} {
		got := showChart(t, src, true, 90)
		if want == "█ sigmoid: " {
			want = "█ sigmoid = 1/(1+exp(-x))   ▓ slope = sigmoid*(1-sigmoid)"
		}
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing for\n%s\n%s", want, src, got)
		}
	}
}

// A wrong curve is worse than none: what a chart shows is what its formula says.
func TestCurvesAreWhatTheySay(t *testing.T) {
	for src, want := range map[string]float64{ // the first curve at x = 1
		"sin = sin(x)\nT3 = x - x^3/3!":              math.Sin(1),
		"tanh = tanh(x)\nslope = 1 - tanh^2":         math.Tanh(1),
		"slope = 1 - tanh^2\ntanh = tanh(x)":         math.Tanh(1), // which slope needs first
		"gamma = 3\ny = gamma(x+1)":                  6,
		"y = a*s\ns = b + x\nb = 2\na = 10":          30,
		"Huber (d = 1) = 0.5x^2":                     0.5,
		"exp: exp(-x)":                               math.Exp(-1),
		"max = max(x, 0.5)\nmin = min(x, 0.5) + max": 1,
	} {
		c, err := parseChart(append([]string{"x = 0..2"}, strings.Split(src, "\n")...))
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := c.values[0][chartCurveRes/2]; math.Abs(got-want) > 1e-9 {
			t.Errorf("%s\n is %v at 1, want %v", src, got, want)
		}
	}
	for _, src := range []string{"a = b + x\nb = a + 1", "y = foo(x)"} {
		if _, err := parseChart(append([]string{"x = 0..2"}, strings.Split(src, "\n")...)); err == nil {
			t.Errorf("%s was drawn", src)
		}
	}
}

// A name that stands for a curve may be asked for elsewhere, with a prime for its slope,
// or without its x.
func TestCurvesUseEachOther(t *testing.T) {
	slope := math.Exp(-1) / math.Pow(1+math.Exp(-1), 2) // of the sigmoid at 1
	for src, want := range map[string]float64{          // the curve "y" at x = 1
		"y(x) = f(x) + 1\nf(x) = 3x^2":                     4,
		"f(x) = x^2\ny = f(3) + x":                         10,
		"f(x) = a*x^2\na = 2\ny = f(x+1)":                  8,
		"f(x) = x^2\nf'(x) = 2x\ny = f(2) + f'(2)*(x-2)":   0,
		"f = x^2\ny = f(2) + f'(2)(x-2)":                   0,
		"f = x^3\ny = f''":                                 6,
		"sigmoid = 1/(1+exp(-x))\ny = sigmoid*(1-sigmoid)": slope,
		"y = sigmoid*(1-sigmoid)":                          slope,
		"y = sigmoid'(x)":                                  slope,
		"y = 1 - tanh^2":                                   1 - math.Pow(math.Tanh(1), 2),
		"tanh′ = 1 - tanh^2\ny = tanh'":                    1 - math.Pow(math.Tanh(1), 2),
		"tanh' = 5\ny = tanh'*x":                           5,
		"a = 3\ny = a(x+1)":                                6,
		"y = x(x+1)":                                       2,
		"y = ReLU":                                         1,
	} {
		c, err := parseChart(append([]string{"x = 0..2"}, strings.Split(src, "\n")...))
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		at := slices.IndexFunc(c.series, func(s string) bool { return strings.HasPrefix(s, "y") })
		if at < 0 {
			t.Errorf("%s: no y among %q", src, c.series)
		} else if got := c.values[at][chartCurveRes/2]; math.Abs(got-want) > 1e-5 {
			t.Errorf("%s\n is %v at 1, want %v", src, got, want)
		}
	}
	again := "f0 = x^2\n"
	for i := range 20 {
		again += fmt.Sprintf("f%d = f%d(x) + f%d(x+1)\n", i+1, i, i)
	}
	for _, src := range []string{"y = sin x", "y = sin 2x", "y = gamma*x", "f(x) = x*f(x-1)", "a = a + x", "f = x^4\ny = f'''(x)", "f = g(x)\ng = f(x)", "f = x^2\ny = f(1, 2)", again} {
		if _, err := parseChart(append([]string{"x = 0..2"}, strings.Split(strings.TrimSpace(src), "\n")...)); err == nil {
			t.Errorf("%s was drawn", src)
		}
	}
	p, err := parsePlot([]string{"x = -1..1", "y = -1..1", "f(x) = x^2", "z = f(x) + f(y)"})
	if err != nil {
		t.Fatal(err)
	}
	if v := p.grids[0][plotSurfaceRes][plotSurfaceRes]; math.Abs(v.z-2) > 1e-9 {
		t.Errorf("x^2 + y^2 is %v at 1, 1", v.z)
	}
	for _, src := range [][]string{{"z = sigmoid"}, {"f = x^2", "z = f(y)"}} {
		if _, err := parsePlot(append([]string{"x = -1..1", "y = -1..1"}, src...)); err == nil {
			t.Errorf("%q was drawn, a function of nobody knows what", src)
		}
	}
}

// Each side of a condition is worked out once, however deep it lies: 0 < (0 < x < 1) < 1.
func TestConditionsWorkOutEachSideOnce(t *testing.T) {
	asked := 0
	scope := &formulaScope{known: func(s string) bool { return s == "x" }, curve: func(name string) curveAt {
		if name != "f" {
			return nil
		}
		return func(v float64, _ map[string]float64) float64 { asked++; return v }
	}}
	formula := "f(x)"
	for range 20 {
		formula = "(0 <= " + formula + " <= 9)"
	}
	f, err := parseFormulaAmong(formula, scope)
	if err != nil {
		t.Fatal(err)
	}
	if v := f(map[string]float64{"x": 3}); v != 1 || asked != 1 {
		t.Errorf("it is %v, and f was asked %d times", v, asked)
	}
	for src, want := range map[string]float64{"1 < 2 < 3": 1, "1 < 3 < 2": 0, "3 < 1 < 2": 0, "1 < 2 > 1 = 1": 1, "2 = 2 ≠ 3": 1} {
		if v, err := constant(src); err != nil || v != want {
			t.Errorf("%s is %v, %v", src, v, err)
		}
	}
}

// What would take too long is shown as it was written, and what a course asks for is drawn.
func TestChartsThatAreTooMuchStayText(t *testing.T) {
	const field = "x = -3..3\ny = -3..3\n"
	sum := func(what string, n int) string { return "x" + strings.Repeat(what, n) }
	for name, tt := range map[string]struct {
		lang, src string
		drawn     bool
	}{
		"a map":               {chartLang, field + "z = 3*(1-x)^2*exp(-(x^2) - (y+1)^2) - 10*(x/5 - x^3 - y^5)*exp(-x^2-y^2) - 1/3*exp(-(x+1)^2 - y^2)", true},
		"a map of slopes":     {chartLang, field + "f(x) = x^4 - 3x^2\nz = f''(x) + f'(x)*y", true},
		"a map of a long sum": {chartLang, field + "z = " + sum("+x*y", 400), false},
		"a circle":            {chartLang, field + "x^2 + y^2 = 4", true},
		"many circles":        {chartLang, field + strings.Repeat("x^2 + y^2 = 4\n", 40), false},
		"a long sum":          {chartLang, "x = 0..1\ny = " + sum("+x", 900), true},
		"one that is longer":  {chartLang, "x = 0..1\ny = " + sum("+x", 1100), false},
		"many names":          {chartLang, "x = 0..1\n" + strings.Repeat("a = 1\n", 60) + "y = x", false},
		"a surface":           {plotLang, field + "z = sin(x)*cos(y)", true},
		"a heavy surface":     {plotLang, field + "z = " + sum("+x*y", 490) + "\na = " + sum("+x*y", 490), false},
	} {
		got := showBlock(t, tt.lang, tt.src, false, 80)
		if drawn := !strings.Contains(got, "= 0..1") && !strings.Contains(got, "= -3..3"); drawn != tt.drawn {
			t.Errorf("%s: drawn is %v", name, drawn)
		}
	}
}

// Numbers that are too large for a picture neither end kode nor keep it drawing.
func TestLargeNumbersInAChart(t *testing.T) {
	for _, src := range []string{
		"x = -3..3\ny = -3..3\nz = 1e300*x*exp(9*y)", "type: scatter\n1e300, 1\n1, -1e300", "type: histogram\n1e308\n-1e308", "x = 0..1\ny = 0..1\n0, 0 -> 1e149, 1",
		"x = 0..1\ny = 0..1\npath\n0, 0\n1e149, 0.5", "a: 1e308\nb: -1e308", "x = 0..1e200\ny = x",
	} {
		_ = showBlock(t, chartLang, src, false, 80)
		_ = showBlock(t, plotLang, src, false, 80)
	}
	steps := 0
	for _, far := range []float64{2000, 1e12, 1e149} {
		for at := range placesBetween(spot{x: -far, y: 10}, spot{x: far, y: 12}, 100, 50, 3) {
			if steps++; at.x > -10 && at.x < 110 && (at.y < 9 || at.y > 13) {
				t.Fatalf("a line to %g passes %v", far, at)
			}
		}
	}
	if steps > 400 {
		t.Errorf("%d steps on a field of 100", steps)
	}
	var all []spot
	for at := range placesBetween(spot{x: 1, y: 1}, spot{x: 6, y: 3}, 100, 50, 0) {
		all = append(all, at)
	}
	if len(all) != 7 || all[0] != (spot{x: 1, y: 1}) || all[6] != (spot{x: 6, y: 3}) {
		t.Errorf("a line within the field: %v", all)
	}
}

// However many processors share a map, and wherever the parts meet, it is the same one.
func TestTheProcessorsPaintOneMap(t *testing.T) {
	c, err := parseChart([]string{"x = -3..3", "y = -3..3", "z = ln(x) + y^2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, share := range []int{1, 3} {
		paint := func(bands int) []uint8 {
			img := image.NewRGBA(image.Rect(0, 0, 90, 71))
			for i := range bands {
				c.paintBand(img, -3, 9, share, 71*i/bands, 71*(i+1)/bands)
			}
			return img.Pix
		}
		one := paint(1)
		for _, bands := range []int{2, 7, 71} {
			if !bytes.Equal(one, paint(bands)) {
				t.Errorf("%d parts, with a height for %d places: another picture", bands, share)
			}
		}
	}
}

// Every line that was asked for is there, under its whole name.
func TestNoCurveIsLeftOut(t *testing.T) {
	for src, want := range map[string]string{
		"x = -3..3\nHuber δ=1 = min(0.5x^2, abs(x)-0.5)\nHuber δ = 2 = 2x": "Huber δ=1 | Huber δ = 2 = 2x",
		"x = -3..3\ny = x^2\n-y^2 = -(x^2)":                                "y = x^2 | -y^2 = -(x^2)",
		"x = -3..3\ny = a*s\ns = b + x\nb = 2\na = 10\nlimit = 7":          "y = a*s | limit = 7",
		"x = 1..3\np·ln(p/q) = x*ln(x)":                                    "p·ln(p/q) = x*ln(x)",
		"x = 0..3\ny = x == 1":                                             "y = x == 1",
		"x = 0..3\nf'(x) = 2x":                                             "f' = 2x",
		"type: heatmap\ntôi, yêu\ntôi: 0.25, 0.75\nyêu: 0.5, 0.5":          "tôi | yêu",
	} {
		c, err := parseChart(strings.Split(src, "\n"))
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		slices.Sort(c.series)
		names := strings.Split(want, " | ")
		slices.Sort(names)
		if !slices.Equal(c.series, names) {
			t.Errorf("%s\n shows %q, want %q", src, c.series, names)
		}
	}
}

// A line that is no function of x is drawn as what it is.
func TestCirclesAreRound(t *testing.T) {
	far := func(p planePoint) float64 { return math.Hypot(p.x, p.y) }
	for src, want := range map[string]float64{ // how far each point is from the middle
		"x = -5..5\nx^2 + y^2 = 9":                             3,
		"x = -5..5\ny = -5..5\nx² + y² = r^2\nr = 3":           0,
		"t = 0..2pi\nx = r*cos(t)\ny = r*sin(t)\nr = 2":        2,
		"type: line\nt = 0..2*pi, x = 2cos(t), y = 2sin(t)":    2,
		"x = 0.1..0.9\ny=1: -log(x)\ny=0: -log(1-x)":           -1,
		"x = -2..2\ny^2 = 1 - x^2\nline = x":                   1,
		"type: scatter\nx = -2..2\nx^2 + y^2 = 1\nA: 0.5, 0.5": 1,
	} {
		c, err := parseChart(strings.Split(src, "\n"))
		if want < 0 && err == nil && len(c.loops) == 0 && len(c.values) == 2 {
			continue // the names of two lines
		}
		if want == 0 {
			if err == nil {
				t.Errorf("%s was drawn", src)
			}
			continue
		}
		if err != nil || len(c.loops) != 1 || len(c.loops[0].legs) < 100 {
			t.Errorf("%s: %v, %d loops", src, err, len(c.loops))
			continue
		}
		for _, leg := range c.loops[0].legs {
			if math.Abs(far(leg[0])-want) > 0.01 {
				t.Fatalf("%s goes through %v", src, leg[0])
			}
		}
		if across := (c.xs[1] - c.xs[0]) / (c.hi - c.lo); math.Abs(across-float64(planeCols*chartCellW)/float64(planeRows*chartCellH)) > 0.2 && c.xs[1] > want+3 {
			t.Errorf("%s is not round: %v by %v", src, c.xs[1]-c.xs[0], c.hi-c.lo)
		}
	}
	for _, src := range []string{"x = -5..5\nx^2 + y^2 = -1", "x = -2..2\nmax(x, y) + foo(x) = 1", "t = 0..1\nx = t\ny = t^2\nw = t^3"} {
		if _, err := parseChart(strings.Split(src, "\n")); err == nil {
			t.Errorf("%s was drawn", src)
		}
	}
	c, err := parseChart([]string{"x = -4..4", "2xy = 4"})
	if err != nil || len(c.loops) != 1 || math.Abs(c.loops[0].legs[0][0].x*c.loops[0].legs[0][0].y-2) > 0.01 {
		t.Errorf("2xy = 4: %v, %+v", err, c)
	}
	if got := showChart(t, "x = -2..2\n|x| + |y| = 1", true, 90); !strings.Contains(got, "█ |x| + |y| = 1") || !strings.Contains(got, "⠁") {
		t.Errorf("the square on its corner is missing:\n%s", got)
	}
}

// Whatever a model writes, it is drawn or left as text, and soon.
func TestBlocksOfAnyKindEnd(t *testing.T) {
	parts := []string{"x", "y", "z", "t", "u", "f", "f'", "f(x)", "f(2)", "y^2", "xy", "=", " = ", "0..2pi", "-3..3", "x = -3..3", "y = -2..2", "t = 0..5", "f(x) = x^2", "\n", "\n", "\n\n", ",", ":", "(", ")", "|",
		"+", "-", "^", "/", "sin(x)", "cos(t)", "exp", "1", "2.5", "-1, 2", "A: 1, 2", "->", "path", "type: scatter", "type: line", "type: heatmap", "type: histogram", "title: a", "series: a, b", "nan", "0"}
	rnd := rand.New(rand.NewPCG(7, 8))
	begin := time.Now()
	for range 6000 {
		var b strings.Builder
		for range 1 + rnd.IntN(14) {
			b.WriteString(parts[rnd.IntN(len(parts))])
		}
		for _, lang := range []string{"chart", "plot3d"} {
			if showBlock(t, lang, b.String(), true, 40+rnd.IntN(60)) == "" {
				t.Fatalf("nothing is shown of\n%s", b.String())
			}
		}
	}
	if took := time.Since(begin); took > time.Minute {
		t.Errorf("12000 blocks took %s", took)
	}
}

func TestNoCurveIsPressedFlat(t *testing.T) {
	for src, want := range map[string][2]float64{
		"x = -6.28..6.28\nsin = sin(x)\nT5 = x - x^3/3! + x^5/5!": {5, 8},
		"x = -5..5\ny = 1/x": {4, 8},
		"x = -6..6\nsigmoid = 1/(1+exp(-x))\ntanh = tanh(x)\nReLU = max(0,x)": {6, 7},
		"x = 0..10\ny = x^2": {100, 110},
	} {
		c, err := parseChart(strings.Split(src, "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if c.hi < want[0] || c.hi > want[1] {
			t.Errorf("%s\n goes up to %v, want between %v", src, c.hi, want)
		}
	}
}
