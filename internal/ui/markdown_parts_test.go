package ui_test

import (
	"bytes"
	"math/rand"
	"regexp"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// stylesAndSpace is what rendering in parts may place differently: rows wrap at
// other words, and styles start and end with the rows.
var stylesAndSpace = regexp.MustCompile("\x1b\\[[0-9;]*m|\x1b\\]8;[^\x1b\x07]*(?:\x1b\\\\|\x07)|\\s|│")

func TestStreamedMarkdownReadsLikeTheWhole(t *testing.T) {
	t.Parallel()

	check := func(src string, cols, part int) {
		t.Helper()
		whole, parts := renderMD(src, false, cols, 0), renderMD(src, false, cols, part)
		if a, b := stylesAndSpace.ReplaceAllString(whole, ""), stylesAndSpace.ReplaceAllString(parts, ""); a != b {
			t.Errorf("%d columns, parts of %d bytes, source %q\nwhole    %q\nstreamed %q", cols, part, src, a, b)
		}
	}
	for _, src := range []string{
		"**`go test ./...` runs every test of the module and takes about a minute on this machine** today.\n",
		"**[the installation guide](https://e.example/install) explains every step of the setup** in detail.\n",
		"- *[the installation guide](https://e.example/install) explains every step of the setup* in detail.\n",
		"~~`old`~~ and __[new](https://e.example/a-rather-long-address/of/a/page)__ words after it, up to the next row\n",
		"**This whole sentence is bold and it is longer than one row of the terminal it is drawn on** today.\n",
		"https://e.example/x_y|a.go:12word[x](https://e.example/a) and more words after it\n",
		"https://e.example/x_y<b><details>![i](p.png) and more words after it\n",
		"$$\nA = \\begin{bmatrix} 1 & 0 \\\\ 2 & 1 \\end{bmatrix} \\begin{bmatrix} 1 & 2 \\\\ 0 & 1 \\end{bmatrix} = \\begin{bmatrix} 1 & 2 \\\\ 2 & 5 \\end{bmatrix}\n$$\n",
		"$$p_i = \\frac{e^{z_i}}{\\sum_{j=1}^{n} e^{z_j}}, \\qquad p = \\left(\\frac{1}{1+e}, \\frac{e}{1+e}\\right) \\approx (0.269, 0.731)$$\n",
		"\\[\nJ(w, b) = \\frac{1}{2n} \\sum_{i=1}^{n} (\\hat{y}_i - y_i)^2 + \\lambda \\lVert w \\rVert^2 + \\text{a longer name}\n\\]\n",
		"\\begin{align}\n\\frac{\\partial L}{\\partial z_i} &= \\sum_k \\frac{\\partial L}{\\partial p_k}\\frac{\\partial p_k}{\\partial z_i} \\\\\n&= p_i - y_i\n\\end{align}\n",
		"with the loss \\( J(w, b) = \\frac{1}{2n} \\sum_{i=1}^{n} (\\hat{y}_i - y_i)^2 \\) we step to \\( w \\leftarrow w - \\alpha \\frac{\\partial J}{\\partial w} \\) until it holds\n",
	} {
		for _, cols := range []int{40, 60, 80} {
			for part := 1; part < 6; part++ {
				check(src, cols, part)
			}
		}
	}

	pieces := []string{
		"# ", "## ", "- ", "* ", "1. ", "> ", "```", "```go", "~~~", "|", "|---|", "| a | b |", "\n", "\n", "\n\n", "\r\n", "    ", "\t",
		"`", "**", "*", "_", "~~", "[x](https://e.example/a)", "![i](p.png)", "<b>", "</b>", "<details>", "</details>", "<br>", "&amp;",
		"word", "tiếng Việt", "e\u0301", "漢字", "\U0001f469\u200d\U0001f4bb", "---", "===", "\\", "$x$", "a.go:12", "https://e.example/x_y",
		"$$", "\\[", "\\]", "\\(", "\\)", "\\begin{align}", "\\end{align}", "\\frac{1}{n}", "x^2",
	}
	rng := rand.New(rand.NewSource(1))
	for range 3000 {
		var b strings.Builder
		for range 1 + rng.Intn(40) {
			b.WriteString(pieces[rng.Intn(len(pieces))])
			if rng.Intn(3) > 0 {
				b.WriteString(" ")
			}
		}
		check(b.String(), []int{40, 80, 120}[rng.Intn(3)], 1+rng.Intn(6))
	}
}

// Resuming a session prints a long line pasted into it, such as minified JSON.
func TestTranscriptPrintsALongPastedLineInLinearTime(t *testing.T) {
	var buf bytes.Buffer
	assertLinearTime(t, "one word", func(scale int) string { return strings.Repeat("a", scale*(16<<10)) }, func(src string) {
		buf.Reset()
		r := ui.NewRenderer(&buf, ui.NewStyles(true))
		r.SetInteractive(func() int { return 100 })
		r.Transcript([]llm.Message{{Role: llm.RoleUser, Content: src}}, nil)
	})
	if n := strings.Count(buf.String(), "a"); n < 16<<10 {
		t.Errorf("%d of the characters are printed", n)
	}
}
