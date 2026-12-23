//go:build cgo

package codeindex

import (
	"context"
	"iter"
	"strings"
	"sync"

	tree_sitter_hcl "github.com/tree-sitter-grammars/tree-sitter-hcl/bindings/go"
	tree_sitter "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_bash "github.com/tree-sitter/tree-sitter-bash/bindings/go"
	tree_sitter_c "github.com/tree-sitter/tree-sitter-c/bindings/go"
	tree_sitter_go "github.com/tree-sitter/tree-sitter-go/bindings/go"
	tree_sitter_java "github.com/tree-sitter/tree-sitter-java/bindings/go"
	tree_sitter_javascript "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	tree_sitter_python "github.com/tree-sitter/tree-sitter-python/bindings/go"
	tree_sitter_rust "github.com/tree-sitter/tree-sitter-rust/bindings/go"
	tree_sitter_typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

var (
	langOnce  sync.Once
	languages map[string]*tree_sitter.Language
)

func loadLanguages() map[string]*tree_sitter.Language {
	langOnce.Do(func() {
		languages = map[string]*tree_sitter.Language{
			"go":         tree_sitter.NewLanguage(tree_sitter_go.Language()),
			"typescript": tree_sitter.NewLanguage(tree_sitter_typescript.LanguageTypescript()),
			"tsx":        tree_sitter.NewLanguage(tree_sitter_typescript.LanguageTSX()),
			"javascript": tree_sitter.NewLanguage(tree_sitter_javascript.Language()),
			"python":     tree_sitter.NewLanguage(tree_sitter_python.Language()),
			"rust":       tree_sitter.NewLanguage(tree_sitter_rust.Language()),
			"bash":       tree_sitter.NewLanguage(tree_sitter_bash.Language()),
			"java":       tree_sitter.NewLanguage(tree_sitter_java.Language()),
			"c":          tree_sitter.NewLanguage(tree_sitter_c.Language()),
			"hcl":        tree_sitter.NewLanguage(tree_sitter_hcl.Language()),
		}
	})
	return languages
}

func hasGrammar(lang string) bool { return loadLanguages()[lang] != nil }

func extractLanguageSymbols(ctx context.Context, lang string, src []byte) ([]SymbolOutline, error) {
	if lang == "c" && cppInHeader.Match(src) {
		lang = "cpp"
	}
	tsLang, ok := loadLanguages()[lang]
	if !ok || tsLang == nil {
		out, _ := regexOutline(lang, src)
		return out, nil
	}

	parser := tree_sitter.NewParser()
	defer parser.Close()

	if err := parser.SetLanguage(tsLang); err != nil {
		return nil, err
	}

	tree := parser.ParseWithOptions(
		func(offset int, _ tree_sitter.Point) []byte {
			if offset < 0 || offset >= len(src) {
				return nil
			}
			return src[offset:]
		},
		nil,
		&tree_sitter.ParseOptions{
			ProgressCallback: func(_ tree_sitter.ParseState) bool {
				return ctx.Err() != nil
			},
		},
	)
	if tree == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	defer tree.Close()

	root := tree.RootNode()
	if root == nil {
		return nil, nil
	}

	switch lang {
	case "go":
		return extractGoAST(root, src), nil
	case "typescript", "tsx", "javascript":
		return extractJSTSAST(root, src), nil
	case "python":
		return extractPythonAST(root, src, "", true), nil
	case "rust":
		return extractRustAST(root, src, "", true), nil
	case "bash":
		return extractBashAST(root, src), nil
	case "java":
		return extractJavaAST(root, src, ""), nil
	case "c":
		return extractCAST(root, src), nil
	case "hcl":
		return extractHCLAST(root, src), nil
	default:
		return nil, nil
	}
}

// namedChildren steps from child to child. NamedChild(i) counts from the first
// one each time, which took seconds for a file with 40,000 of them.
func namedChildren(n *tree_sitter.Node) iter.Seq2[int, *tree_sitter.Node] {
	return func(yield func(int, *tree_sitter.Node) bool) {
		cursor := n.Walk()
		defer cursor.Close()
		i := 0
		for more := cursor.GotoFirstChild(); more; more = cursor.GotoNextSibling() {
			if child := cursor.Node(); child.IsNamed() {
				if !yield(i, child) {
					return
				}
				i++
			}
		}
	}
}

func nodeLines(n *tree_sitter.Node) (int, int) {
	start := int(n.StartPosition().Row) + 1
	endPos := n.EndPosition()
	end := int(endPos.Row) + 1
	// Tree-sitter end position on a trailing newline sits at Column 0 of the next row.
	if endPos.Column == 0 && end > start {
		end--
	}
	return start, end
}

func headerBeforeBody(outer, decl *tree_sitter.Node, bodyField string, src []byte) string {
	startByte := outer.StartByte()
	endByte := decl.EndByte()
	if body := decl.ChildByFieldName(bodyField); body != nil && body.StartByte() > startByte {
		endByte = body.StartByte()
	}
	if int(startByte) >= len(src) || endByte <= startByte {
		return ""
	}
	raw := string(src[startByte:min(int(endByte), len(src))])
	if semi := strings.IndexByte(raw, '\n'); semi >= 0 && bodyField == "" {
		raw = raw[:semi]
	}
	return cleanOneLineSignature(strings.TrimSuffix(strings.TrimSpace(raw), ":"))
}

func extractGoAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for _, child := range namedChildren(root) {
		startLine, endLine := nodeLines(child)
		switch child.Kind() {
		case "function_declaration":
			nameNode := child.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			out = append(out, SymbolOutline{
				Name:      nameNode.Utf8Text(src),
				Kind:      "func",
				Signature: headerBeforeBody(child, child, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  true,
			})
		case "method_declaration":
			nameNode := child.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			recv := ""
			if rNode := child.ChildByFieldName("receiver"); rNode != nil {
				recv = strings.Trim(rNode.Utf8Text(src), "()")
				if fields := strings.Fields(recv); len(fields) > 0 {
					recv = fields[len(fields)-1]
				}
			}
			out = append(out, SymbolOutline{
				Name:      nameNode.Utf8Text(src),
				Kind:      "method",
				Receiver:  recv,
				Signature: headerBeforeBody(child, child, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  true,
			})
		case "type_declaration":
			for _, spec := range namedChildren(child) {
				if spec.Kind() != "type_spec" && spec.Kind() != "type_alias" {
					continue
				}
				nameNode := spec.ChildByFieldName("name")
				if nameNode == nil {
					continue
				}
				name := nameNode.Utf8Text(src)
				kind := "type"
				sig := "type " + name
				if typeNode := spec.ChildByFieldName("type"); typeNode != nil {
					switch typeNode.Kind() {
					case "struct_type":
						kind = "struct"
						sig = "type " + name + " struct"
					case "interface_type":
						kind = "interface"
						sig = "type " + name + " interface"
					default:
						sig = cleanOneLineSignature("type " + spec.Utf8Text(src))
					}
				}
				sLine, eLine := nodeLines(spec)
				if child.NamedChildCount() == 1 {
					sLine, eLine = startLine, endLine
				}
				out = append(out, SymbolOutline{
					Name:      name,
					Kind:      kind,
					Signature: sig,
					StartLine: sLine,
					EndLine:   eLine,
					TopLevel:  true,
				})
			}
		}
	}
	return out
}

func extractJSTSAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for _, outer := range namedChildren(root) {
		decl := outer
		if outer.Kind() == "export_statement" {
			if inner := outer.ChildByFieldName("declaration"); inner != nil {
				decl = inner
			}
		}
		startLine, endLine := nodeLines(outer)

		switch decl.Kind() {
		case "function_declaration", "generator_function_declaration", "function_signature":
			if nameNode := decl.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "func",
					Signature: headerBeforeBody(outer, decl, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  true,
				})
			}
		case "interface_declaration":
			if nameNode := decl.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "interface",
					Signature: headerBeforeBody(outer, decl, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  true,
				})
			}
		case "type_alias_declaration":
			if nameNode := decl.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "type",
					Signature: cleanOneLineSignature(outer.Utf8Text(src)),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  true,
				})
			}
		case "enum_declaration":
			if nameNode := decl.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "enum",
					Signature: headerBeforeBody(outer, decl, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  true,
				})
			}
		case "class_declaration", "abstract_class_declaration":
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			className := nameNode.Utf8Text(src)
			out = append(out, SymbolOutline{
				Name:      className,
				Kind:      "class",
				Signature: headerBeforeBody(outer, decl, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  true,
			})
			if body := decl.ChildByFieldName("body"); body != nil {
				for _, mem := range namedChildren(body) {
					switch mem.Kind() {
					case "method_definition", "abstract_method_signature":
						if mName := mem.ChildByFieldName("name"); mName != nil {
							ms, me := nodeLines(mem)
							out = append(out, SymbolOutline{
								Name:      mName.Utf8Text(src),
								Kind:      "method",
								Receiver:  className,
								Signature: headerBeforeBody(mem, mem, "body", src),
								StartLine: ms,
								EndLine:   me,
								TopLevel:  false,
							})
						}
					}
				}
			}
		case "lexical_declaration", "variable_declaration":
			whole := cleanOneLineSignature(outer.Utf8Text(src))
			for i, vd := range namedChildren(decl) {
				if vd.Kind() != "variable_declarator" {
					continue
				}
				nameNode := vd.ChildByFieldName("name")
				if nameNode == nil || nameNode.Kind() != "identifier" {
					continue
				}
				val := vd.ChildByFieldName("value")
				kind, sig := "const", whole
				if val != nil && (val.Kind() == "arrow_function" || val.Kind() == "function_expression") {
					kind = "func"
					from := vd
					if i == 0 {
						from = outer // with const or export
					}
					sig = headerBeforeBody(from, val, "body", src)
				}
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      kind,
					Signature: sig,
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  true,
				})
			}
		}
	}
	return out
}

func extractPythonAST(container *tree_sitter.Node, src []byte, parentClass string, topLevel bool) []SymbolOutline {
	var out []SymbolOutline
	for _, outer := range namedChildren(container) {
		decl := outer
		if outer.Kind() == "decorated_definition" {
			if inner := outer.ChildByFieldName("definition"); inner != nil {
				decl = inner
			}
		}
		startLine, endLine := nodeLines(outer)

		switch decl.Kind() {
		case "function_definition":
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			kind := "func"
			if parentClass != "" {
				kind = "method"
			}
			out = append(out, SymbolOutline{
				Name:      nameNode.Utf8Text(src),
				Kind:      kind,
				Receiver:  parentClass,
				Signature: headerBeforeBody(decl, decl, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  topLevel,
			})
		case "class_definition":
			nameNode := decl.ChildByFieldName("name")
			if nameNode == nil {
				continue
			}
			clsName := nameNode.Utf8Text(src)
			out = append(out, SymbolOutline{
				Name:      clsName,
				Kind:      "class",
				Signature: headerBeforeBody(decl, decl, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  topLevel,
			})
			if topLevel {
				if body := decl.ChildByFieldName("body"); body != nil {
					out = append(out, extractPythonAST(body, src, clsName, false)...)
				}
			}
		}
	}
	return out
}

func extractRustAST(container *tree_sitter.Node, src []byte, implTarget string, topLevel bool) []SymbolOutline {
	var out []SymbolOutline
	for _, child := range namedChildren(container) {
		startLine, endLine := nodeLines(child)

		switch child.Kind() {
		case "function_item", "function_signature_item":
			if nameNode := child.ChildByFieldName("name"); nameNode != nil {
				kind := "func"
				if implTarget != "" {
					kind = "method"
				}
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      kind,
					Receiver:  implTarget,
					Signature: headerBeforeBody(child, child, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  topLevel,
				})
			}
		case "struct_item":
			if nameNode := child.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "struct",
					Signature: headerBeforeBody(child, child, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  topLevel,
				})
			}
		case "enum_item":
			if nameNode := child.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "enum",
					Signature: headerBeforeBody(child, child, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  topLevel,
				})
			}
		case "trait_item":
			if nameNode := child.ChildByFieldName("name"); nameNode != nil {
				traitName := nameNode.Utf8Text(src)
				out = append(out, SymbolOutline{
					Name:      traitName,
					Kind:      "trait",
					Signature: headerBeforeBody(child, child, "body", src),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  topLevel,
				})
				if topLevel {
					if body := child.ChildByFieldName("body"); body != nil {
						out = append(out, extractRustAST(body, src, traitName, false)...)
					}
				}
			}
		case "impl_item":
			typeNode := child.ChildByFieldName("type")
			if typeNode == nil {
				continue
			}
			target := cleanOneLineSignature(typeNode.Utf8Text(src))
			if traitNode := child.ChildByFieldName("trait"); traitNode != nil {
				target = cleanOneLineSignature(traitNode.Utf8Text(src)) + " for " + target
			}
			out = append(out, SymbolOutline{
				Name:      target,
				Kind:      "impl",
				Signature: headerBeforeBody(child, child, "body", src),
				StartLine: startLine,
				EndLine:   endLine,
				TopLevel:  topLevel,
			})
			if topLevel {
				if body := child.ChildByFieldName("body"); body != nil {
					out = append(out, extractRustAST(body, src, target, false)...)
				}
			}
		case "type_item":
			if nameNode := child.ChildByFieldName("name"); nameNode != nil {
				out = append(out, SymbolOutline{
					Name:      nameNode.Utf8Text(src),
					Kind:      "type",
					Signature: cleanOneLineSignature(child.Utf8Text(src)),
					StartLine: startLine,
					EndLine:   endLine,
					TopLevel:  topLevel,
				})
			}
		}
	}
	return out
}

func extractBashAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for _, child := range namedChildren(root) {
		if child.Kind() != "function_definition" {
			continue
		}
		nameNode := child.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		startLine, endLine := nodeLines(child)
		out = append(out, SymbolOutline{
			Name:      nameNode.Utf8Text(src),
			Kind:      "func",
			Signature: headerBeforeBody(child, child, "body", src),
			StartLine: startLine,
			EndLine:   endLine,
			TopLevel:  true,
		})
	}
	return out
}
