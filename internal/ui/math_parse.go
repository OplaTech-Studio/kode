package ui

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Models write formulas in LaTeX. kode reads the part of it that they use and shows it
// with the characters that Unicode has for mathematics: in one row inside of a text, and
// as it stands in a book when the formula has a line of its own.

type mathKind uint8

const (
	mathRow    mathKind = iota // kids beside each other
	mathText                   // text
	mathFrac                   // kids[0] over kids[1]
	mathRoot                   // the root of kids[0], of the degree kids[1] if there is one
	mathScript                 // kids[0] with kids[1] below and kids[2] above, either may be nil
	mathAccent                 // kids[0] with the mark text on it
	mathFence                  // kids[0] between text and shut, as high as it is
	mathGrid                   // cells in rows
	mathBrace                  // kids[0] over a brace, or below one when text is "over"
)

type mathNode struct {
	kind       mathKind
	text, shut string
	kids       []*mathNode
	rows       [][]*mathNode
	word       bool // a name such as "log", with a space around it
	prose      bool // words of a text, which stay apart in a small script too
	big        bool // a sum, a product and the like, with its limits above and below
	mathDrawn
}

func mathOf(kind mathKind, kids ...*mathNode) *mathNode { return &mathNode{kind: kind, kids: kids} }

const (
	maxMathBytes = 4096
	maxMathDepth = 60
	// maxMathOut is how many bytes a piece of a formula may take, in one row or as a box.
	// Some commands repeat what is in them, so that a short text can ask for megabytes.
	maxMathOut = 8 * maxMathBytes
	// maxMathWork bounds the bytes that are written for a formula and all of its pieces.
	maxMathWork = 8 * maxMathOut
)

type mathParser struct {
	s     string
	depth int
}

// parseMath reads a formula. What it does not know stays as the letters it is made of. One
// that is too long is not read: see tooMuch.
func parseMath(s string) *mathNode {
	if len(s) > maxMathBytes {
		return &mathNode{kind: mathText, text: s, mathDrawn: mathDrawn{rowWork: maxMathWork + 1}}
	}
	p := &mathParser{s: strings.ReplaceAll(s, "{,}", ",")} // 2{,}4 is a decimal comma
	row := p.row("")
	for p.s != "" { // a bracket or an end too many
		if p.s[0] == '\\' {
			p.command()
		} else {
			p.s = p.s[1:]
		}
		row.kids = append(row.kids, p.row("").kids...)
	}
	return row
}

// row reads up to stop, which it takes: "}", or a command such as \right or \end; or up to
// & and \\ in a grid, which it leaves.
func (p *mathParser) row(stop string) *mathNode {
	out := mathOf(mathRow)
	if p.depth++; p.depth > maxMathDepth {
		out.kids, p.s = append(out.kids, &mathNode{kind: mathText, text: p.s}), ""
	}
	defer func() { p.depth-- }()
	for {
		p.s = strings.TrimLeft(p.s, " \t\n")
		switch {
		case p.s == "":
			return out
		case stop != "" && strings.HasPrefix(p.s, stop):
			p.s = p.s[len(stop):]
			return out
		case p.s[0] == '}', strings.HasPrefix(p.s, `\right`) && !strings.HasPrefix(p.s, `\rightarrow`), strings.HasPrefix(p.s, `\end{`):
			return out
		case stop == "&" && (p.s[0] == '&' || strings.HasPrefix(p.s, `\\`)):
			return out
		}
		out.kids = p.scripts(out.kids)
	}
}

// scripts reads one piece and what hangs on it below and above.
func (p *mathParser) scripts(before []*mathNode) []*mathNode {
	var base *mathNode
	if p.s[0] != '^' && p.s[0] != '_' && p.s[0] != '\'' {
		if base = p.piece(); base == nil {
			return before
		}
	} else if n := len(before); n > 0 && before[n-1].kind != mathScript {
		base, before = before[n-1], before[:n-1]
	} else {
		base = &mathNode{kind: mathText}
	}
	var below, above *mathNode
	for {
		p.s = strings.TrimLeft(p.s, " ")
		switch {
		case strings.HasPrefix(p.s, `\limits`), strings.HasPrefix(p.s, `\nolimits`):
			p.command()
		case strings.HasPrefix(p.s, "'"):
			n := len(p.s) - len(strings.TrimLeft(p.s, "'"))
			p.s = p.s[n:]
			above = &mathNode{kind: mathText, text: strings.Repeat("′", n)}
		case p.s != "" && p.s[0] == '_' && below == nil:
			p.s = p.s[1:]
			below = p.script()
		case p.s != "" && p.s[0] == '^' && (above == nil || above.kind == mathText && strings.Trim(above.text, "′") == ""):
			p.s = p.s[1:]
			if next := p.script(); above != nil {
				above = mathOf(mathRow, above, next)
			} else {
				above = next
			}
		case below == nil && above == nil:
			return append(before, base)
		default:
			return append(before, mathOf(mathScript, base, below, above))
		}
	}
}

// argument is a group in braces or a single piece.
func (p *mathParser) argument() *mathNode {
	p.s = strings.TrimLeft(p.s, " ")
	if p.s == "" {
		return &mathNode{kind: mathText}
	}
	if p.s[0] == '{' {
		p.s = p.s[1:]
		return p.row("}")
	}
	if p.s[0] == '\\' {
		if n := p.piece(); n != nil {
			return n
		}
		return &mathNode{kind: mathText}
	}
	_, w := utf8.DecodeRuneInString(p.s)
	n := mathLetter(p.s[:w])
	p.s = p.s[w:]
	return n
}

// script is the argument of _ or ^. The blanks between its signs are left out, those of a
// text are not.
func (p *mathParser) script() *mathNode {
	n := p.argument()
	n.reword(func(n *mathNode) string {
		if n.prose {
			return strings.ReplaceAll(strings.TrimSpace(n.text), " ", "\u00a0")
		}
		return n.text
	})
	return n
}

// reword gives n and all below it another text, and reports whether one of them changed.
func (n *mathNode) reword(text func(*mathNode) string) (changed bool) {
	if n == nil {
		return false
	}
	if s := text(n); s != n.text {
		n.text, changed = s, true
	}
	for _, k := range n.kids {
		changed = k.reword(text) || changed
	}
	if changed {
		n.mathDrawn = mathDrawn{} // it was drawn with the text before
	}
	return changed
}

// raw is the text of a group in braces, as it stands there.
func (p *mathParser) raw() string {
	p.s = strings.TrimLeft(p.s, " ")
	if !strings.HasPrefix(p.s, "{") {
		return ""
	}
	depth := 0
	for i := range len(p.s) {
		switch p.s[i] {
		case '{':
			depth++
		case '}':
			if depth--; depth == 0 {
				s := p.s[1:i]
				p.s = p.s[i+1:]
				return s
			}
		}
	}
	s := p.s[1:]
	p.s = ""
	return s
}

func (p *mathParser) piece() *mathNode {
	switch p.s[0] {
	case '{':
		p.s = p.s[1:]
		return p.row("}")
	case '\\':
		return p.known(p.command())
	case '&', '~':
		p.s = p.s[1:]
		return &mathNode{kind: mathText, text: " "}
	}
	if unicode.IsDigit(rune(p.s[0])) { // a number is one piece
		end := 1
		for end < len(p.s) && (p.s[end] >= '0' && p.s[end] <= '9' || (p.s[end] == '.' || p.s[end] == ',') && end+1 < len(p.s) && p.s[end+1] >= '0' && p.s[end+1] <= '9') {
			end++
		}
		n := &mathNode{kind: mathText, text: p.s[:end]}
		p.s = p.s[end:]
		return n
	}
	if rest, ok := strings.CutPrefix(p.s, ":="); ok {
		p.s = rest
		return &mathNode{kind: mathText, text: " := "}
	}
	_, w := utf8.DecodeRuneInString(p.s)
	n := mathLetter(p.s[:w])
	p.s = p.s[w:]
	return n
}

// mathLetter is one character of a formula, with a space around the signs that relate and
// connect.
func mathLetter(s string) *mathNode {
	switch s {
	case "-":
		s = " − "
	case "*":
		s = "∗"
	case "+", "=", "<", ">":
		s = " " + s + " "
	case ",", ";":
		s += " "
	case ":":
		s = " : "
	}
	return &mathNode{kind: mathText, text: s}
}

// command takes the command at the front and returns its name.
func (p *mathParser) command() string {
	end := 1
	for end < len(p.s) && (p.s[end] >= 'a' && p.s[end] <= 'z' || p.s[end] >= 'A' && p.s[end] <= 'Z') {
		end++
	}
	if end == 1 && len(p.s) > 1 { // \, \{ \\ and so on
		_, w := utf8.DecodeRuneInString(p.s[1:])
		end += w
	}
	name := p.s[1:end]
	p.s = p.s[end:]
	return name
}

// known is what a command stands for, nil for one that shows nothing.
func (p *mathParser) known(name string) *mathNode {
	if s, ok := mathSigns[name]; ok {
		return &mathNode{kind: mathText, text: s, big: s != "" && strings.Contains("∑∏⋃⋂⨁⨂", s)}
	}
	if s, ok := mathMarks[name]; ok {
		n := mathOf(mathAccent, p.argument())
		n.text = s
		return n
	}
	if n, ok := p.dressed(name); ok {
		return n
	}
	switch name {
	case "frac", "dfrac", "tfrac", "cfrac":
		return mathOf(mathFrac, p.argument(), p.argument())
	case "binom", "dbinom", "tbinom":
		n := &mathNode{kind: mathGrid, rows: [][]*mathNode{{p.argument()}, {p.argument()}}}
		return &mathNode{kind: mathFence, text: "(", shut: ")", kids: []*mathNode{n}}
	case "sqrt":
		degree := p.option()
		return mathOf(mathRoot, p.argument(), degree)
	case "text", "textbf", "textit", "textrm", "texttt", "mbox", "mathrm", "operatorname", "mathtt", "mathsf":
		limits := false
		if name == "operatorname" {
			p.s, limits = strings.CutPrefix(p.s, "*")
		}
		s := p.raw()
		if s == "" {
			return p.argument()
		}
		limits = limits || name == "operatorname" && mathLimits[s]
		return &mathNode{kind: mathText, text: strings.NewReplacer(`\,`, "", `\!`, "", `\_`, "_", `\ `, " ", `\%`, "%", `\&`, "&").Replace(s), word: name == "operatorname", big: limits, prose: true}
	case "mathbb", "mathcal", "mathscr", "mathfrak":
		return p.lettering(name)
	case "left":
		return p.fence()
	case "begin":
		return p.environment()
	case "\\":
		return &mathNode{kind: mathText, text: "  "}
	}
	if mathNames[name] {
		return &mathNode{kind: mathText, text: name, word: true, big: mathLimits[name]}
	}
	return &mathNode{kind: mathText, text: name}
}

// dressed are the commands that change how something looks or stands, and those that show
// nothing here.
func (p *mathParser) dressed(name string) (n *mathNode, known bool) {
	switch name {
	case "not":
		return p.struckOut(), true
	case "pmod":
		return mathOf(mathRow, &mathNode{kind: mathText, text: "\u00a0(mod "}, p.argument(), &mathNode{kind: mathText, text: ")"}), true
	case "textcolor":
		p.raw()
		return p.argument(), true
	case "color", "hspace", "vspace", "phantom", "vphantom", "hphantom":
		p.s = strings.TrimPrefix(p.s, "*")
		p.raw()
		return nil, true
	case "substack":
		n := &mathNode{kind: mathGrid, text: "matrix"}
		for row := range strings.SplitSeq(p.raw(), `\\`) {
			n.rows = append(n.rows, []*mathNode{parseMath(row)})
		}
		return n, true
	case "underbrace", "overbrace":
		return &mathNode{kind: mathBrace, text: strings.TrimSuffix(name, "brace"), kids: []*mathNode{p.argument()}}, true
	case "displaystyle", "textstyle":
		return nil, true
	case "mathbf", "boldsymbol", "bm", "mathit", "mathnormal", "boxed", "smash", "mathop", "mathrel", "mathbin":
		return p.argument(), true
	case "xrightarrow", "xleftarrow":
		below := p.option()
		above := p.argument()
		line := strings.Repeat("─", above.tight().w+1)
		arrow := &mathNode{kind: mathText, text: line + "→", big: true}
		if name == "xleftarrow" {
			arrow.text = "←" + line
		}
		// A space at the start of a row would be cut off, but for one that does not break.
		return mathOf(mathRow, &mathNode{kind: mathText, text: "\u00a0"}, mathOf(mathScript, arrow, below, above)), true
	case "overset", "stackrel", "underset":
		script, base := p.argument(), p.argument()
		on := &mathNode{kind: mathText, text: strings.TrimSpace(base.inline()), big: true, mathDrawn: mathDrawn{rowWork: base.rowWork}}
		if name == "underset" {
			return mathOf(mathScript, on, script, nil), true
		}
		return mathOf(mathScript, on, nil, script), true
	case "tag", "label":
		p.raw()
		return nil, true
	case "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr", "middle", "limits", "nolimits", "nonumber", "hline":
		return nil, true
	}
	return nil, false
}

// struckOut is the sign behind \not.
func (p *mathParser) struckOut() *mathNode {
	sign := ""
	if p.s = strings.TrimLeft(p.s, " "); strings.HasPrefix(p.s, `\`) {
		sign = p.command()
	} else if p.s != "" {
		_, w := utf8.DecodeRuneInString(p.s)
		sign, p.s = p.s[:w], p.s[w:]
	}
	if s, ok := mathNot[sign]; ok {
		return &mathNode{kind: mathText, text: s}
	}
	return &mathNode{kind: mathText, text: "¬" + cmp.Or(mathSigns[sign], sign)}
}

// option is what stands in [ ] behind a command, or nil.
func (p *mathParser) option() *mathNode {
	if rest, ok := strings.CutPrefix(p.s, "["); ok {
		if in, after, ok := strings.Cut(rest, "]"); ok {
			p.s = after
			return parseMath(in)
		}
	}
	return nil
}

// lettering are letters of another alphabet, as far as there are characters for them.
func (p *mathParser) lettering(name string) *mathNode {
	n := p.argument()
	if name == "mathbb" {
		n.reword(func(n *mathNode) string { return cmp.Or(mathDouble[n.text], n.text) })
	} else if len(n.kids) == 1 && n.kids[0].text == "L" || n.text == "L" {
		return &mathNode{kind: mathText, text: "ℒ"}
	}
	return n
}

// delimiter takes what stands behind \left or \right.
func (p *mathParser) delimiter() string {
	p.s = strings.TrimLeft(p.s, " ")
	if p.s == "" {
		return ""
	}
	if p.s[0] == '\\' {
		name := p.command()
		if s, ok := mathSigns[name]; ok {
			return strings.TrimSpace(s)
		}
		return name
	}
	_, w := utf8.DecodeRuneInString(p.s)
	s := p.s[:w]
	p.s = p.s[w:]
	if s == "." {
		return ""
	}
	return s
}

func (p *mathParser) fence() *mathNode {
	n := &mathNode{kind: mathFence, text: p.delimiter()}
	n.kids = []*mathNode{p.row("")}
	if rest, ok := strings.CutPrefix(p.s, `\right`); ok {
		p.s = rest
		n.shut = p.delimiter()
	}
	return n
}

// mathFences are the brackets that belong to an environment.
var mathFences = map[string][2]string{
	"pmatrix": {"(", ")"}, "bmatrix": {"[", "]"}, "Bmatrix": {"{", "}"}, "vmatrix": {"|", "|"}, "Vmatrix": {"‖", "‖"}, "cases": {"{", ""},
}

func (p *mathParser) environment() *mathNode {
	name := p.raw()
	if name == "array" {
		p.raw() // how its columns are aligned
	}
	grid := &mathNode{kind: mathGrid, text: strings.TrimSuffix(name, "*"), rows: [][]*mathNode{{}}}
	for p.s != "" {
		last := len(grid.rows) - 1
		before := len(p.s)
		grid.rows[last] = append(grid.rows[last], p.row("&"))
		if strings.HasPrefix(p.s, `\\`) {
			p.s = p.s[2:]
			grid.rows = append(grid.rows, nil)
			continue
		}
		if strings.HasPrefix(p.s, `\end`) {
			p.command()
			p.raw()
			break
		}
		if len(p.s) == before && p.s != "" {
			p.s = p.s[1:] // nothing that belongs here
		}
	}
	if last := len(grid.rows) - 1; last > 0 && len(grid.rows[last]) == 1 && len(grid.rows[last][0].kids) == 0 {
		grid.rows = grid.rows[:last]
	}
	if f, ok := mathFences[name]; ok {
		return &mathNode{kind: mathFence, text: f[0], shut: f[1], kids: []*mathNode{grid}}
	}
	return grid
}
