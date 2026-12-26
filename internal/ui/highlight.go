package ui

import (
	"strings"
	"unicode/utf8"
)

// codeLineScanner walks one line of code, carrying the language and the
// offset reached so far.
type codeLineScanner struct {
	lang string
	line string
	kw   map[string]bool
	i    int
}

// highlightCodeLine performs lightweight keyword/string/comment/number highlighting
// for common languages without external syntax libraries.
func highlightCodeLine(lang, line string) []styledSpan {
	sc := codeLineScanner{lang: lang, line: line, kw: keywordsForLang(lang)}
	var b spanBuilder
	for sc.i < len(sc.line) {
		sc.addNext(&b)
	}
	return b.spans()
}

// addNext adds the span of the token at the scanner's offset and moves past it.
func (sc *codeLineScanner) addNext(b *spanBuilder) {
	c := sc.line[sc.i]
	switch {
	case commentStarts(sc.lang, sc.line, sc.i):
		b.add(sc.line[sc.i:], spanDim)
		sc.i = len(sc.line)
	case c == '"' || c == '\'' || c == '`':
		sc.addQuoted(b)
	case isIdentStart(c):
		sc.addWord(b)
	case sc.numberStarts():
		sc.addNumber(b)
	default:
		sc.addRune(b)
	}
}

// addQuoted adds the string or rune literal at the offset, closed by its own
// quote when the line has one.
func (sc *codeLineScanner) addQuoted(b *spanBuilder) {
	j := sc.closingQuote(sc.line[sc.i])
	b.add(sc.line[sc.i:j], spanString)
	sc.i = j
}

// closingQuote is the offset just past the literal opened by q at the
// scanner's offset. A backslash escapes the next byte except in a raw backtick
// literal, and an unterminated literal ends with the line.
func (sc *codeLineScanner) closingQuote(q byte) int {
	j := sc.i + 1
	for j < len(sc.line) {
		if sc.line[j] == '\\' && q != '`' && j+1 < len(sc.line) {
			j += 2
			continue
		}
		if sc.line[j] == q {
			return j + 1
		}
		j++
	}
	return min(j, len(sc.line))
}

// addWord adds the word at the offset, as a keyword when the language has it.
func (sc *codeLineScanner) addWord(b *spanBuilder) {
	j := sc.i + 1
	for j < len(sc.line) && isIdentPart(sc.line[j]) {
		j++
	}
	word := sc.line[sc.i:j]
	st := spanPlain
	if sc.kw[word] {
		st = spanKeyword
	}
	b.add(word, st)
	sc.i = j
}

// numberStarts reports a digit at the offset that no word precedes.
func (sc *codeLineScanner) numberStarts() bool {
	c := sc.line[sc.i]
	if c < '0' || c > '9' {
		return false
	}
	return sc.i == 0 || !isIdentPart(sc.line[sc.i-1])
}

// addNumber adds the number literal at the offset.
func (sc *codeLineScanner) addNumber(b *spanBuilder) {
	j := sc.i + 1
	for j < len(sc.line) && isNumberPart(sc.line[j]) {
		j++
	}
	b.add(sc.line[sc.i:j], spanNumber)
	sc.i = j
}

// addRune adds the rune at the offset, whole.
func (sc *codeLineScanner) addRune(b *spanBuilder) {
	_, w := utf8.DecodeRuneInString(sc.line[sc.i:])
	b.add(sc.line[sc.i:sc.i+w], spanPlain)
	sc.i += w
}

// isNumberPart reports a byte a decimal or hex number literal goes on with.
func isNumberPart(b byte) bool {
	return (b >= '0' && b <= '9') || b == '.' || b == '_' || b == 'x' || b == 'X' ||
		(b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

// commentStarts reports whether a comment starts at line[i:]. In a shell it does
// so only at the start of a word: "$#" and "a#b" are none.
func commentStarts(lang, line string, i int) bool {
	prefix := lineCommentPrefix(lang)
	if prefix == "" || !strings.HasPrefix(line[i:], prefix) {
		return false
	}
	switch lang {
	case "sh", "bash", "zsh", "shell":
		return i == 0 || strings.IndexByte(" \t;|&()<>", line[i-1]) >= 0
	}
	return true
}

func lineCommentPrefix(lang string) string {
	switch lang {
	case "go", "golang", "js", "javascript", "ts", "typescript", "tsx", "jsx", "rs", "rust", "c", "cpp", "java":
		return "//"
	case "py", "python", "sh", "bash", "zsh", "shell", "yaml", "yml", "toml":
		return "#"
	case "sql":
		return "--"
	default:
		return ""
	}
}

var (
	goKeywords = map[string]bool{
		"break": true, "case": true, "chan": true, "const": true, "continue": true,
		"default": true, "defer": true, "else": true, "err": false, "fallthrough": true,
		"false": true, "for": true, "func": true, "go": true, "if": true, "import": true,
		"interface": true, "map": true, "nil": true, "package": true, "range": true,
		"return": true, "select": true, "struct": true, "switch": true, "true": true,
		"type": true, "var": true,
	}
	jsKeywords = map[string]bool{
		"async": true, "await": true, "break": true, "case": true, "catch": true,
		"class": true, "const": true, "continue": true, "default": true, "else": true,
		"export": true, "extends": true, "false": true, "finally": true, "for": true,
		"from": true, "function": true, "if": true, "import": true, "interface": true,
		"let": true, "new": true, "null": true, "return": true, "switch": true,
		"throw": true, "true": true, "try": true, "type": true, "undefined": true,
		"var": true, "while": true,
	}
	pyKeywords = map[string]bool{
		"and": true, "as": true, "assert": true, "async": true, "await": true,
		"break": true, "class": true, "continue": true, "def": true, "elif": true,
		"else": true, "except": true, "False": true, "finally": true, "for": true,
		"from": true, "if": true, "import": true, "in": true, "is": true, "lambda": true,
		"None": true, "not": true, "or": true, "pass": true, "raise": true,
		"return": true, "True": true, "try": true, "while": true, "with": true, "yield": true,
	}
	rustKeywords = map[string]bool{
		"as": true, "async": true, "await": true, "break": true, "const": true,
		"continue": true, "crate": true, "else": true, "enum": true, "false": true,
		"fn": true, "for": true, "if": true, "impl": true, "in": true, "let": true,
		"loop": true, "match": true, "mod": true, "move": true, "mut": true, "pub": true,
		"ref": true, "return": true, "self": true, "Self": true, "struct": true,
		"trait": true, "true": true, "type": true, "unsafe": true, "use": true,
		"where": true, "while": true,
	}
	shellKeywords = map[string]bool{
		"case": true, "do": true, "done": true, "elif": true, "else": true, "esac": true,
		"export": true, "fi": true, "for": true, "function": true, "if": true, "in": true,
		"local": true, "return": true, "set": true, "then": true, "until": true, "while": true,
	}
	sqlKeywords = map[string]bool{
		"SELECT": true, "FROM": true, "WHERE": true, "INSERT": true, "INTO": true,
		"VALUES": true, "UPDATE": true, "SET": true, "DELETE": true, "CREATE": true,
		"TABLE": true, "INDEX": true, "JOIN": true, "LEFT": true, "INNER": true,
		"ON": true, "AND": true, "OR": true, "NOT": true, "NULL": true, "ORDER": true,
		"BY": true, "GROUP": true, "LIMIT": true, "AS": true,
		"select": true, "from": true, "where": true, "insert": true, "into": true,
		"values": true, "update": true, "set": true, "delete": true, "create": true,
		"table": true, "index": true, "join": true, "on": true, "and": true, "or": true,
		"order": true, "by": true, "limit": true, "as": true,
	}
	jsonKeywords = map[string]bool{
		"true": true, "false": true, "null": true,
	}
)

func keywordsForLang(lang string) map[string]bool {
	switch lang {
	case "go", "golang":
		return goKeywords
	case "js", "javascript", "ts", "typescript", "tsx", "jsx":
		return jsKeywords
	case "py", "python":
		return pyKeywords
	case "rs", "rust":
		return rustKeywords
	case "sh", "bash", "zsh", "shell":
		return shellKeywords
	case "sql":
		return sqlKeywords
	case "json", "yaml", "yml":
		return jsonKeywords
	default:
		return nil
	}
}
