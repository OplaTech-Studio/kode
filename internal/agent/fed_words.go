package agent

import (
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// nameTakers make words of what they read, which they or another command take for the names
// of files. The first of them only hand them on to a command of their own.
var nameTakers = []string{"xargs", "parallel", "read", "mapfile", "readarray"}

// openNothing are the commands that open no file by the words they are given.
var openNothing = map[string]bool{"echo": true, "printf": true, "basename": true, "dirname": true, "test": true, "[": true, "true": true, ":": true, "break": true, "continue": true}

// takesNames reports whether node holds one of nameTakers and a command that may open what it
// has read, also in a string that a shell runs.
func takesNames(node syntax.Node, depth int) bool {
	takes, opens := false, false
	if st, ok := node.(*syntax.Stmt); ok { // what read has read by itself, any later command may open
		call, isCall := st.Cmd.(*syntax.CallExpr)
		_, block := st.Cmd.(*syntax.Block)
		opens = block || isCall && len(call.Args) > 0 && slices.Contains(nameTakers[2:], call.Args[0].Lit())
	}
	syntax.Walk(node, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Redirect:
			_, literal := literalText(n.Word)
			opens = opens || n.Op == syntax.RdrIn && !literal
		case *syntax.Assign: // a later command may use it
			opens = opens || n.Name != nil && n.Name.Value != "IFS" && (n.Value != nil || n.Array != nil)
		case *syntax.Stmt:
			if call, ok := n.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				taker, opener := callTakes(call)
				takes, opens = takes || taker, opens || opener
			}
			if script, _, found, readable := shellString(n); found && readable && depth < maxShellDepth {
				if sub, err := parseShell(script); err == nil && takesNames(sub, depth+1) {
					takes, opens = true, true
				}
			}
		}
		return true
	})
	return takes && opens
}

// callTakes reports whether call is one of nameTakers, and whether it, or what it starts, may
// open a file by a name that it has not been given in the command.
func callTakes(call *syntax.CallExpr) (takes, opens bool) {
	views := ruleViews(readCall(call.Args).known)
	for i, view := range views {
		taker := slices.Contains(nameTakers, normCmd(view[0]))
		takes = takes || taker
		opens = opens || !taker && i == len(views)-1 && mayOpen(call, view, i > 0) || normCmd(view[0]) == "parallel"
	}
	return takes, opens
}

// mayOpen reports whether the command view of call may open a file by a word that only the shell
// knows, or with more by one that comes behind the others. grep takes the first for a pattern.
func mayOpen(call *syntax.CallExpr, view []string, more bool) bool {
	name := normCmd(view[0])
	if openNothing[name] {
		return false
	}
	if name != "grep" || more {
		return true
	}
	first := true
	for _, w := range call.Args[1:] {
		text, ok := literalText(w)
		if ok && strings.HasPrefix(text, "-") {
			continue
		}
		if !ok && !first {
			return true
		}
		first = false
	}
	return false
}

// feeder finds the words whose text goes to one of nameTakers: a here-document or here-string,
// also by way of a file, and what echo and its like put into the pipe.
type feeder struct {
	fed     map[*syntax.Word]bool
	written map[string][]*syntax.Stmt // by the file that they write
}

func fedWords(prog *syntax.File) map[*syntax.Word]bool {
	f := feeder{map[*syntax.Word]bool{}, map[string][]*syntax.Stmt{}}
	syntax.Walk(prog, func(node syntax.Node) bool {
		if st, ok := node.(*syntax.Stmt); ok {
			for _, r := range st.Redirs {
				if name, ok := literalText(r.Word); ok && writesTarget(r.Op) {
					name = filepath.Clean(name)
					f.written[name] = append(f.written[name], st)
				}
			}
		}
		return true
	})
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			if len(n.Redirs) > 0 && n.Cmd != nil && takesNames(n, 0) {
				f.redirected(n)
			}
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe && takesNames(n.Y, 0) {
				syntax.Walk(n.X, f.before)
			}
		}
		return true
	})
	return f.fed
}

// redirected marks what the redirections of st bring to it.
func (f feeder) redirected(st *syntax.Stmt) {
	for _, r := range st.Redirs {
		switch {
		case r.Hdoc != nil:
			f.fed[r.Hdoc] = true
		case r.Op == syntax.WordHdoc:
			f.fed[r.Word] = true
		case r.Op == syntax.RdrIn:
			f.file(r.Word)
		}
	}
}

// before marks what node, which stands before the pipe, passes on as it is in the command.
func (f feeder) before(node syntax.Node) bool {
	switch n := node.(type) {
	case *syntax.Stmt:
		f.passes(n)
	case *syntax.Word:
		f.file(n)
	}
	return true
}

// file marks what an earlier part of the command has written to the file that w names.
func (f feeder) file(w *syntax.Word) {
	if name, ok := literalText(w); ok {
		for _, st := range f.written[filepath.Clean(name)] {
			f.passes(st)
		}
	}
}

// passes marks what st prints as it is. What an interpreter prints is another matter: its
// here-document is a program.
func (f feeder) passes(st *syntax.Stmt) {
	name := ""
	call, ok := st.Cmd.(*syntax.CallExpr)
	if ok && len(call.Args) > 0 {
		name = normCmd(call.Args[0].Lit())
	}
	switch {
	case name == "echo" || name == "printf":
		for _, w := range call.Args[1:] {
			f.fed[w] = true
		}
	case !interpreters[name] && !shells[name]:
		for _, r := range st.Redirs {
			if r.Hdoc != nil {
				f.fed[r.Hdoc] = true
			}
		}
	}
}

// fedOutside is outsidePath for the names in the text of w. Such text is often of something
// else, as an address of a web server is, so a name counts when it is there, or when it may be
// the beginning of one: "$name.txt".
func (e *evaluation) fedOutside(w *syntax.Word) string {
	texts, ok := pathTexts(w)
	if !ok {
		return e.outsidePath(w, useRead)
	}
	for _, text := range texts {
		for _, name := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(" \t\r\n\"',;:|#=", r) }) {
			slashes := !strings.ContainsFunc(name, func(r rune) bool { return r != '/' }) // of a text, as in "1 / 2"
			if slashes || !e.paths.there(name, false) && !e.paths.begun(name) {
				continue
			}
			if why := e.outsidePath(nameWord(name), useRead); why != "" {
				return why
			}
		}
	}
	return ""
}

// nameWord is text as one word of a command.
func nameWord(text string) *syntax.Word {
	return &syntax.Word{Parts: []syntax.WordPart{&syntax.SglQuoted{Value: text}}}
}
