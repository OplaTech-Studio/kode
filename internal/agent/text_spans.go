package agent

import (
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// TextSpans are the parts of command, each from one byte to another, that it takes for
// text and not for the name of a file: what echo shows, a pattern, a message, and the
// lines of a here-document that go into a file as they are. keep says of the name of
// such a file whether its lines count, as those of a script do.
func TextSpans(command string, keep func(file string) bool) (spans [][2]int) {
	prog, err := parseShell(command)
	if err != nil {
		return nil
	}
	text, scripts := map[*syntax.Word]bool{}, []*syntax.Word(nil)
	skipPrinted(prog, text, map[*syntax.Stmt]bool{})
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			if doc := copiedDoc(n, keep); doc != nil {
				text[doc] = true
			}
			if call, ok := n.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 && (call.Args[0].Lit() == "echo" || call.Args[0].Lit() == "printf") && slices.ContainsFunc(n.Redirs, func(r *syntax.Redirect) bool {
				name, _ := literalText(r.Word)
				return takesOutput(r) && keep(name)
			}) {
				scripts = append(scripts, call.Args...) // it may write one
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			if name := normCmd(n.Args[0].Lit()); !strings.HasSuffix(name, "awk") { // a program of awk writes files
				skipPattern(n, text)
			}
		}
		return true
	})
	for w := range text {
		if !runsSomething(w) && !slices.Contains(scripts, w) {
			spans = append(spans, [2]int{int(w.Pos().Offset()), int(w.End().Offset())})
		}
	}
	return spans
}

// copiedDoc is the here-document that s writes into files of which keep holds none.
func copiedDoc(s *syntax.Stmt, keep func(file string) bool) (doc *syntax.Word) {
	copies, files := false, []*syntax.Word(nil)
	if call, ok := s.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
		name := call.Args[0].Lit()
		if name == "git" { // commit -F -
			keep = func(string) bool { return false }
			files = call.Args[:1]
			copies = slices.ContainsFunc(call.Args, func(w *syntax.Word) bool { return w.Lit() == "commit" || w.Lit() == "tag" })
		}
		if copies = copies || textFilters[name] || name == "tee"; name == "tee" {
			files = call.Args[1:]
		}
	}
	for _, r := range s.Redirs {
		switch {
		case r.Hdoc != nil:
			doc = r.Hdoc
		case takesOutput(r):
			files = append(files, r.Word)
		}
	}
	if !copies || len(files) == 0 {
		return nil
	}
	for _, w := range files {
		if name, ok := literalText(w); !ok || keep(name) {
			return nil
		}
	}
	return doc
}

// runsSomething reports whether a command is run for a part of w.
func runsSomething(w *syntax.Word) (runs bool) {
	syntax.Walk(w, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			runs = true
		}
		return !runs
	})
	return runs
}
