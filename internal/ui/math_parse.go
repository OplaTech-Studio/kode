package ui

import (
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
)

type mathNode struct {
	kind       mathKind
	text, shut string
	kids       []*mathNode
	rows       [][]*mathNode
	word       bool // a name such as "log", with a space around it
	big        bool // a sum, a product and the like, with its limits above and below
}

func mathOf(kind mathKind, kids ...*mathNode) *mathNode { return &mathNode{kind: kind, kids: kids} }

const (
	maxMathBytes = 4096
	maxMathDepth = 60
)

type mathParser struct {
	s     string
	depth int
}

// parseMath reads a formula. What it does not know stays as the letters it is made of.
func parseMath(s string) *mathNode {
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
			below = p.argument()
		case p.s != "" && p.s[0] == '^' && (above == nil || above.kind == mathText && strings.Trim(above.text, "′") == ""):
			p.s = p.s[1:]
			if next := p.argument(); above != nil {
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
	switch name {
	case "frac", "dfrac", "tfrac", "cfrac":
		return mathOf(mathFrac, p.argument(), p.argument())
	case "binom":
		n := &mathNode{kind: mathGrid, rows: [][]*mathNode{{p.argument()}, {p.argument()}}}
		return &mathNode{kind: mathFence, text: "(", shut: ")", kids: []*mathNode{n}}
	case "sqrt":
		var degree *mathNode
		if rest, ok := strings.CutPrefix(p.s, "["); ok {
			if in, after, ok := strings.Cut(rest, "]"); ok {
				degree, p.s = parseMath(in), after
			}
		}
		return mathOf(mathRoot, p.argument(), degree)
	case "text", "textbf", "textit", "textrm", "texttt", "mbox", "mathrm", "operatorname", "mathtt", "mathsf":
		s := p.raw()
		if s == "" {
			return p.argument()
		}
		return &mathNode{kind: mathText, text: strings.NewReplacer(`\_`, "_", `\ `, " ", `\%`, "%", `\&`, "&").Replace(s), word: name == "operatorname"}
	case "mathbf", "boldsymbol", "bm", "mathit", "mathnormal", "displaystyle", "textstyle", "boxed", "underbrace", "overbrace", "phantom":
		if name == "displaystyle" || name == "textstyle" {
			return nil
		}
		return p.argument()
	case "mathbb", "mathcal", "mathscr", "mathfrak":
		return p.lettering(name)
	case "xrightarrow", "xleftarrow":
		var below *mathNode
		if rest, ok := strings.CutPrefix(p.s, "["); ok {
			if in, after, ok := strings.Cut(rest, "]"); ok {
				below, p.s = parseMath(in), after
			}
		}
		above := p.argument()
		line := strings.Repeat("─", above.tight().w+1)
		arrow := &mathNode{kind: mathText, text: line + "→", big: true}
		if name == "xleftarrow" {
			arrow.text = "←" + line
		}
		// A space at the start of a row would be cut off, but for one that does not break.
		return mathOf(mathRow, &mathNode{kind: mathText, text: "\u00a0"}, mathOf(mathScript, arrow, below, above))
	case "overset", "stackrel", "underset":
		script, base := p.argument(), p.argument()
		on := &mathNode{kind: mathText, text: strings.TrimSpace(base.inline()), big: true}
		if name == "underset" {
			return mathOf(mathScript, on, script, nil)
		}
		return mathOf(mathScript, on, nil, script)
	case "left":
		return p.fence()
	case "begin":
		return p.environment()
	case "tag", "label":
		p.raw()
		return nil
	case "big", "Big", "bigg", "Bigg", "bigl", "bigr", "Bigl", "Bigr", "middle", "limits", "nolimits", "nonumber", "hline":
		return nil
	case "\\":
		return &mathNode{kind: mathText, text: "  "}
	}
	if mathNames[name] {
		return &mathNode{kind: mathText, text: name, word: true, big: mathLimits[name]}
	}
	return &mathNode{kind: mathText, text: name}
}

// lettering are letters of another alphabet, as far as there are characters for them.
func (p *mathParser) lettering(name string) *mathNode {
	n := p.argument()
	if name == "mathbb" {
		var letters func(n *mathNode)
		letters = func(n *mathNode) {
			if s, ok := mathDouble[n.text]; ok {
				n.text = s
			}
			for _, k := range n.kids {
				if k != nil {
					letters(k)
				}
			}
		}
		letters(n)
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
