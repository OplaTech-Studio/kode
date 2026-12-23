//go:build !cgo

package codeindex

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
)

var (
	fallbackFuncRe     = regexp.MustCompile(`^\s*(?:export\s+)?(?:pub\s+)?(?:async\s+)?(?:fn|func|function|def)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	fallbackClassRe    = regexp.MustCompile(`^\s*(?:export\s+)?(?:pub\s+)?(class|interface|struct|enum|trait)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	fallbackConstRe    = regexp.MustCompile(`^\s*(?:export\s+)?const\s+([A-Za-z_][A-Za-z0-9_]*)\s*=`)
	fallbackTSMethodRe = regexp.MustCompile(`^[ \t]+(?:public\s+|private\s+|protected\s+|static\s+|async\s+)*([A-Za-z_][A-Za-z0-9_]*)\s*\([^;]*\{\s*$`)
	fallbackBashRe     = regexp.MustCompile(`^\s*(?:function\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*\(\)\s*\{`)
)

func hasGrammar(string) bool { return false }

func extractLanguageSymbols(_ context.Context, lang string, src []byte) ([]SymbolOutline, error) {
	if lang == "go" {
		return extractGoStdlibAST(src), nil
	}
	if out, ok := regexOutline(lang, src); ok {
		return out, nil
	}

	lines := strings.Split(string(src), "\n")
	var out []SymbolOutline
	for idx, line := range lines {
		lineNo := idx + 1
		if lang == "sql" {
			if kind, name := parseSQLDDLHeader(line); name != "" {
				out = append(out, SymbolOutline{
					Name:      name,
					Kind:      kind,
					Signature: cleanOneLineSignature(line),
					StartLine: lineNo,
					EndLine:   lineNo,
					TopLevel:  true,
				})
			}
			continue
		}
		if lang == "bash" {
			if m := fallbackBashRe.FindStringSubmatch(line); len(m) == 2 {
				out = append(out, SymbolOutline{
					Name:      m[1],
					Kind:      "func",
					Signature: cleanOneLineSignature(line),
					StartLine: lineNo,
					EndLine:   lineNo,
					TopLevel:  true,
				})
			}
			continue
		}
		if m := fallbackClassRe.FindStringSubmatch(line); len(m) == 3 {
			out = append(out, SymbolOutline{
				Name:      m[2],
				Kind:      strings.ToLower(m[1]),
				Signature: cleanOneLineSignature(line),
				StartLine: lineNo,
				EndLine:   lineNo,
				TopLevel:  !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t"),
			})
			continue
		}
		if m := fallbackFuncRe.FindStringSubmatch(line); len(m) == 2 {
			out = append(out, SymbolOutline{
				Name:      m[1],
				Kind:      "func",
				Signature: cleanOneLineSignature(line),
				StartLine: lineNo,
				EndLine:   lineNo,
				TopLevel:  !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t"),
			})
			continue
		}
		if m := fallbackConstRe.FindStringSubmatch(line); len(m) == 2 {
			out = append(out, SymbolOutline{
				Name:      m[1],
				Kind:      "const",
				Signature: cleanOneLineSignature(line),
				StartLine: lineNo,
				EndLine:   lineNo,
				TopLevel:  true,
			})
			continue
		}
		if (lang == "typescript" || lang == "tsx" || lang == "javascript") && fallbackTSMethodRe.MatchString(line) {
			m := fallbackTSMethodRe.FindStringSubmatch(line)
			if len(m) == 2 && m[1] != "if" && m[1] != "for" && m[1] != "while" && m[1] != "switch" && m[1] != "catch" {
				out = append(out, SymbolOutline{
					Name:      m[1],
					Kind:      "method",
					Signature: cleanOneLineSignature(line),
					StartLine: lineNo,
					EndLine:   lineNo,
					TopLevel:  false,
				})
			}
		}
	}
	return spanToNextSymbol(out, len(lines)), nil
}

// spanToNextSymbol gives line-only regex symbols real extents: a top-level
// symbol ends on the line before the next top-level symbol (or at the end of
// the file), and a nested one before the next symbol inside its parent. A
// nested func inside a class becomes that class's method.
func spanToNextSymbol(syms []SymbolOutline, totalLines int) []SymbolOutline {
	parent := -1
	for i := range syms {
		if syms[i].TopLevel {
			parent = i
			syms[i].EndLine = totalLines
			for j := i + 1; j < len(syms); j++ {
				if syms[j].TopLevel {
					syms[i].EndLine = syms[j].StartLine - 1
					break
				}
			}
			continue
		}
		end := totalLines
		if parent >= 0 {
			end = syms[parent].EndLine
			if syms[parent].Kind == "class" && syms[i].Kind == "func" {
				syms[i].Kind = "method"
			}
			if syms[i].Kind == "method" && syms[i].Receiver == "" {
				syms[i].Receiver = syms[parent].Name
			}
		}
		if i+1 < len(syms) {
			end = min(end, syms[i+1].StartLine-1)
		}
		syms[i].EndLine = max(syms[i].StartLine, end)
	}
	return syms
}

func extractGoStdlibAST(src []byte) []SymbolOutline {
	fset := token.NewFileSet()
	// On a syntax error go/parser still returns the declarations it parsed.
	file, _ := parser.ParseFile(fset, "src.go", src, 0)
	if file == nil {
		return nil
	}
	var out []SymbolOutline
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			kind := "func"
			if d.Recv != nil {
				kind = "method"
			}
			sigStart := fset.Position(d.Pos()).Offset
			sigEnd := fset.Position(d.End()).Offset
			if d.Body != nil {
				sigEnd = fset.Position(d.Body.Pos()).Offset
			}
			sig := kind + " " + d.Name.Name
			if sigStart >= 0 && sigEnd >= sigStart && sigEnd <= len(src) {
				sig = cleanOneLineSignature(string(src[sigStart:sigEnd]))
			}
			out = append(out, SymbolOutline{
				Name:      d.Name.Name,
				Kind:      kind,
				Signature: sig,
				StartLine: start,
				EndLine:   end,
				TopLevel:  true,
			})
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, sp := range d.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if !ok {
					continue
				}
				kind := "type"
				switch ts.Type.(type) {
				case *ast.StructType:
					kind = "struct"
				case *ast.InterfaceType:
					kind = "interface"
				}
				out = append(out, SymbolOutline{
					Name:      ts.Name.Name,
					Kind:      kind,
					Signature: "type " + ts.Name.Name + " " + kind,
					StartLine: fset.Position(ts.Pos()).Line,
					EndLine:   fset.Position(ts.End()).Line,
					TopLevel:  true,
				})
			}
		}
	}
	return out
}
