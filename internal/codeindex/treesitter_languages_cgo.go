//go:build cgo

package codeindex

import (
	"regexp"
	"strings"

	tree_sitter "github.com/tree-sitter/go-tree-sitter"
)

// cppInHeader finds what only C++ writes. A header named .h can be either.
var cppInHeader = regexp.MustCompile(`(?m)^\s*(?:class\s+\w|namespace\b|template\s*<|(?:public|private|protected):)`)

// declared is the outline of decl, whose signature starts at from.
func declared(from uint, decl *tree_sitter.Node, name, kind string, src []byte) SymbolOutline {
	to := decl.EndByte()
	if body := decl.ChildByFieldName("body"); body != nil {
		to = body.StartByte()
	}
	start, end := nodeLines(decl)
	return SymbolOutline{
		Name: name, Kind: kind, StartLine: start, EndLine: end, TopLevel: true,
		Signature: strings.TrimSuffix(cleanOneLineSignature(string(src[from:max(from, to)])), ";"),
	}
}

// javaDeclarations are the declarations an outline of Java lists, by what it
// calls them.
var javaDeclarations = map[string]string{
	"class_declaration":                   "class",
	"interface_declaration":               "interface",
	"enum_declaration":                    "enum",
	"record_declaration":                  "record",
	"annotation_type_declaration":         "annotation",
	"method_declaration":                  "method",
	"constructor_declaration":             "method",
	"compact_constructor_declaration":     "method",
	"annotation_type_element_declaration": "method",
}

func extractJavaAST(container *tree_sitter.Node, src []byte, class string) []SymbolOutline {
	var out []SymbolOutline
	for i := range container.NamedChildCount() {
		decl := container.NamedChild(i)
		if decl.Kind() == "enum_body_declarations" {
			out = append(out, extractJavaAST(decl, src, class)...)
			continue
		}
		kind, name := javaDeclarations[decl.Kind()], decl.ChildByFieldName("name")
		if kind == "" || name == nil {
			continue
		}
		sym := declared(afterAnnotations(decl), decl, name.Utf8Text(src), kind, src)
		sym.TopLevel = class == ""
		if kind == "method" {
			sym.Receiver = class
		}
		out = append(out, sym)
		if body := decl.ChildByFieldName("body"); body != nil && kind != "method" {
			out = append(out, extractJavaAST(body, src, sym.Name)...)
		}
	}
	return out
}

// afterAnnotations is where a Java declaration starts without its annotations,
// which can be longer than all the rest.
func afterAnnotations(decl *tree_sitter.Node) uint {
	from := decl.StartByte()
	if modifiers := decl.NamedChild(0); modifiers != nil && modifiers.Kind() == "modifiers" {
		for i := range modifiers.NamedChildCount() {
			from = modifiers.NamedChild(i).EndByte() // only annotations are named
		}
	}
	return from
}

func extractCAST(container *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for i := range container.NamedChildCount() {
		decl := container.NamedChild(i)
		name, kind := "", ""
		switch decl.Kind() {
		case "preproc_ifdef", "preproc_if", "preproc_elif", "preproc_else", "declaration_list":
			out = append(out, extractCAST(decl, src)...)
		case "linkage_specification": // extern "C" { ... }
			if body := decl.ChildByFieldName("body"); body != nil {
				out = append(out, extractCAST(body, src)...)
			}
		case "function_definition", "declaration":
			if fn := cFunctionName(decl, src); fn != "" {
				name, kind = fn, "func"
			} else {
				name, kind = cTypeWithBody(decl.ChildByFieldName("type"), src)
			}
		case "struct_specifier", "union_specifier", "enum_specifier":
			name, kind = cTypeWithBody(decl, src)
		case "type_definition":
			_, kind = cTypeWithBody(decl.ChildByFieldName("type"), src)
			if kind == "" {
				kind = "type"
			}
			name = cTypedefName(decl, src)
		case "preproc_function_def":
			if n, params := decl.ChildByFieldName("name"), decl.ChildByFieldName("parameters"); n != nil && params != nil {
				out = append(out, declared(decl.StartByte(), decl, n.Utf8Text(src), "macro", src))
				out[len(out)-1].Signature = "#define " + n.Utf8Text(src) + params.Utf8Text(src)
			}
		}
		if name == "" {
			continue
		}
		sym := declared(decl.StartByte(), decl, name, kind, src)
		if kind != "func" && kind != "type" {
			sym.Signature = kind + " " + name
		}
		out = append(out, sym)
	}
	return out
}

// cTypeWithBody names a struct, union or enum that lists its members: one
// without is only mentioned. The name is "" for an anonymous one.
func cTypeWithBody(spec *tree_sitter.Node, src []byte) (name, kind string) {
	if spec == nil || spec.ChildByFieldName("body") == nil {
		return "", ""
	}
	kind, isType := strings.CutSuffix(spec.Kind(), "_specifier")
	if !isType {
		return "", ""
	}
	if n := spec.ChildByFieldName("name"); n != nil {
		name = n.Utf8Text(src)
	}
	return name, kind
}

// cTypedefName follows the declarators of a typedef to the name inside.
func cTypedefName(decl *tree_sitter.Node, src []byte) string {
	n := decl.ChildByFieldName("declarator")
	for n != nil && n.Kind() != "type_identifier" && n.Kind() != "primitive_type" {
		inner := n.ChildByFieldName("declarator")
		if inner == nil && n.NamedChildCount() > 0 {
			inner = n.NamedChild(n.NamedChildCount() - 1) // in parentheses
		}
		n = inner
	}
	if n == nil {
		return ""
	}
	return n.Utf8Text(src)
}

// cFunctionName is the name of the function decl defines or announces, and ""
// for anything else, such as a pointer to a function.
func cFunctionName(decl *tree_sitter.Node, src []byte) string {
	n := decl.ChildByFieldName("declarator")
	for n != nil && n.Kind() == "pointer_declarator" {
		n = n.ChildByFieldName("declarator")
	}
	if n == nil || n.Kind() != "function_declarator" {
		return ""
	}
	if n = n.ChildByFieldName("declarator"); n == nil || n.Kind() != "identifier" {
		return ""
	}
	return n.Utf8Text(src)
}

func extractHCLAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for i := range root.NamedChildCount() {
		body := root.NamedChild(i)
		if body.Kind() != "body" {
			continue
		}
		for j := range body.NamedChildCount() {
			block := body.NamedChild(j)
			if block.Kind() != "block" {
				continue
			}
			kind, labels := "", ""
			for k := range block.NamedChildCount() {
				switch part := block.NamedChild(k); {
				case kind == "":
					kind = part.Utf8Text(src)
				case part.Kind() == "string_lit" || part.Kind() == "identifier":
					labels += " " + part.Utf8Text(src)
				}
			}
			start, end := nodeLines(block)
			out = append(out, SymbolOutline{
				Name: hclBlockName(kind, labels), Kind: kind, Signature: kind + labels, StartLine: start, EndLine: end, TopLevel: true,
			})
		}
	}
	return out
}
