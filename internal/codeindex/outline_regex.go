package codeindex

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// The languages here have no grammar in the binary: C#, C++, Kotlin, PHP and
// Ruby would add 2 to 5.5 MB each and Swift publishes none for Go. Without cgo
// the same goes for C, Java and HCL. Declarations are found line by line, and
// where one ends by its indentation.
// ponytail: declarations inside block comments and here-documents are listed
// too, and a file with no indentation has no nesting; a grammar per language is
// the way out if either starts to matter.

// declarationPatterns finds the declarations of a language. The groups named
// kind and name are what they say; without a kind it is a function.
type declarationPatterns struct {
	types, funcs *regexp.Regexp
}

const (
	reMods = `(?:(?:abstract|actual|annotation|async|class|companion|const|constexpr|convenience|data|dynamic|enum|expect|explicit|extern|external|file|fileprivate|final|friend|fun|indirect|infix|inline|inner|internal|isolated|lateinit|module_function|mutating|new|nonisolated|nonmutating|noinline|open|operator|override|package|partial|prefix|postfix|private|private_class_method|protected|public|readonly|record|ref|required|sealed|static|strictfp|suspend|synchronized|tailrec|typedef|unsafe|value|virtual|weak)(?:\([a-z]+\))?\s+)*`
	reAttr = `(?:@[\w.]+(?:\([^)]*\))?\s+)*`
	// A function of the C family: words of a type, the name, a parenthesis.
	reCFunc = `^\s*` + reAttr + `(?:template\s*<.*>\s*)?(?P<type>(?:[\w:<>,.*&\[\]?]+\s+)*)[*&]*(?P<name>(?:[\w.]+(?:<[^()]*>)?::)*~?\w+|operator\s*[^\s\w(]+)(?:<[^()]*>)?\s*\(`
)

var declarationsOf = sync.OnceValue(func() map[string]declarationPatterns {
	compile := func(types, funcs string) declarationPatterns {
		return declarationPatterns{regexp.MustCompile(types), regexp.MustCompile(funcs)}
	}
	cpp := compile(`^\s*(?:template\s*<.*>\s*)?(?:typedef\s+)?(?P<kind>class|struct|union|enum)\s+(?:class\s+|struct\s+)?(?:\[\[[^\]]*\]\]\s*)?(?:[A-Z][A-Z0-9_]+\s+)?(?P<name>[A-Za-z_][\w:]*)\s*(?:final\s*)?(?::[^:;]*)?(?:\{.*)?$`, reCFunc)
	return map[string]declarationPatterns{
		"c":      cpp,
		"cpp":    cpp,
		"java":   compile(`^\s*`+reAttr+reMods+`(?P<kind>class|interface|enum|record|@interface)\s+(?P<name>\w+)`, reCFunc),
		"csharp": compile(`^\s*`+reMods+`(?P<kind>class|interface|struct|enum|record)\s+(?P<name>\w+)`, reCFunc),
		"kotlin": compile(`^\s*`+reAttr+reMods+`(?P<kind>class|interface|object)\s+(?P<name>\w+)`,
			`^\s*`+reAttr+reMods+`fun\s+(?:<[^>]*>\s+)?(?:[\w<>?,.* ]+\.)?(?P<name>\w+|`+"`[^`]+`"+`)\s*\(`),
		"swift": compile(`^\s*`+reAttr+reMods+`(?P<kind>class|struct|enum|protocol|extension|actor)\s+(?P<name>[A-Z_][\w.]*)`,
			`^\s*`+reAttr+reMods+`(?:func\s+(?P<name>\w+|[^\s\w(]+)|(?P<init>init)[?!]?)\s*(?:<[^(]*>)?\s*\(`),
		"php": compile(`(?i)^\s*`+reMods+`(?P<kind>class|interface|trait|enum)\s+(?P<name>\w+)`,
			`(?i)^\s*`+reMods+`function\s+&?\s*(?P<name>\w+)\s*\(`),
		"ruby": compile(`^\s*(?P<kind>class|module)\s+(?P<name>[A-Z][\w:]*)`,
			`^\s*`+reMods+`def\s+(?P<name>(?:self\.)?(?:\w+[?!=]?|[^\s\w(]+))`),
		"hcl": compile(`^(?P<kind>\w+)(?P<name>(?:\s+"[^"]*")*)\s*\{`, `$^`),
	}
})

// notACall are words that a line of code starts with and a declaration of the
// C family does not, whether as its type or as its name.
var notACall = strings.Fields("await case catch co_await co_return co_yield defer defined delete do else fixed for foreach goto if lock new nameof return sizeof static_assert switch throw typeof using when while yield")

// lineDeclaration is a declaration and how far its first line is indented.
type lineDeclaration struct {
	SymbolOutline
	indent int
	isType bool
}

// regexOutline is false for a language it has no patterns for.
func regexOutline(lang string, src []byte) ([]SymbolOutline, bool) {
	patterns, ok := declarationsOf()[lang]
	if !ok {
		return nil, false
	}
	lines := strings.Split(string(src), "\n")
	var found []lineDeclaration
	for i, line := range lines {
		if d, ok := patterns.match(lang, line); ok {
			d.StartLine = i + 1
			found = append(found, d)
		}
	}

	var out []SymbolOutline
	var open []lineDeclaration // the declarations around the current one
	for i, d := range found {
		for len(open) > 0 && open[len(open)-1].EndLine < d.StartLine {
			open = open[:len(open)-1]
		}
		d.TopLevel = len(open) == 0
		if !d.TopLevel {
			parent := open[len(open)-1]
			if !parent.isType || lang == "hcl" {
				continue // code or a nested block, whatever it looks like
			}
			if !d.isType {
				d.Kind, d.Receiver = "method", parent.Name
			}
		}
		if isCFamily(lang) && !d.isType && !declaresCFunction(&d) {
			continue
		}
		limit := len(lines)
		for _, next := range found[i+1:] {
			if next.indent <= d.indent {
				limit = next.StartLine - 1
				break
			}
		}
		d.EndLine = declarationEnd(lines[:limit], d.StartLine, d.indent)
		d.Signature = declarationHeader(lines[d.StartLine-1 : d.EndLine])
		open = append(open, d)
		out = append(out, d.SymbolOutline)
	}
	return out, true
}

func isCFamily(lang string) bool {
	return slices.Contains([]string{"c", "cpp", "csharp", "java"}, lang)
}

// match returns the declaration that line starts, if any. For the C family it
// may still be a call; Signature holds its type words until that is settled.
func (p declarationPatterns) match(lang, line string) (lineDeclaration, bool) {
	text := strings.TrimLeft(line, " \t")
	d := lineDeclaration{indent: indentWidth(line[:len(line)-len(text)])}
	if text == "" || strings.HasPrefix(text, "//") || text[0] == '*' || text[0] == '#' || strings.HasPrefix(text, "/*") {
		return d, false
	}
	groups := func(re *regexp.Regexp) map[string]string {
		m := re.FindStringSubmatch(line)
		if m == nil {
			return nil
		}
		byName := make(map[string]string)
		for i, name := range re.SubexpNames() {
			byName[name] = m[i]
		}
		return byName
	}
	if g := groups(p.types); g != nil {
		d.isType, d.Kind, d.Name = true, strings.ToLower(g["kind"]), g["name"]
		if lang == "hcl" {
			d.Name = hclBlockName(d.Kind, g["name"])
		}
		return d, true
	}
	if g := groups(p.funcs); g != nil {
		d.Kind, d.Name, d.Signature = "func", g["name"]+g["init"], g["type"]
		return d, true
	}
	return d, false
}

// declaresCFunction tells a declaration from a call or a statement: it has a
// type before its name, or is a constructor. A C++ definition outside of its
// class ("void Store::load()") becomes a method of it.
func declaresCFunction(d *lineDeclaration) bool {
	words := strings.Fields(d.Signature)
	if slices.Contains(notACall, d.Name) || len(words) > 0 && slices.Contains(notACall, words[0]) {
		return false
	}
	scope := d.Receiver
	if i := strings.LastIndex(d.Name, "::"); i >= 0 {
		scope = d.Name[:i]
		d.Kind, d.Receiver, d.Name = "method", scope, d.Name[i+2:]
	}
	class := scope[strings.LastIndex(scope, ":")+1:]
	class, _, _ = strings.Cut(class, "<")
	return len(words) > 0 || class != "" && strings.TrimPrefix(d.Name, "~") == class
}

// hclBlockName joins the labels of a block; one without any goes by its type.
func hclBlockName(kind, labels string) string {
	if name := strings.Join(strings.Fields(strings.ReplaceAll(labels, `"`, " ")), "."); name != "" {
		return name
	}
	return kind
}

func indentWidth(space string) int {
	return len(space) + 3*strings.Count(space, "\t")
}

// declarationEnd returns the last line of the declaration at line start: the
// one that closes it at its own indentation, or start when no body follows.
func declarationEnd(lines []string, start, indent int) int {
	first := strings.TrimRight(lines[start-1], " \t")
	if strings.HasSuffix(first, "}") || strings.HasSuffix(first, ";") || strings.HasSuffix(first, "; end") {
		return start
	}
	body := strings.HasSuffix(first, "{") || strings.HasSuffix(first, "(") || strings.HasSuffix(first, ",")
	last := start
	for i, line := range lines[start:] {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		at := indentWidth(line[:strings.Index(line, text)])
		switch {
		case at > indent:
			body = true
		case text[0] == '}' || text == "end" || strings.HasPrefix(text, "end ") || strings.HasPrefix(text, "end."):
			if at == indent {
				return start + i + 1
			}
			return last
		case text[0] == '{' || text[0] == ')':
			body = true
		case !body:
			return start
		}
		last = start + i + 1
	}
	return last
}

// declarationHeader is the declaration up to its body, on one line.
func declarationHeader(lines []string) string {
	var b strings.Builder
	depth := 0
	for _, line := range lines[:min(len(lines), 12)] {
		b.WriteString(line + " ")
		depth += strings.Count(line, "(") - strings.Count(line, ")")
		if depth <= 0 {
			break
		}
	}
	header, _, _ := strings.Cut(b.String(), "{")
	return strings.TrimRight(cleanOneLineSignature(header), "; ")
}
