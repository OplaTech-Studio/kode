package ui

import (
	"strings"
	"unicode/utf8"
)

// highlightCodeLine performs lightweight keyword/string/comment/number highlighting
// for common languages without external syntax libraries.
func highlightCodeLine(lang, line string) []styledSpan {
	kw := keywordsForLang(lang)

	var b spanBuilder
	i := 0
	for i < len(line) {
		if commentStarts(lang, line, i) {
			b.add(line[i:], spanDim)
			break
		}
		if line[i] == '"' || line[i] == '\'' || line[i] == '`' {
			q := line[i]
			j := i + 1
			for j < len(line) {
				if line[j] == '\\' && q != '`' && j+1 < len(line) {
					j += 2
					continue
				}
				if line[j] == q {
					j++
					break
				}
				j++
			}
			j = min(j, len(line))
			b.add(line[i:j], spanString)
			i = j
			continue
		}
		if isIdentStart(line[i]) {
			j := i + 1
			for j < len(line) && isIdentPart(line[j]) {
				j++
			}
			word := line[i:j]
			if kw[word] {
				b.add(word, spanKeyword)
			} else {
				b.add(word, spanPlain)
			}
			i = j
			continue
		}
		if line[i] >= '0' && line[i] <= '9' && (i == 0 || !isIdentPart(line[i-1])) {
			j := i + 1
			for j < len(line) && ((line[j] >= '0' && line[j] <= '9') || line[j] == '.' || line[j] == '_' || line[j] == 'x' || line[j] == 'X' || (line[j] >= 'a' && line[j] <= 'f') || (line[j] >= 'A' && line[j] <= 'F')) {
				j++
			}
			b.add(line[i:j], spanNumber)
			i = j
			continue
		}
		_, w := utf8.DecodeRuneInString(line[i:])
		b.add(line[i:i+w], spanPlain)
		i += w
	}
	return b.spans()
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
