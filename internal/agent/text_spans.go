package agent

import (
	"mvdan.cc/sh/v3/syntax"
)

// textOpts are options whose value is a message in most commands that have them.
const textOpts = "-m -am --message --body --title"

// TextSpans are the parts of command, each from one byte to another, that it takes for
// text and not for the name of a file: what echo shows, a pattern, a message, and the
// lines of a here-document that go into a file as they are. keep says of the name of
// such a file whether its lines count, as those of a script do.
func TextSpans(command string, keep func(file string) bool) (spans [][2]int) {
	prog, err := parseShell(command)
	if err != nil {
		return nil
	}
	text := map[*syntax.Word]bool{}
	skipPrinted(prog, text, map[*syntax.Stmt]bool{})
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			if doc := copiedDoc(n, keep); doc != nil {
				text[doc] = true
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			skipValues(n.Args[1:], text, textOpts)
			if name := normCmd(n.Args[0].Lit()); patternCmds[name].valued != "-F -v" { // a program of awk writes files
				skipPattern(n, text)
			}
		}
		return true
	})
	for w := range text {
		if !runsSomething(w) {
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
		if copies = textFilters[name] || name == "tee"; name == "tee" {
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
