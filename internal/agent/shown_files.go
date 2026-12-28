package agent

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// printers are the commands that print the text of the files they are given.
var printers = map[string]bool{
	"cat": true, "nl": true, "head": true, "tail": true, "sed": true, "awk": true,
	"grep": true, "egrep": true, "fgrep": true, "rg": true,
}

// namesOnly matches the options of grep and rg that print no line of a file.
var namesOnly = regexp.MustCompile(`^(?:-[A-Za-z]*[lLcq][A-Za-z]*|--(?:files|count|quiet|silent).*)$`)

// ShownFiles names the files whose text command prints for its reader: as it
// writes them, and from each directory that it changes to. A name may be no file
// at all, such as the pattern of a grep, or stand for several, such as "*.go".
func ShownFiles(command string) []string {
	prog, err := parseShell(command)
	if err != nil {
		return nil
	}
	s := shown{dirs: []string{""}, loops: map[string][]string{}}
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			return !slices.ContainsFunc(n.Redirs, takesOutput)
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				last, ok := n.Y.Cmd.(*syntax.CallExpr)
				return ok && printsText(last)
			}
		case *syntax.ForClause:
			s.loop(n)
		case *syntax.CallExpr:
			return s.call(n)
		}
		return true
	})
	return slices.Compact(slices.Sorted(slices.Values(s.names)))
}

// shown is what a walk over a command has met.
type shown struct {
	names, dirs []string
	loops       map[string][]string // the values of the variables of loops
}

func (s *shown) loop(n *syntax.ForClause) {
	iter, ok := n.Loop.(*syntax.WordIter)
	if !ok {
		return
	}
	var values []string
	for _, w := range iter.Items {
		values = append(values, loopTexts(w, s.loops)...)
	}
	s.loops[iter.Name.Value] = values
}

// call reports whether what stands in call is to be walked too.
func (s *shown) call(n *syntax.CallExpr) bool {
	if args := literalArgs(n); len(args) == 2 && args[0] == "cd" {
		s.dirs = append(s.dirs, args[1])
	}
	if !printsText(n) {
		return false
	}
	for _, w := range n.Args[1:] {
		for _, arg := range loopTexts(w, s.loops) {
			for _, dir := range s.dirs {
				if filepath.IsAbs(arg) {
					dir = ""
				}
				s.names = append(s.names, filepath.Join(dir, arg))
			}
		}
	}
	return true
}

// maxLoopTexts bounds what loops in loops can stand for.
const maxLoopTexts = 256

// loopTexts are the texts that w stands for in loops over the values of variables: "$f"
// each of them, "src/$f" with that in front. A word with another expansion has none.
func loopTexts(w *syntax.Word, loops map[string][]string) []string {
	texts := []string{""}
	var add func([]syntax.WordPart) bool
	add = func(parts []syntax.WordPart) bool {
		for _, part := range parts {
			ends := []string{""}
			switch p := part.(type) {
			case *syntax.DblQuoted:
				if !add(p.Parts) {
					return false
				}
			case *syntax.ParamExp:
				if !isPlain(p) {
					return false
				}
				ends = loops[p.Param.Value]
			default:
				text, ok := literalText(&syntax.Word{Parts: []syntax.WordPart{part}})
				if !ok {
					return false
				}
				ends = []string{text}
			}
			if len(texts)*len(ends) > maxLoopTexts {
				return false
			}
			var longer []string
			for _, text := range texts {
				for _, end := range ends {
					longer = append(longer, text+end)
				}
			}
			texts = longer
		}
		return true
	}
	if !add(w.Parts) {
		return nil
	}
	return texts
}

// takesOutput reports whether r sends what a command prints into a file.
func takesOutput(r *syntax.Redirect) bool {
	if r.N != nil && r.N.Value != "1" {
		return false
	}
	return slices.Contains([]syntax.RedirOperator{syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll}, r.Op)
}

func printsText(call *syntax.CallExpr) bool {
	args := literalArgs(call)
	if len(args) == 0 || !printers[args[0]] {
		return false
	}
	switch args[0] {
	case "sed":
		return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-n") })
	case "grep", "egrep", "fgrep", "rg":
		return !slices.ContainsFunc(args, namesOnly.MatchString)
	}
	return true
}

// literalArgs is the words of call that hold no expansion.
func literalArgs(call *syntax.CallExpr) []string {
	var args []string
	for _, w := range call.Args {
		if text, ok := literalText(w); ok {
			args = append(args, text)
		}
	}
	return args
}
