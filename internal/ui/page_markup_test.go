package ui

import (
	"encoding/json"
	"strings"
	"testing"
)

func blocksOf(t *testing.T, text string, more bool) string {
	t.Helper()
	raw, err := json.Marshal(NewPages().Blocks(text, more))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAnAnswerAsBlocks(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"one\ntwo\n\nthree":                      `[{"k":"p","s":[{"t":"one"},{"t":"\n"},{"t":"two"}]},{"k":"p","s":[{"t":"three"}]}]`,
		"## A **b**\ntext":                       `[{"k":"h","n":2,"s":[{"t":"A "},{"t":"b","y":"b"}]},{"k":"p","s":[{"t":"text"}]}]`,
		"- a\n- b\n  - `c`\n1. d":                `[{"k":"list","items":[{"s":[{"t":"a"}]},{"s":[{"t":"b"}]},{"n":1,"s":[{"t":"c","y":"c"}]},{"mark":"1.","s":[{"t":"d"}]}]}]`,
		"> q\n> r\n---":                          `[{"k":"quote","s":[{"t":"q"},{"t":"\n"},{"t":"r"}]},{"k":"rule"}]`,
		"[a](https://x.example/b)":               `[{"k":"p","s":[{"t":"a","a":"https://x.example/b"},{"t":" (x.example)","y":"d"}]}]`,
		"[a](mailto:me@x.example)":               `[{"k":"p","s":[{"t":"a","a":"mailto:me@x.example"}]}]`,
		"see https://x.example/a.":               `[{"k":"p","s":[{"t":"see "},{"t":"https://x.example/a","a":"https://x.example/a"},{"t":"."}]}]`,
		"[a](javascript:alert(1))":               `[{"k":"p","s":[{"t":"a","y":"b"},{"t":" (javascript:alert(1)","y":"d"},{"t":")"}]}]`,
		"<script>alert(1)</script> \u202e":       `[{"k":"p","s":[{"t":"\u003cscript\u003ealert(1)\u003c/script\u003e \\u202e"}]}]`,
		"a\u202eb":                               `[{"k":"p","s":[{"t":"a\\u202eb"}]}]`,
		"```go\nreturn \"x\" // y\n```":          `[{"k":"code","lines":[[{"t":"return","y":"k"},{"t":" "},{"t":"\"x\"","y":"s"},{"t":" "},{"t":"// y","y":"d"}]],"lang":"go"}]`,
		"```\n\tb\n```":                          `[{"k":"code","lines":[[{"t":"\tb"}]]}]`,
		"```\n<b>\n":                             `[{"k":"code","lines":[[{"t":"\u003cb\u003e"}],[]]}]`,
		"| a | b |\n|:-:|--:|\n| 1 |":            `[{"k":"table","rows":[[[{"t":"a"}],[{"t":"b"}]],[[{"t":"1"}],[]]],"sides":["middle","right"]}]`,
		"\\begin{align*}\na &= b\n\\end{align*}": `[{"k":"math","m":["mrow",["mtable",["mtr",["mtd",["mi","a"]],["mtd",["mrow",["mo","="],["mi","b"]]]]]],"says":"a = b"}]`,
		"$$w_{t+1} = \\frac{a}{2}$$":             `[{"k":"math","m":["mrow",["mrow",["msub",["mi","w"],["mrow",["mi","t"],["mo","+"],["mn","1"]]],["mo","="],["mfrac",["mi","a"],["mn","2"]]]],"says":"wₜ₊₁ = a/2"}]`,
		"so $x^2$ is":                            `[{"k":"p","s":[{"t":"so "},{"t":"x²","m":["msup",["mi","x"],["mn","2"]]},{"t":" is"}]}]`,
		"$5 and $6":                              `[{"k":"p","s":[{"t":"$5 and $6"}]}]`,
	} {
		if got := blocksOf(t, in, false); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestDrawingsForThePage(t *testing.T) {
	t.Parallel()
	chart := "```chart\ntype: bar\ntitle: T\na: 1\nb: 2\n```"
	if got := blocksOf(t, chart, false); !strings.Contains(got, `"form":"bars","labels":["a","b"],"values":[[1,2]]`) || !strings.Contains(got, `"t":"T","y":"b"`) {
		t.Errorf("a chart: %s", got)
	}
	// The page has the names and the numbers of the axes that the terminal has.
	if got := blocksOf(t, "```chart\nx = -1..1\nf = x\n```", false); !strings.Contains(got, `"form":"plane","low":`) || !strings.Contains(got, `"across":[-1,-0.5,0,0.5,1],"up":[-1,-0.5,0,0.5,1],"x":"x","y":"f"}`) || !strings.Contains(got, `"legend":[{"color":0,"name":"f = x"}]`) || !strings.Contains(got, `"picture":"data:image/png;base64,`) {
		t.Errorf("a function: %s", got)
	}
	if got := blocksOf(t, "```chart\na: 0\nb: 2\n```", false); !strings.Contains(got, `"up":[0,1,2]`) {
		t.Errorf("whole numbers: %s", got)
	}
	if got := blocksOf(t, "```chart\nx = 0..1\ny = 0..1\nz = 4x\n```", false); !strings.Contains(got, `"scale":"from 0 (violet) to 4 (yellow)"`) {
		t.Errorf("the colors of a map: %s", got)
	}
	if got := blocksOf(t, "```chart\ntype: bar\na: 1", true); got != `[{"k":"wait"}]` {
		t.Errorf("a chart that is being written: %s", got)
	}
	if got := blocksOf(t, "$$x +", true); got != `[{"k":"wait"}]` {
		t.Errorf("a formula that is being written: %s", got)
	}
	if got := blocksOf(t, "```chart\nnothing here\n```", false); !strings.HasPrefix(got, `[{"k":"code"`) {
		t.Errorf("no chart: %s", got)
	}
	if got := blocksOf(t, "```plot3d\nx = -1..1\ny = -1..1\nz = x*y\n```", false); !strings.Contains(got, `"picture":"data:image/png;base64,`) {
		t.Errorf("a plot: %.200s", got)
	}
	got := NewPages().Blocks("```mermaid\ngraph TD\nA[Start] --> B[End]\n```", false)
	if len(got) != 1 || got[0].Drawing == nil || len(got[0].Drawing.Arrows) != 1 || len(got[0].Drawing.Texts) != 2 || got[0].Drawing.Texts[0].Text != "Start" || got[0].Says != "A diagram: Start, End" {
		t.Fatalf("a diagram: %+v", got)
	}
	aside := NewPages().Blocks("```mermaid\nsequenceDiagram\nA->>B: hi\nB->>A: yes\n```", false)
	if len(aside) != 1 || aside[0].Drawing == nil || len(aside[0].Drawing.Arrows) != 2 || aside[0].Drawing.Arrows[0][2] != 1 || aside[0].Drawing.Arrows[1][2] != 3 {
		t.Errorf("arrows to the side: %+v", aside)
	}
	for _, l := range got[0].Drawing.Lines {
		if l[0] < 0 || l[1] < 0 || l[2] > 2*got[0].Drawing.Width || l[3] > 2*got[0].Drawing.Height {
			t.Errorf("a line leaves the drawing: %v", l)
		}
	}
}

// Whatever comes, each piece of an answer makes blocks, and none takes long.
func TestAnAnswerThatGrows(t *testing.T) {
	t.Parallel()
	text := "# H\n\nwith `code` and **bold [link](https://a.example)**\n\n```go\nfunc f() {}\n```\n| a | b |\n|---|---|\n| 1 | $x_1$ |\n\n$$\\sum_{i=0}^n i$$\n- x\n  1. y\n" + strings.Repeat("z", 5<<20)
	p := NewPages()
	for i := range 300 {
		p.Blocks(text[:i], true)
	}
	raw, err := json.Marshal(p.Blocks(text, false))
	if err != nil || strings.Count(string(raw), "z") < 5<<20 || !strings.Contains(string(raw), `"mark":"1."`) || !strings.Contains(string(raw), `["munderover",["mo","∑"]`) {
		t.Errorf("%d bytes, %v: %.2000s", len(raw), err, raw)
	}
}

func TestQuoteBlocksForThePage(t *testing.T) {
	t.Parallel()

	// Table immediately following a prose line inside a quote, with no blank line between.
	src := strings.Join([]string{
		"> Coding agent, window 3.000 token:",
		"> | Mảnh | Nội dung | Tổng token |",
		"> |---|---|---:|",
		"> | 1 | system prompt | 250 |",
	}, "\n")
	want := `[{"k":"quote","blocks":[{"k":"p","s":[{"t":"Coding agent, window 3.000 token:"}]},{"k":"table","rows":[[[{"t":"Mảnh"}],[{"t":"Nội dung"}],[{"t":"Tổng token"}]],[[{"t":"1"}],[{"t":"system prompt"}],[{"t":"250"}]]],"sides":["","","right"]}]}]`
	if got := blocksOf(t, src, false); got != want {
		t.Errorf("quoted table:\n got %s\nwant %s", got, want)
	}

	// While streaming in, the table appears inside the quote as soon as its separator arrives.
	p := NewPages()
	cut := strings.Index(src, "| 1 |")
	mid := p.Blocks(src[:cut+len("| 1 | system")], true)
	if len(mid) != 1 || mid[0].Kind != pageQuote || len(mid[0].Blocks) != 2 || mid[0].Blocks[1].Kind != pageTable || len(mid[0].Blocks[1].Rows) != 2 {
		t.Fatalf("streaming quoted table = %+v", mid)
	}

	for name, tc := range map[string]struct {
		in   string
		more bool
		want string
	}{
		"list in quote": {
			in:   "> - a\n>   - b\n> 1. c",
			want: `[{"k":"quote","blocks":[{"k":"list","items":[{"s":[{"t":"a"}]},{"n":1,"s":[{"t":"b"}]},{"mark":"1.","s":[{"t":"c"}]}]}]}]`,
		},
		"code in quote": {
			in:   "> ```sh\n> > out.txt\n> ```",
			want: `[{"k":"quote","blocks":[{"k":"code","lines":[[{"t":"\u003e out.txt"}]],"lang":"sh"}]}]`,
		},
		"formula in quote": {
			in:   "> $$\n> x^2\n> $$",
			want: `[{"k":"quote","blocks":[{"k":"math","m":["mrow",["msup",["mi","x"],["mn","2"]]],"says":"x²"}]}]`,
		},
		"streaming formula in quote": {
			in:   "> $$\n> x +",
			more: true,
			want: `[{"k":"quote","blocks":[{"k":"wait"}]}]`,
		},
		"nested quote": {
			in:   "> outer\n> > inner",
			want: `[{"k":"quote","blocks":[{"k":"p","s":[{"t":"outer"}]},{"k":"quote","s":[{"t":"inner"}]}]}]`,
		},
		"two paragraphs in quote": {
			in:   "> one\n>\n> two",
			want: `[{"k":"quote","blocks":[{"k":"p","s":[{"t":"one"}]},{"k":"p","s":[{"t":"two"}]}]}]`,
		},
	} {
		if got := blocksOf(t, tc.in, tc.more); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
}
