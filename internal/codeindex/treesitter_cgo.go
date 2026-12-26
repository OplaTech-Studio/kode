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

// astItem is one node an outline looks at, with the lines it spans.
type astItem struct {
	node       *tree_sitter.Node
	start, end int
}

// atItem reads the lines of node once for whichever step outlines it.
func atItem(node *tree_sitter.Node) astItem {
	start, end := nodeLines(node)
	return astItem{node: node, start: start, end: end}
}

func extractGoAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for _, child := range namedChildren(root) {
		out = appendGoDecl(out, atItem(child), src)
	}
	return out
}

// appendGoDecl adds what one declaration at the top level of a Go file
// stands for: a function or a method, or each spec of a type declaration.
func appendGoDecl(out []SymbolOutline, it astItem, src []byte) []SymbolOutline {
	switch it.node.Kind() {
	case "function_declaration":
		return appendGoFunc(out, it, "func", src)
	case "method_declaration":
		return appendGoFunc(out, it, "method", src)
	case "type_declaration":
		return appendGoTypeSpecs(out, it, src)
	}
	return out
}

// appendGoFunc adds the outline of a function or a method declaration, kind
// naming which; a method takes the type its receiver names.
func appendGoFunc(out []SymbolOutline, it astItem, kind string, src []byte) []SymbolOutline {
	nameNode := it.node.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	sym := SymbolOutline{
		Name:      nameNode.Utf8Text(src),
		Kind:      kind,
		Signature: headerBeforeBody(it.node, it.node, "body", src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  true,
	}
	if kind == "method" {
		sym.Receiver = goMethodReceiver(it.node, src)
	}
	return append(out, sym)
}

// goMethodReceiver is the type a method is declared on: the last field of
// the receiver it names, without the parentheses around it.
func goMethodReceiver(child *tree_sitter.Node, src []byte) string {
	rNode := child.ChildByFieldName("receiver")
	if rNode == nil {
		return ""
	}
	recv := strings.Trim(rNode.Utf8Text(src), "()")
	if fields := strings.Fields(recv); len(fields) > 0 {
		return fields[len(fields)-1]
	}
	return recv
}

// appendGoTypeSpecs adds the outline of each spec of a type declaration; a
// declaration of one spec spans the lines of the declaration itself.
func appendGoTypeSpecs(out []SymbolOutline, it astItem, src []byte) []SymbolOutline {
	for _, spec := range namedChildren(it.node) {
		if spec.Kind() != "type_spec" && spec.Kind() != "type_alias" {
			continue
		}
		nameNode := spec.ChildByFieldName("name")
		if nameNode == nil {
			continue
		}
		sym := goTypeSpec(spec, nameNode.Utf8Text(src), src)
		if it.node.NamedChildCount() == 1 {
			sym.StartLine, sym.EndLine = it.start, it.end
		}
		out = append(out, sym)
	}
	return out
}

// goTypeSpec is the outline of one type spec named name: a struct or an
// interface by its type, and anything else as the spec reads.
func goTypeSpec(spec *tree_sitter.Node, name string, src []byte) SymbolOutline {
	kind, sig := "type", "type "+name
	if typeNode := spec.ChildByFieldName("type"); typeNode != nil {
		switch typeNode.Kind() {
		case "struct_type":
			kind, sig = "struct", "type "+name+" struct"
		case "interface_type":
			kind, sig = "interface", "type "+name+" interface"
		default:
			sig = cleanOneLineSignature("type " + spec.Utf8Text(src))
		}
	}
	start, end := nodeLines(spec)
	return SymbolOutline{Name: name, Kind: kind, Signature: sig, StartLine: start, EndLine: end, TopLevel: true}
}

// jsDeclaration is one declaration of a TypeScript or JavaScript file: the
// node an export wraps, the declaration inside it, and the lines the export
// spans.
type jsDeclaration struct {
	src         []byte
	outer, decl *tree_sitter.Node
	start, end  int
}

// atJSDeclaration reads the declaration at outer: an export statement holds
// the declaration it exports, and outer stands for itself otherwise.
func atJSDeclaration(outer *tree_sitter.Node, src []byte) jsDeclaration {
	d := jsDeclaration{src: src, outer: outer, decl: outer}
	if outer.Kind() == "export_statement" {
		if inner := outer.ChildByFieldName("declaration"); inner != nil {
			d.decl = inner
		}
	}
	d.start, d.end = nodeLines(outer)
	return d
}

func extractJSTSAST(root *tree_sitter.Node, src []byte) []SymbolOutline {
	var out []SymbolOutline
	for _, outer := range namedChildren(root) {
		out = atJSDeclaration(outer, src).appendTo(out)
	}
	return out
}

// appendTo adds the symbols the declaration d holds: a declaration named
// under the kind it goes by, a type alias, a class with its methods, or a
// list of bindings.
func (d jsDeclaration) appendTo(out []SymbolOutline) []SymbolOutline {
	switch d.decl.Kind() {
	case "function_declaration", "generator_function_declaration", "function_signature":
		return d.appendNamed(out, "func")
	case "interface_declaration":
		return d.appendNamed(out, "interface")
	case "enum_declaration":
		return d.appendNamed(out, "enum")
	case "type_alias_declaration":
		return d.appendAlias(out)
	case "class_declaration", "abstract_class_declaration":
		return d.appendClass(out)
	case "lexical_declaration", "variable_declaration":
		return d.appendBindings(out)
	}
	return out
}

// symbol is the outline of the declaration d holds, under name, kind and
// signature.
func (d jsDeclaration) symbol(name, kind, signature string) SymbolOutline {
	return SymbolOutline{
		Name:      name,
		Kind:      kind,
		Signature: signature,
		StartLine: d.start,
		EndLine:   d.end,
		TopLevel:  true,
	}
}

// appendNamed adds the outline of a declaration named in its name field,
// under kind, its signature the header before its body.
func (d jsDeclaration) appendNamed(out []SymbolOutline, kind string) []SymbolOutline {
	nameNode := d.decl.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	return append(out, d.symbol(nameNode.Utf8Text(d.src), kind, headerBeforeBody(d.outer, d.decl, "body", d.src)))
}

// appendAlias adds the outline of a type alias, which has no body: its
// signature is the statement it is written as.
func (d jsDeclaration) appendAlias(out []SymbolOutline) []SymbolOutline {
	nameNode := d.decl.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	return append(out, d.symbol(nameNode.Utf8Text(d.src), "type", cleanOneLineSignature(d.outer.Utf8Text(d.src))))
}

// appendClass adds the outline of a class and of each method in its body.
func (d jsDeclaration) appendClass(out []SymbolOutline) []SymbolOutline {
	nameNode := d.decl.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	className := nameNode.Utf8Text(d.src)
	out = append(out, d.symbol(className, "class", headerBeforeBody(d.outer, d.decl, "body", d.src)))
	body := d.decl.ChildByFieldName("body")
	if body == nil {
		return out
	}
	for _, mem := range namedChildren(body) {
		switch mem.Kind() {
		case "method_definition", "abstract_method_signature":
			out = d.appendMethod(out, mem, className)
		}
	}
	return out
}

// appendMethod adds the outline of a member of a class when it has a name,
// its receiver the class it is written in.
func (d jsDeclaration) appendMethod(out []SymbolOutline, mem *tree_sitter.Node, className string) []SymbolOutline {
	mName := mem.ChildByFieldName("name")
	if mName == nil {
		return out
	}
	it := atItem(mem)
	return append(out, SymbolOutline{
		Name:      mName.Utf8Text(d.src),
		Kind:      "method",
		Receiver:  className,
		Signature: headerBeforeBody(mem, mem, "body", d.src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  false,
	})
}

// appendBindings adds the outline of each binding a const, let or var
// declaration makes.
func (d jsDeclaration) appendBindings(out []SymbolOutline) []SymbolOutline {
	whole := cleanOneLineSignature(d.outer.Utf8Text(d.src))
	for i, vd := range namedChildren(d.decl) {
		out = d.appendBinding(out, vd, i, whole)
	}
	return out
}

// appendBinding adds the outline of one binding, which has a name of its own
// and is a function when its value is a function written out.
func (d jsDeclaration) appendBinding(out []SymbolOutline, vd *tree_sitter.Node, i int, whole string) []SymbolOutline {
	if vd.Kind() != "variable_declarator" {
		return out
	}
	nameNode := vd.ChildByFieldName("name")
	if nameNode == nil || nameNode.Kind() != "identifier" {
		return out
	}
	kind, sig := "const", whole
	if val := vd.ChildByFieldName("value"); isJSFunctionValue(val) {
		kind = "func"
		from := vd
		if i == 0 {
			from = d.outer // with const or export
		}
		sig = headerBeforeBody(from, val, "body", d.src)
	}
	return append(out, d.symbol(nameNode.Utf8Text(d.src), kind, sig))
}

// isJSFunctionValue reports whether a binding's value is a function written
// out: an arrow function or a function expression.
func isJSFunctionValue(val *tree_sitter.Node) bool {
	if val == nil {
		return false
	}
	return val.Kind() == "arrow_function" || val.Kind() == "function_expression"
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

// rustScope is the body a Rust outline is taken from: the items written in a
// trait or an impl are methods of its name and are not top level.
type rustScope struct {
	src      []byte
	receiver string
	topLevel bool
}

func extractRustAST(container *tree_sitter.Node, src []byte, implTarget string, topLevel bool) []SymbolOutline {
	return rustScope{src: src, receiver: implTarget, topLevel: topLevel}.symbols(container)
}

// symbols adds the outline of each item written directly in container.
func (s rustScope) symbols(container *tree_sitter.Node) []SymbolOutline {
	var out []SymbolOutline
	for _, child := range namedChildren(container) {
		out = s.appendItem(out, atItem(child))
	}
	return out
}

// appendItem adds what one Rust item stands for: a function, a type, or a
// trait or impl with the items of its body.
func (s rustScope) appendItem(out []SymbolOutline, it astItem) []SymbolOutline {
	switch it.node.Kind() {
	case "function_item", "function_signature_item":
		return s.appendFunction(out, it)
	case "struct_item":
		return s.appendNamed(out, it, "struct")
	case "enum_item":
		return s.appendNamed(out, it, "enum")
	case "type_item":
		return s.appendType(out, it)
	case "trait_item":
		return s.appendTrait(out, it)
	case "impl_item":
		return s.appendImpl(out, it)
	}
	return out
}

// appendFunction adds the outline of a function, which is a method when it
// is written in a trait or an impl.
func (s rustScope) appendFunction(out []SymbolOutline, it astItem) []SymbolOutline {
	nameNode := it.node.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	kind := "func"
	if s.receiver != "" {
		kind = "method"
	}
	return append(out, SymbolOutline{
		Name:      nameNode.Utf8Text(s.src),
		Kind:      kind,
		Receiver:  s.receiver,
		Signature: headerBeforeBody(it.node, it.node, "body", s.src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  s.topLevel,
	})
}

// appendNamed adds the outline of an item named in its name field, under
// kind, its signature the header before its body.
func (s rustScope) appendNamed(out []SymbolOutline, it astItem, kind string) []SymbolOutline {
	nameNode := it.node.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	return append(out, SymbolOutline{
		Name:      nameNode.Utf8Text(s.src),
		Kind:      kind,
		Signature: headerBeforeBody(it.node, it.node, "body", s.src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  s.topLevel,
	})
}

// appendType adds the outline of a type alias, whose signature is the whole
// declaration.
func (s rustScope) appendType(out []SymbolOutline, it astItem) []SymbolOutline {
	nameNode := it.node.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	return append(out, SymbolOutline{
		Name:      nameNode.Utf8Text(s.src),
		Kind:      "type",
		Signature: cleanOneLineSignature(it.node.Utf8Text(s.src)),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  s.topLevel,
	})
}

// appendTrait adds the outline of a trait and of the items in its body.
func (s rustScope) appendTrait(out []SymbolOutline, it astItem) []SymbolOutline {
	nameNode := it.node.ChildByFieldName("name")
	if nameNode == nil {
		return out
	}
	name := nameNode.Utf8Text(s.src)
	out = append(out, SymbolOutline{
		Name:      name,
		Kind:      "trait",
		Signature: headerBeforeBody(it.node, it.node, "body", s.src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  s.topLevel,
	})
	return append(out, s.members(it.node, name)...)
}

// appendImpl adds the outline of an impl block and of the items in its body.
func (s rustScope) appendImpl(out []SymbolOutline, it astItem) []SymbolOutline {
	typeNode := it.node.ChildByFieldName("type")
	if typeNode == nil {
		return out
	}
	name := s.implName(it.node, typeNode)
	out = append(out, SymbolOutline{
		Name:      name,
		Kind:      "impl",
		Signature: headerBeforeBody(it.node, it.node, "body", s.src),
		StartLine: it.start,
		EndLine:   it.end,
		TopLevel:  s.topLevel,
	})
	return append(out, s.members(it.node, name)...)
}

// implName is what an impl block is named by: the type it is for, after the
// trait it implements when it implements one.
func (s rustScope) implName(item, typeNode *tree_sitter.Node) string {
	name := cleanOneLineSignature(typeNode.Utf8Text(s.src))
	if traitNode := item.ChildByFieldName("trait"); traitNode != nil {
		name = cleanOneLineSignature(traitNode.Utf8Text(s.src)) + " for " + name
	}
	return name
}

// members outlines the items of a trait or impl body, which take name as
// their receiver and are not top level; a body inside another is left out.
func (s rustScope) members(item *tree_sitter.Node, name string) []SymbolOutline {
	if !s.topLevel {
		return nil
	}
	body := item.ChildByFieldName("body")
	if body == nil {
		return nil
	}
	return rustScope{src: s.src, receiver: name, topLevel: false}.symbols(body)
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
