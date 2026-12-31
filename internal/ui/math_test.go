package ui

import (
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestFormulasInOneRow(t *testing.T) {
	for in, want := range map[string]string{
		`J(w,b) = \frac{1}{2m}\sum_{i=1}^{m}\left(\hat{y}_i - y_i\right)^2`: "J(w, b) = 1/(2m) ∑ᵢ₌₁ᵐ (y\u0302ᵢ − yᵢ)²",
		`\frac{\partial J}{\partial w_j}`:                                   "∂J/∂wⱼ",
		`w := w - \alpha X^{\top}(Xw - y)`:                                  "w := w − αXᵀ(Xw − y)",
		`\text{softmax}\left(\frac{QK^\top}{\sqrt{d_k}}\right)V`:            "softmax(QKᵀ/√dₖ)V",
		`-\sum_{i} y_i \log \hat{y}_i`:                                      "−∑ᵢ yᵢ log y\u0302ᵢ",
		`\frac{a+b}{c}, \frac{1}{\frac{a}{b}}`:                              "(a + b)/c, 1/(a/b)",
		`\begin{bmatrix} 1 & 2 \\ 3 & -4 \end{bmatrix}`:                     "[1, 2; 3, −4]",
		`e^{-x^2}`:                         "e^(−x²)",
		`x \in \mathbb{R}^{n}`:             "x ∈ ℝⁿ",
		`f'(x) = 2x`:                       "f′(x) = 2x",
		`f''^2`:                            "f″²",
		`\|x\|_2^2`:                        "‖x‖₂²",
		`\sqrt[3]{x+1}`:                    "³√(x + 1)",
		`\det(A) \neq 0`:                   "det(A) ≠ 0",
		`x_0 = 1.5`:                        "x₀ = 1.5",
		`a_{ij}^{(k)}`:                     "aᵢⱼ⁽ᵏ⁾",
		`\theta_{\text{new}}`:              "θ_new",
		`\unknown{x} + \foo`:               "unknownx + foo",
		`50\% \cdot \$3`:                   "50% · $3",
		`\lim_{h \to 0} f(h)`:              "lim_(h→0) f(h)",
		`\mathbf{w}^T \mathbf{x} + b`:      "wᵀx + b",
		`S_{xy} z + S_{xy}^2`:              "S_xy z + S_xy²",
		`a \xrightarrow{n = 3} b`:          "a\u00a0────→ⁿ⁼³ b",
		`\Gamma\!\left(\frac{1}{2}\right)`: "Γ(1/2)",
		`\operatorname*{arg\,max}_{x} f \not= \not\in A`:             "argmaxₓ f ≠ ∉ A",
		`a \equiv b \pmod{n} \Longrightarrow W^{[l]}`:                "a ≡ b\u00a0(mod n) ⟹ W^[l]",
		`\underbrace{a+b}_{n} \textcolor{red}{x} \nabla_{\hat{y}} L`: "(a + b)ₙ x∇_y\u0302 L",
		`X \in \mathbb{R}^{n \times d_{\text{model}}}`:               "X ∈ ℝ^(n×d_model)", // and not (ℝ^n) times d
		`x_{d_{\text{model}}} + a_{\text{two words}}`:                "x_(d_model) + a_(two\u00a0words)",
		`\binom{n}{k}`:         "(n; k)",
		`\overline{AB}`:        "A\u0304B\u0304",
		`\left. x \right|_{0}`: "x|₀",
	} {
		if got := strings.TrimSpace(parseMath(in).inline()); got != strings.ReplaceAll(want, "″", "′′") {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestFormulasAsInABook(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{`J = \frac{1}{2m}\sum_{i=1}^{m} x_i`, `
     1   m
J = ──── ∑  xᵢ
     2m i=1`},
		{`x = \frac{-b \pm \sqrt{b^2 - 4ac}}{2a}`, `
     −b ± √(b² − 4ac)
x = ──────────────────
            2a`},
		{`f(x) = \begin{cases} x & \text{if } x > 0 \\ 0 & \text{otherwise} \end{cases}`, `
f(x) = ⎧ x  if x > 0
       ⎩ 0  otherwise`},
		{`\begin{aligned} a &= b + c \\ &= 2d \end{aligned}`, `
a = b + c

  = 2d`},
		{`A = \begin{pmatrix} a & b \\ c & d \end{pmatrix}`, `
A = ⎛ a  b ⎞
    ⎝ c  d ⎠`},
		{`a \xrightarrow[k]{n = 3} b`, `
   n=3
a ────→ b
    k`},
		{`\sqrt{\frac{a}{b}}`, `
  ┌────
  │ a
  │───
 √│ b`},
		{`x^2 + y^2 = z^2`, "\nx² + y² = z²"},
		{`L = \underbrace{\frac{a}{b}}_{\text{the first part}} + \underbrace{c}_{=1}`, `
          a
L =      ───       +  c
          b          ╰┬╯
         ╰┬╯         =1
    the first part`},
		{`p_i = \frac{e^{z_i}}{\sum_{l=1}^{k} e^{z_l}}, w^{\star} \in \mathbb{R}^{n \times d}`, `
        e^zᵢ      ⋆
pᵢ = ──────────, w  ∈ ℝ^(n×d)
       k
       ∑  e^zₗ
      l=1`},
		{`\overbrace{a + b + c}^{n}`, `
    n
╭───┴───╮
a + b + c`},
		{`\underbrace{x + y}`, `
x + y
╰─┬─╯`},
	} {
		var rows []string
		for _, row := range parseMath(tt.in).box().rows {
			rows = append(rows, strings.ReplaceAll(strings.TrimRight(row, " "), "\u00a0", " "))
		}
		if got := "\n" + strings.Join(rows, "\n"); got != tt.want {
			t.Errorf("%s\ngot%s\nwant%s", tt.in, got, tt.want)
		}
	}
}

// Whatever a model writes, it ends, and all rows of a formula are of one width.
func TestFormulasOfAnyKindHold(t *testing.T) {
	parts := []string{`\frac`, `{`, `}`, `^`, `_`, `\left(`, `\right)`, `\right`, `\begin{cases}`, `\end{cases}`, `\begin{bmatrix}`, `\end{bmatrix}`, `&`, `\\`, `x`, `12`, ` `,
		`\sum`, `\sqrt`, `[`, `]`, `\hat`, `\text{a b}`, `\alpha`, `=`, `-`, `'`, `\`, `ế`, `設`, `\mathbb`, `\lim`, `$`, `\left.`}
	rnd := rand.New(rand.NewPCG(5, 6))
	for range 20000 {
		var b strings.Builder
		for range rnd.IntN(14) {
			b.WriteString(parts[rnd.IntN(len(parts))])
		}
		n := parseMath(b.String())
		_ = n.inline()
		box := n.box()
		if box.base < 0 || box.base >= max(1, len(box.rows)) {
			t.Fatalf("%q: the line is row %d of %d", b.String(), box.base, len(box.rows))
		}
		for _, row := range box.rows {
			if w := uniseg.StringWidth(row); w != box.w {
				t.Fatalf("%q: a row is %d wide, not %d\n%s", b.String(), w, box.w, strings.Join(box.rows, "\n"))
			}
		}
	}
	deep := strings.Repeat(`\frac{`, maxMathBytes/len(`\frac{`))
	_ = parseMath(deep).box()
}

// A level within a level costs as much as the one around it, and no more. Allocations count
// the work, as a second depends on what else the machine does.
func TestNestedFormulasTakeLittleWork(t *testing.T) {
	const levels = 25 // which took seconds when each of them was worked out twice
	for _, level := range []string{`a_q{`, `a_{bc}{`, `a_{x `, `ab^{\frac ab `, `a^{b/`, `\frac ab\sum_{`, `\sqrt{x+`, `\xrightarrow{`, `\hat{x `, `\underbrace{x `, `\left(x_{`} {
		formula := strings.Repeat(level, levels) + "b" + strings.Repeat("}", levels)
		if got := testing.AllocsPerRun(1, func() {
			n := parseMath(formula)
			_, _ = n.tooMuch(), n.lines(20)
		}); got > 40_000 {
			t.Errorf("%s in itself %d times: %.0f allocations", level, levels, got)
		}
	}
}

// Some commands repeat what is in them, so that a short formula asks for megabytes. It is
// shown as it was written then, all of it.
func TestAFormulaThatIsTooMuchStaysText(t *testing.T) {
	doubled := strings.Repeat(`\overset{a}{\xrightarrow{`, 20) + "b" + strings.Repeat("}}", 20)
	for name, formula := range map[string]string{
		"doubled":  doubled,
		"long":     strings.Repeat("x + ", maxMathBytes/4) + "y",
		"a grid":   `\begin{matrix}` + strings.Repeat("x", 1900) + strings.Repeat(`\\`, 1000) + `\end{matrix}`,
		"overline": strings.Repeat(`\overline`, 100) + "{" + strings.Repeat("x", 2000) + "}",
	} {
		got := showText(t, "$$"+formula+"$$\n", true, 80)
		if want := strings.Join(strings.Fields(formula), ""); !strings.Contains(strings.Join(strings.Fields(got), ""), want) {
			t.Errorf("%s: %d bytes are shown as %d, and not as they were written", name, len(formula), len(got))
		}
	}
	if got := showText(t, "so $"+strings.Repeat(`\overset{a}{\xrightarrow{`, 11)+"b"+strings.Repeat("}}", 11)+"$ holds\n", true, 80); len(got) > 2000 || !strings.Contains(got, `\overset`) {
		t.Errorf("within a text: %d bytes", len(got))
	}
	if !parseMath(doubled).tooMuch() || parseMath(`x = \frac{-b \pm \sqrt{b^2 - 4ac}}{2a}`).tooMuch() {
		t.Error("the bound is in the wrong place")
	}
}

// A tall piece beside a wide one would be mostly blank. That is seen before any of it is made.
func TestATallPieceBesideAWideOneIsNotMade(t *testing.T) {
	tall, wide := `\begin{matrix}`+strings.Repeat(`x\\`, 650)+`\end{matrix}`, strings.Repeat("a", 1900)
	for name, formula := range map[string]string{
		"in a grid":     `\begin{matrix}` + wide + "&" + tall + `\end{matrix}`,
		"in a fraction": `\frac{` + wide + "}{" + tall + "}",
		"in a row":      `\left(` + wide + tall + `\right)`,
		"in three rows": `\begin{matrix}` + strings.Repeat(wide[:500]+`&\begin{matrix}`+strings.Repeat(`x\\`, 250)+`\end{matrix}\\`, 3) + `\end{matrix}`,
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		tooMuch := parseMath(formula).tooMuch()
		runtime.ReadMemStats(&after)
		if made := (after.TotalAlloc - before.TotalAlloc) >> 10; !tooMuch || made > 1600 {
			t.Errorf("%s: %d KB were made, too much %v", name, made, tooMuch)
		}
	}
}

func TestSmallCharactersMatch(t *testing.T) {
	for _, table := range []map[rune]rune{mathAbove, mathBelow} {
		if table['0'] == 0 || table[' '] != ' ' {
			t.Error("the characters and their small forms are not in step")
		}
	}
	if mathAbove['ᵀ'] != 'ᵀ' || mathBelow['x'] != 'ₓ' || mathAbove['T'] != 'ᵀ' || mathBelow['n'] != 'ₙ' || mathBelow['t'] != 'ₜ' {
		t.Error("a small character stands for another one")
	}
}

func TestFormulasInAnAnswer(t *testing.T) {
	show := func(src string, width int) string {
		var b strings.Builder
		m := newMarkdownStream(&b, NewStyles(true), func() int { return width }, nil, nil)
		for _, r := range src { // as it streams
			if err := m.Write(string(r)); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Flush(); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for in, want := range map[string]string{
		`sai số $(\hat{y}_i - y_i)$ nhân với $x_{ij}$ rồi`:         "sai số (y\u0302ᵢ − yᵢ) nhân với xᵢⱼ rồi",
		`with \(x_i^2\) and $m$ samples`:                           "with xᵢ² and m samples",
		`It costs $5 and $10 today`:                                "It costs $5 and $10 today",
		`US$5, or US$6 and more`:                                   "US$5, or US$6 and more",
		`put $HOME/bin before $PATH and $GOPATH/bin`:               "put $HOME/bin before $PATH and $GOPATH/bin",
		"`$x^2$` stays code, $x^2$ does not":                       "$x^2$ stays code, x² does not",
		`a \$ sign and \(broken`:                                   "a $ sign and (broken",
		"$$\nE = mc^2\n$$":                                         "     E = mc²",
		`$$a = \frac{b}{c}.$$`:                                     "b\n      a = ───.\n           c",
		"$$\nnever closed\n\nmore":                                 "$$",
		"\\[\n\\alpha \\to \\beta\n\\]":                            "     α → β",
		`| $x_i$ | $\hat{y}$ |` + "\n|---|---|\n| $\\alpha$ | 1 |": "xᵢ",
		`$$x$$ is the input`:                                       "x is the input",
		"- first $x_1$\n  $$y = x_1^2$$\n- second":                 "y = x₁²",
		"### Hàm $f(x)$":                                           "Hàm f(x)",
		`$SSE = 2{,}4$, $SST = 6{,}0$ nên $R^2 = 0{,}6$`:           "SSE = 2,4, SST = 6,0 nên R² = 0,6",
		`giảm $MSE$ thì $loss$ giảm, $HOME$PATH thì không`:         "giảm MSE thì loss giảm, $HOME$PATH thì không",
		"| a | $ \\text{softmax}(QK^\\top)\\,V $ | $ x^2 $ |\n|---|---|---|\n| 1 | 2 | 3 |": "softmax(QKᵀ) V │ x²",
		`tức là $ \max(0, xW_1) $ và giá $ 5 hay $ 6, chạy $ ls ~ rồi $ pwd`:                "tức là max(0, xW₁) và giá $ 5 hay $ 6, chạy $ ls ~ rồi $ pwd",
		`Cho $X_1,\dots,X_n$ i.i.d. và $PE_{pos+k}$ của $PE_{pos}$`:                         "Cho X₁, …, Xₙ i.i.d. và PEₚₒₛ₊ₖ của PEₚₒₛ",
		`cặp $(FPR(t), TPR(t))$ và $pos - pos'$; $(ls) và $(pwd)`:                           "cặp (FPR(t), TPR(t)) và pos − pos′; $(ls) và $(pwd)",
		"| a | $|1-2x|$ và $\\|w\\|$ |\n|---|---|\n| $5 | $6 |":                             "|1 − 2x| và ‖w‖",
		"|a|b|\n|-|-|\n|$5|$6|":                            "$5  │ $6",
		`$\text{Loss} = 3$, **$\eta$ lớn** thì $\|w\|$ nổ`: "Loss = 3, η lớn thì ‖w‖ nổ",
	} {
		if got := show(in, 80); !strings.Contains(got, want) {
			t.Errorf("%s\n got %q\nwant %q", in, got, want)
		}
	}
	parts := show(`$$f(x) = \frac{\text{a long word of the first part}}{2} = \text{another long word of the second part} = \text{the third}$$`, 60)
	if want := "\n          = another long word of the second part\n          = the third\n"; !strings.Contains(parts, want) || !strings.Contains(parts, "────") {
		t.Errorf("a long formula does not go on in the next line:\n%s", parts)
	}
	long := `$$` + strings.Repeat(`\frac{a}{b} + `, 30) + `c$$`
	for _, row := range strings.Split(show(long, 60), "\n") {
		if w := uniseg.StringWidth(row); w > 60 {
			t.Errorf("a row is %d wide", w)
		}
	}
}
