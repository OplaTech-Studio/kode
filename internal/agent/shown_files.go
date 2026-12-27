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
// at all, such as the pattern of a grep.
func ShownFiles(command string) []string {
	prog, err := parseShell(command)
	if err != nil {
		return nil
	}
	var names []string
	dirs := []string{""}
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			return !slices.ContainsFunc(n.Redirs, takesOutput)
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				last, ok := n.Y.Cmd.(*syntax.CallExpr)
				return ok && printsText(last)
			}
		case *syntax.CallExpr:
			args := literalArgs(n)
			if len(args) == 2 && args[0] == "cd" {
				dirs = append(dirs, args[1])
			}
			if !printsText(n) {
				return false
			}
			for _, arg := range args[1:] {
				for _, dir := range dirs {
					if filepath.IsAbs(arg) {
						dir = ""
					}
					names = append(names, filepath.Join(dir, arg))
				}
			}
		}
		return true
	})
	return slices.Compact(slices.Sorted(slices.Values(names)))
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
