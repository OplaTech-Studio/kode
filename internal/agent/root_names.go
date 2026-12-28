package agent

import (
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// NamesInRoot returns the directories directly in root that cmd, which begins there,
// makes with mkdir -p, and the files directly in root that it writes with ">". It leaves
// out what depends on a condition or stands behind a cd to another directory.
func NamesInRoot(cmd, root string) (dirs, files []string) {
	prog, err := parseShell(cmd)
	if err != nil {
		return nil, nil
	}
	n := rootNames{root: root}
	n.stmts(prog.Stmts)
	return n.dirs, n.files
}

type rootNames struct {
	root        string
	dirs, files []string
}

// stmts reads list and reports whether what stands behind it still runs in root.
func (n *rootNames) stmts(list []*syntax.Stmt) bool {
	return !slices.ContainsFunc(list, func(st *syntax.Stmt) bool { return !n.stmt(st) })
}

func (n *rootNames) stmt(st *syntax.Stmt) bool {
	for _, r := range st.Redirs {
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
			if name, deeper := n.name(plainWord(r.Word.Parts)); name != "" && !deeper {
				n.files = append(n.files, name)
			}
		}
	}
	switch cmd := st.Cmd.(type) {
	case nil:
	case *syntax.Block:
		return n.stmts(cmd.Stmts)
	case *syntax.BinaryCmd:
		if cmd.Op == syntax.OrStmt {
			return n.stmt(cmd.X) && !movesInside(cmd.Y)
		}
		return n.stmt(cmd.X) && n.stmt(cmd.Y)
	case *syntax.CallExpr:
		if len(cmd.Args) == 2 && cmd.Args[0].Lit() == "cd" {
			to, ok := literalText(cmd.Args[1])
			return ok && filepath.IsAbs(to) && filepath.Clean(to) == n.root
		}
		if len(cmd.Args) > 0 && cmd.Args[0].Lit() == "mkdir" {
			n.mkdir(cmd.Args[1:])
		}
		return !movesInside(cmd)
	default:
		return !movesInside(cmd)
	}
	return true
}

func (n *rootNames) mkdir(args []*syntax.Word) {
	parents := false
	var names []string
	for _, arg := range args {
		if slices.Contains([]string{"-p", "-pv", "-vp", "--parents"}, arg.Lit()) {
			parents = true
			continue
		}
		texts, _ := braceTexts(arg, plainWord)
		for _, p := range texts {
			if name, _ := n.name(p); name != "" {
				names = append(names, name)
			}
		}
	}
	if parents { // without it, mkdir fails for a directory that is there
		n.dirs = append(n.dirs, names...)
	}
}

// plainWord is the text of a word that needs no shell to read it, else "".
func plainWord(parts []syntax.WordPart) string {
	text, ok := literalText(&syntax.Word{Parts: parts})
	if !ok {
		return ""
	}
	return text
}

// name is what p names in root, or the directory there that holds it, and "" for
// anywhere else, for the data of git, and for a pattern.
func (n *rootNames) name(p string) (name string, deeper bool) {
	if p == "" || strings.ContainsAny(p, "*?[{~\n") || p[0] == '-' {
		return "", false
	}
	if filepath.IsAbs(p) {
		below, err := filepath.Rel(n.root, p)
		if err != nil {
			return "", false
		}
		p = below
	}
	if p = filepath.Clean(p); !filepath.IsLocal(p) || p == "." {
		return "", false
	}
	name, _, deeper = strings.Cut(p, string(filepath.Separator))
	if strings.EqualFold(name, ".git") {
		return "", false
	}
	return name, deeper
}
