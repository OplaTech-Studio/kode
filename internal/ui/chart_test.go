package ui

import (
	"bytes"
	"strings"
	"testing"
)

func showChart(t *testing.T, src string, noColor bool, width int) string {
	t.Helper()
	return showBlock(t, "chart", src, noColor, width)
}

// showBlock is what an answer shows of a code block.
func showBlock(t *testing.T, lang, src string, noColor bool, width int) string {
	t.Helper()
	var b bytes.Buffer
	m := newMarkdownStream(&b, NewStyles(noColor), func() int { return width }, nil, nil)
	if err := m.Write("```" + lang + "\n" + src + "\n```\n"); err != nil {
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
