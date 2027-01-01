package agent

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// A link in the workspace may lead out of it, and a repository can bring one along. Whoever
// names it is judged by where it leads. Here is what reaches it without naming it: a pattern
// with "**", and a program that goes through directories and follows the links in them.

// maxWalked bounds the names that are looked at for that. Behind more of them a link may be.
const maxWalked = 200_000

// follower says with which options a program follows the links that it finds: one of with, and one
// of also if there are any, and none of unless. here is set when it goes through the directory it
// is in where none is named.
type follower struct {
	with, also, unless string
	here               bool
	writes             bool // to the last place that is named, unless -t names it
}

var followers = map[string]follower{
	"grep": grepFollows, "egrep": grepFollows, "fgrep": grepFollows,
	"rg": {with: "-L --follow", here: true}, "fd": {with: "-L --follow", here: true}, "fdfind": {with: "-L --follow", here: true},
	"ag": {with: "-f --follow", here: true}, "ack": {with: "--follow", here: true},
	"find": {with: "-L -follow", here: true}, "tree": {with: "-l", here: true}, "du": {with: "-L --dereference", here: true},
	"ls":   {with: "-L --dereference", also: "-R --recursive", here: true},
	"diff": {with: "-r --recursive", unless: "--no-dereference"},
	"zip":  {with: "-r --recurse-paths", unless: "-y --symlinks"},
	"tar":  {with: "-h -L --dereference"}, "gtar": {with: "-h --dereference"}, "bsdtar": {with: "-h -L"},
	"rsync": {with: "-L -k --copy-links --copy-dirlinks", writes: true},
	"cp":    {with: "-L --dereference", writes: true}, "gcp": {with: "-L --dereference", writes: true},
}

// grepFollows has the option of GNU and that of BSD, where -R follows none.
var grepFollows = follower{with: "-R -S --dereference-recursive", here: true}

func followsLinks(cmd string, args []string) bool {
	f, ok := followers[cmd]
	switch {
	case !ok || len(args) == 0:
		return false
	case cmd == "cp" && runtime.GOOS != "linux" && givesOption(args, "-r -R"): // the one of macOS copies what a link leads to
		return !givesOption(args, "-P -a -d")
	case strings.HasSuffix(cmd, "tar") && !strings.HasPrefix(args[0], "-"): // tar chf x
		args = append([]string{"-" + args[0]}, args[1:]...)
	}
	return givesOption(args, f.with) && (f.also == "" || givesOption(args, f.also)) && (f.unless == "" || !givesOption(args, f.unless))
}

// followsOut is why the command argv, of cmd, may read outside of the workspace although it does
// not say so: it follows links, and one below its operands leads there.
func (e *evaluation) followsOut(cmd string, argv []string) string {
	if e.paths == nil || !followsLinks(cmd, argv[1:]) {
		return ""
	}
	var dirs []string
	add := func(p string) {
		for _, from := range e.paths.from(p) {
			if d := e.paths.landsAt(from); e.paths.inside(d) && isDir(d) { // one outside is judged as it is named
				dirs = append(dirs, d)
			}
		}
	}
	args := argv[1:]
	if followers[cmd].writes && !givesOption(args, "-t --target-directory") {
		args = args[:len(args)-1]
	}
	for _, a := range args {
		if unreadableWord(a) {
			add(".")
		}
		p := e.paths.named(a)
		if add(p); strings.ContainsAny(p, "*?[") {
			for _, from := range e.paths.from(p) {
				found, _ := e.paths.expand(from)
				dirs = append(dirs, slices.DeleteFunc(found, func(d string) bool { return !isDir(d) })...)
			}
		}
	}
	if len(dirs) == 0 && followers[cmd].here {
		add(".")
	}
	for _, dir := range dirs {
		link, out := e.paths.linkBelow(dir)
		if !out {
			continue
		}
		e.refuse = !e.userNamed(link)
		if link == "" {
			return "follows links, in more files than kode can look through for one that leads" + outsideWorkspaceSuffix
		}
		return "follows links, and " + link + " leads" + outsideWorkspaceSuffix
	}
	return ""
}

// linkBelow finds a link below dir that leads out, also behind one that stays inside. link is ""
// when there is too much to look through.
func (c *pathChecker) linkBelow(dir string) (link string, out bool) {
	seen, known := 0, map[string]bool{}
	for dirs := []string{dir}; len(dirs) > 0 && !out; dirs = dirs[1:] {
		root, err := filepath.EvalSymlinks(dirs[0])
		if err != nil || known[root] {
			continue
		}
		known[root] = true
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error { // who runs the command cannot read it either
			switch seen++; {
			case seen > maxWalked:
				out = true
				return fs.SkipAll
			case err != nil:
				return fs.SkipDir
			case d.Type()&fs.ModeSymlink == 0:
				return nil
			case c.leadsOut(p):
				link, out = strings.TrimPrefix(p, c.worktree+"/"), true
				return fs.SkipAll
			case c.inside(p) && isDir(p):
				dirs = append(dirs, p)
			}
			return nil
		})
	}
	return link, out
}

// leadsOut reports whether the link p leads to something outside that is not everybody's. A
// program is not: a virtual environment of Python links to one, wherever it was installed.
func (c *pathChecker) leadsOut(p string) bool {
	if c.inside(p) || c.systemReadOK(c.landsAt(p), useRead, false) {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && (!info.Mode().IsRegular() || info.Mode()&0o111 == 0)
}

// deepLinkOut finds a link that pattern, which holds "**", matches or passes through at any depth,
// and that leads out. zsh follows none that only "**" stands for.
func (c *pathChecker) deepLinkOut(pattern string, use wordUse, partial bool) (link string, out bool) {
	root, segments, hidden, ok := c.deepPattern(pattern)
	if !ok {
		return "", true
	}
	seen := 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return fs.SkipDir // zsh cannot read it either
		case p == root:
			return nil
		case hidden(d.Name()) && d.IsDir():
			return fs.SkipDir
		case hidden(d.Name()):
			return nil
		}
		if seen++; seen > maxWalked {
			out = true
			return fs.SkipAll
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(p, root), "/"), "/")
		for i := range segments {
			if segments[i] == "**" || !matchRuleSegments(segments[:i+1], parts) {
				continue
			}
			link = strings.TrimPrefix(p, c.worktree+"/")
			if out = c.leadsOut(p); !out && i+1 < len(segments) && isDir(p) {
				_, out = c.linksOut(globEscape.Replace(p)+"/"+strings.Join(segments[i+1:], "/"), use, partial)
			}
			if out {
				return fs.SkipAll
			}
		}
		return nil
	})
	if !out || seen > maxWalked {
		link = ""
	}
	return link, out
}
