package ui

import (
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	// maxInlineMath bounds a formula within a text, so that two prices far apart are
	// none.
	maxInlineMath   = 300
	blanksTell      = 12 // so soon it shows whether "$ " begins a formula
	maxFormulaLines = 60
	formulaIndent   = 4
)

var (
	// mathMarksIn are what only a formula has.
	mathMarksIn = textutil.Lazily(`[\\^_=<>+]`)
	mathWord    = textutil.Lazily(`[\pL]{3,}`)
	// shellName is a variable, as in $HOME/bin/$NAME. An equation may begin with such a
	// name: $SSE = 2$.
	// The second letter tells $X_1, \dots$ from it.
	shellName = textutil.Lazily(`^[A-Z_][A-Z0-9][A-Z0-9_]+\s*[^\sA-Z0-9_=^\\{]`)
	// plainWord is a word of a text, and no name of a command such as \approx.
	plainWord = textutil.Lazily(`(?:^|[^\\\pL])\pL{2,}[\s.,;:)]`)
	mathName  = textutil.Lazily(`^\pL+\d*$`)
	// mathBare is a formula without a sign that only formulas have: (f(t), g(t)), a - b'.
	mathBare = textutil.Lazily(`^\(.*\)$|^[\pL\d]+'?\s*[-*/]\s*[\pL\d]+'?$`)
	// mathInBlanks tells a formula written as $ x^2 $ from two prices or two commands.
	mathInBlanks = textutil.Lazily(`\\[A-Za-z]|\^`)
	// mathBegins are the environments that are a formula without a dollar sign, too.
	mathBegins = textutil.Lazily(`^\\begin\{((?:equation|align|alignat|flalign|gather|multline|eqnarray)\*?)\}`)
)

// mathSpan finds a formula that begins s: $…$, $$…$$, \(…\) or \[…\]. A dollar sign is
// also money and the name of a variable, so what is between two of them has to look like
// mathematics.
func mathSpan(s string) (formula string, length int, ok bool) {
	open, shut := "", ""
	for _, d := range [][2]string{{"$$", "$$"}, {"$", "$"}, {`\(`, `\)`}, {`\[`, `\]`}} {
		if strings.HasPrefix(s, d[0]) {
			open, shut = d[0], d[1]
			break
		}
	}
	if open == "" {
		return "", 0, false
	}
	s = s[:min(len(s), len(open)+maxInlineMath+len(shut)+utf8.UTFMax)] // with the letter behind it
	at := strings.Index(s[len(open):], shut)
	for open == "$" && at > 0 && s[len(open)+at-1] == '\\' { // \$ is a sign of the formula
		next := strings.Index(s[len(open)+at+1:], shut)
		if next < 0 {
			return "", 0, false
		}
		at += 1 + next
	}
	if at <= 0 || at > maxInlineMath {
		return "", 0, false
	}
	formula, length = s[len(open):len(open)+at], len(open)+at+len(shut)
	if open != "$" {
		return formula, length, strings.TrimSpace(formula) != ""
	}
	if spaced := isSpaceByte(formula[0]); spaced != isSpaceByte(formula[at-1]) || spaced && !mathInBlanks.Get().MatchString(formula) || length < len(s) && s[length] >= '0' && s[length] <= '9' {
		return "", 0, false
	}
	if r, _ := utf8.DecodeRuneInString(s[length:]); at > 2 && isWordRune(r) { // $HOME$PATH
		return "", 0, false
	}
	return formula, length, looksLikeMath(formula)
}

func looksLikeMath(s string) bool {
	if shellName.Get().MatchString(s) {
		return false
	}
	return strings.Contains(s, `\`) || mathBare.Get().MatchString(s) || mathName.Get().MatchString(s) || !mathWord.Get().MatchString(s) || mathMarksIn.Get().MatchString(s) && !strings.Contains(s, " and ")
}

// mathMayOpen reports whether a formula may begin at the dollar sign in front of s and end
// in what is still to come. A number may also be a price, which the first word behind it
// tells.
func mathMayOpen(s string) bool {
	if len(s) > 1 && isSpaceByte(s[1]) {
		return len(s) < blanksTell || len(s) < maxInlineMath && mathInBlanks.Get().MatchString(s)
	}
	return len(s) == 1 || len(s) < maxInlineMath && !shellName.Get().MatchString(s[1:]) &&
		(s[1] < '0' || s[1] > '9' || !plainWord.Get().MatchString(s[1:]))
}

// formulaMayClose reports whether s has the beginning of a formula in \(…\) or \[…\] whose end is still
// to come.
func formulaMayClose(s string) bool {
	for _, d := range [][2]string{{`\(`, `\)`}, {`\[`, `\]`}} {
		rest := s[strings.LastIndex(s, d[1])+1:]
		if at := strings.Index(rest, d[0]); at >= 0 && len(rest)-at < maxInlineMath {
			return true
		}
	}
	return false
}

// math shows the formula at i in one row.
func (p *inlineParser) math(i int) (int, bool) {
	formula, n, ok := mathSpan(p.s[i:])
	if !ok {
		return 0, false
	}
	shown := p.s[i : i+n]
	if node := parseMath(formula); !node.tooMuch() {
		shown = strings.TrimSpace(node.inline())
		if p.page {
			p.b.addMath(shown, spanPlain, node)
			return i + n, true
		}
	}
	p.b.add(TermSafe(shown), spanPlain)
	return i + n, true
}

// opensFormula reports whether a line begins a formula that stands by itself.
func opensFormula(text string) bool {
	return strings.HasPrefix(text, "$$") || strings.HasPrefix(text, `\[`) || mathBegins.Get().MatchString(text)
}

// cutFormula takes the formula off the front of s, which opensFormula. closed is false before its end
// has come.
func cutFormula(s string) (formula, rest string, closed bool) {
	if begins := mathBegins.Get().FindStringSubmatch(s); begins != nil {
		end := `\end{` + begins[1] + "}"
		formula, rest, closed = strings.Cut(s, end)
		return formula + end, rest, closed
	}
	shut := "$$"
	if strings.HasPrefix(s, `\[`) {
		shut = `\]`
	}
	return strings.Cut(s[2:], shut)
}

// mathLine takes a line of a formula that stands by itself, and reports false for any other
// line.
func (m *markdownStream) mathLine(line string) (bool, error) {
	text := strings.TrimSpace(line)
	if len(m.formula) == 0 {
		if !opensFormula(text) {
			return false, nil
		}
		if err := m.flushPendingTable(); err != nil {
			return true, err
		}
	}
	m.formula = append(m.formula, line)
	all := strings.TrimSpace(strings.Join(m.formula, "\n"))
	formula, rest, closed := cutFormula(all)
	switch {
	case closed && len(m.formula) == 1 && strings.Trim(rest, " .,;:") != "": // the text goes on behind it
		m.formula = nil
		return false, nil
	case closed:
		node := parseMath(formula)
		if node.tooMuch() {
			return true, m.flushMath()
		}
		indent := len(m.formula[0]) - len(strings.TrimLeft(m.formula[0], " "))
		m.formula = nil
		return true, m.emitFormula(node, strings.TrimSpace(rest), indent)
	case text == "" || len(m.formula) >= maxFormulaLines:
		return true, m.flushMath()
	}
	return true, nil
}

// flushMath prints the lines of a formula that did not end, or that is too much to draw, as
// they are.
func (m *markdownStream) flushMath() error {
	lines := m.formula
	m.formula = nil
	for _, line := range lines {
		if err := m.beginBlock(blockParagraph); err != nil {
			return err
		}
		spans := []styledSpan{{text: strings.TrimSpace(line)}}
		if m.quoteDepth > 0 {
			spans[0].style |= spanItalic | spanDim
		}
		if err := m.emitWrappedSpans(spans, "", 0, "", 0); err != nil {
			return err
		}
	}
	return nil
}

// emitFormula shows a formula as it stands in a book, or in one row that wraps when it is
// wider than the terminal.
func (m *markdownStream) emitFormula(node *mathNode, after string, indent int) error {
	inList := m.lastBlock == blockList && indent > 0
	if err := m.beginBlock(blockCode); err != nil {
		return err
	}
	if inList {
		indent += formulaIndent
	} else {
		indent = formulaIndent
	}
	pad := strings.Repeat(" ", indent)
	box := node.box()
	if after != "" {
		box = beside(box, mathLine(after))
	}
	rows := box.rows
	if room := m.innerWidth() - indent; box.w > room {
		rows = nil
		lines := node.lines(room - uniseg.StringWidth(after))
		for i, b := range lines {
			if i > 0 && (!b.flat() || !lines[i-1].flat()) {
				rows = append(rows, "")
			}
			if i == len(lines)-1 && after != "" {
				b = beside(b, mathLine(after))
			}
			rows = append(rows, b.rows...)
		}
	}
	if rows == nil {
		return m.emitWrappedSpans([]styledSpan{{text: TermSafe(strings.TrimSpace(node.inline()) + after)}}, pad, indent, pad, indent)
	}
	for _, row := range rows {
		if err := m.emitCodeRow(pad + strings.TrimRight(TermSafe(row), " ")); err != nil {
			return err
		}
	}
	return nil
}
