// Package gitignore decides which files of a directory tree git ignores.
package gitignore

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const maxFileBytes = 256 * 1024

// Stack holds the rules that apply where a walk of root is.
type Stack struct {
	root   *os.Root
	global []rule
	layers []layer
}

// layer is the rules of one file, for the paths below dir. When reset is true,
// dir is a nested git repository root whose rules replace those of outer repos.
type layer struct {
	dir   string
	reset bool
	rules []rule
}

// New returns the rules at the top of root: its .gitignore, below it in
// priority any repository exclude texts (lowest first), and below all of them
// the user's global exclude text (which also applies inside nested repos).
func New(root *os.Root, globalExclude string, repoExcludes ...string) *Stack {
	s := &Stack{root: root, global: parse(globalExclude)}
	for _, text := range repoExcludes {
		s.add("", parse(text))
	}
	s.add("", load(root, ".gitignore"))
	return s
}

func (s *Stack) add(dir string, rules []rule) {
	if len(rules) > 0 {
		s.layers = append(s.layers, layer{dir: dir, rules: rules})
	}
}

// Enter adds the .gitignore of a directory the walk goes into. If slashDir has
// its own .git metadata (a submodule or nested repo), parent repository rules
// stop at slashDir and the nested repo's info/exclude and .gitignore take over.
func (s *Stack) Enter(slashDir string) {
	dirOS := filepath.FromSlash(slashDir)
	if nested, exclude := nestedRepoExclude(s.root, slashDir, dirOS); nested {
		s.layers = append(s.layers, layer{dir: slashDir, reset: true, rules: exclude})
	}
	s.add(slashDir, load(s.root, filepath.Join(dirOS, ".gitignore")))
}

// nestedRepoExclude reports whether slashDir is a nested git repository or
// submodule and, when its info/exclude lies inside root, returns its rules.
func nestedRepoExclude(root *os.Root, slashDir, dirOS string) (bool, []rule) {
	dotGit := filepath.Join(dirOS, ".git")
	info, err := root.Lstat(dotGit)
	if err != nil {
		return false, nil
	}
	if info.IsDir() {
		f, err := root.Open(dotGit)
		if err != nil {
			return false, nil
		}
		names, _ := f.Readdirnames(1)
		_ = f.Close()
		if len(names) == 0 {
			return false, nil
		}
		return true, load(root, filepath.Join(dotGit, "info", "exclude"))
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	return true, submoduleExcludeInRoot(root, slashDir, dotGit)
}

func submoduleExcludeInRoot(root *os.Root, slashDir, dotGit string) []rule {
	f, err := root.OpenFile(dotGit, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes))
	if err != nil {
		return nil
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	spec, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return nil
	}
	spec = strings.TrimSpace(spec)
	if spec == "" || path.IsAbs(spec) || filepath.IsAbs(spec) {
		return nil
	}
	target := filepath.FromSlash(path.Clean(path.Join(slashDir, filepath.ToSlash(spec))))
	if !filepath.IsLocal(target) {
		return nil
	}
	return load(root, filepath.Join(target, "info", "exclude"))
}

// EnterBelow enters every directory from the top down to slashDir, for a walk
// that starts there. It reports whether git ignores one of them.
func (s *Stack) EnterBelow(slashDir string) (ignored bool) {
	segs := textutil.PathSegments(slashDir)
	for i := range segs {
		dir := strings.Join(segs[:i+1], "/")
		if s.Ignored(dir, true) {
			return true
		}
		s.Enter(dir)
	}
	return false
}

// Ignored reports whether git ignores slashPath, by the rules of the
// directories entered. It drops those of directories the walk has left, so it
// must be asked in the order of the walk, and not below an ignored directory.
func (s *Stack) Ignored(slashPath string, isDir bool) bool {
	for n := len(s.layers); n > 0; n = len(s.layers) {
		if dir := s.layers[n-1].dir; dir == "" || slashPath == dir || strings.HasPrefix(slashPath, dir+"/") {
			break
		}
		s.layers = s.layers[:n-1]
	}
	start := 0
	for i := len(s.layers) - 1; i >= 0; i-- {
		if s.layers[i].reset && slashPath != s.layers[i].dir {
			start = i
			break
		}
	}
	ignored := false
	if len(s.global) > 0 {
		rel := slashPath
		if len(s.layers) > 0 && s.layers[start].reset && s.layers[start].dir != "" {
			rel = strings.TrimPrefix(rel, s.layers[start].dir+"/")
		}
		ignored = applyRules(ignored, s.global, gitPath(rel), isDir)
	}
	for _, l := range s.layers[start:] {
		rel := slashPath
		if l.dir != "" {
			if rel == l.dir {
				continue
			}
			rel = strings.TrimPrefix(rel, l.dir+"/")
		}
		ignored = applyRules(ignored, l.rules, gitPath(rel), isDir)
	}
	return ignored
}

func applyRules(ignored bool, rules []rule, rel string, isDir bool) bool {
	for _, r := range rules {
		if r.matches(rel, isDir) {
			ignored = !r.negated
		}
	}
	return ignored
}

type rule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	pattern  string
	segments []string
}

func load(root *os.Root, relOS string) []rule {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxFileBytes {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes))
	if err != nil {
		return nil
	}
	return parse(string(raw))
}

// gitCharClasses are the named classes of a bracket expression, as pairs of
// range ends.
var gitCharClasses = map[string]string{
	"alnum": "azAZ09", "alpha": "azAZ", "blank": "  \t\t", "cntrl": "\x00\x1f\x7f\x7f",
	"digit": "09", "graph": "!~", "lower": "az", "print": " ~", "punct": "!/:@[`{~",
	"space": "\t\r  ", "upper": "AZ", "xdigit": "09afAF",
}

// gitClasses rewrites the bracket expressions of a pattern, which git reads by
// its own rules ("!" negation, "]" first, "-" first or last, named classes),
// into ones path.Match reads the same way. ok is false for a pattern that git
// matches nothing with: an unfinished class or an unknown name.
func gitClasses(line string) (pattern string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line):
			b.WriteString(line[i : i+2])
			i++
		case line[i] == '[':
			n := writeGitClass(&b, line[i:])
			if n == 0 {
				return "", false
			}
			i += n - 1
		default:
			b.WriteByte(line[i])
		}
	}
	return b.String(), true
}

// writeGitClass writes the class that starts s and returns how many bytes of s
// it took, or 0 when it can match nothing. A negated class of "/" alone is any
// character: segments never hold one.
func writeGitClass(b *strings.Builder, s string) int {
	i := 1
	b.WriteByte('[')
	if i < len(s) && (s[i] == '!' || s[i] == '^') {
		b.WriteByte('^')
		i++
	}
	var prev rune // the character a "-" would start a range at, or 0
	for first := true; i < len(s); first = false {
		switch {
		case s[i] == ']' && !first:
			closeGitClass(b)
			return i + 1
		case s[i] == '-' && prev != 0 && i+1 < len(s) && s[i+1] != ']':
			hi, n := classChar(s[i+1:])
			writeClassRange(b, prev, hi)
			prev, i = 0, i+1+n
		case strings.HasPrefix(s[i:], "[:") && namedClassEnd(s[i:]) > 0:
			end := namedClassEnd(s[i:])
			ranges, known := gitCharClasses[s[i+2:i+end-2]]
			if !known {
				return 0
			}
			for r := 0; r < len(ranges); r += 2 {
				writeClassRange(b, rune(ranges[r]), rune(ranges[r+1]))
			}
			prev, i = 0, i+end
		default:
			c, n := classChar(s[i:])
			writeClassRange(b, c, c)
			prev, i = c, i+n
		}
	}
	return 0
}

// closeGitClass ends the class being written.
func closeGitClass(b *strings.Builder) {
	open, negated := strings.CutSuffix(b.String(), "[^")
	if !negated {
		b.WriteByte(']')
		return
	}
	b.Reset()
	b.WriteString(open + "?")
}

// namedClassEnd returns the length of the "[:name:]" that starts s, or 0 when
// s has no ":]" and its "[" is an ordinary member.
func namedClassEnd(s string) int {
	closing := strings.IndexByte(s[2:], ']')
	if closing < 1 || s[2+closing-1] != ':' {
		return 0
	}
	return 2 + closing + 1
}

// classChar reads one member of a class, which may be escaped.
func classChar(s string) (rune, int) {
	skip := 0
	if s[0] == '\\' && len(s) > 1 {
		skip = 1
	}
	c, n := utf8.DecodeRuneInString(s[skip:])
	return c, skip + n
}

// writeClassRange adds lo to hi to a class, leaving out "/": git never matches
// it with a class, and it would cut the pattern into segments. A reversed range
// adds nothing. The capitals get a range of their own, which foldPathCase can
// lower without moving an end of it past the other.
func writeClassRange(b *strings.Builder, lo, hi rune) {
	switch {
	case lo <= '/' && '/' <= hi:
		writeClassRange(b, lo, '/'-1)
		writeClassRange(b, '/'+1, hi)
	case lo < 'A' && 'A' <= hi:
		writeClassRange(b, lo, 'A'-1)
		writeClassRange(b, 'A', hi)
	case lo <= 'Z' && 'Z' < hi:
		writeClassRange(b, lo, 'Z')
		writeClassRange(b, 'Z'+1, hi)
	case lo == hi:
		b.WriteString(`\` + string(lo))
	case lo < hi:
		b.WriteString(`\` + string(lo) + `-\` + string(hi))
	}
}

// trimTrailingSpaces drops the spaces that end a line, as git does: tabs and an
// escaped space stay.
func trimTrailingSpaces(line string) string {
	end := 0
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\':
			i++
			end = min(i+1, len(line))
		case line[i] != ' ':
			end = i + 1
		}
	}
	return line[:end]
}

// foldPathCase lowers patterns and paths on macOS, where git sets
// core.ignorecase for the case-insensitive file system.
// ponytail: decided by platform; read core.ignorecase if a case-sensitive
// volume or a Windows port needs it.
func foldPathCase(s string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

// gitPath is a walked path as git matches it: on macOS it composes accented
// names (core.precomposeunicode) and ignores case. Patterns are only folded.
func gitPath(slashRel string) string {
	if runtime.GOOS == "darwin" {
		slashRel = norm.NFC.String(slashRel)
	}
	return foldPathCase(slashRel)
}

func parse(text string) []rule {
	var rules []rule
	text = strings.TrimPrefix(text, "\ufeff") // of editors on Windows; git skips it, too
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := trimTrailingSpaces(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		}
		// git anchors a pattern that holds a "/" anywhere, inside a class too.
		slashed := strings.Contains(strings.TrimRight(line, "/"), "/")
		line, ok := gitClasses(line)
		// git matches nothing with a doubled slash.
		if !ok || strings.Contains(line, "//") {
			continue
		}
		line = foldPathCase(line)

		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}

		anchored := slashed
		line = strings.TrimLeft(line, "/")

		// "." stays: no walked segment is one, so such a pattern matches
		// nothing, as in git.
		segs := strings.Split(line, "/")
		// "***" and longer, alone in a segment, spans directories as "**" does.
		for i, seg := range segs {
			if len(seg) > 2 && strings.Trim(seg, "*") == "" {
				segs[i] = "**"
			}
		}
		// "gen/**" is what is inside gen, not gen itself.
		if last := len(segs) - 1; segs[last] == "**" {
			segs = append(segs[:last], "*", "**")
		}
		rules = append(rules, rule{
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
			pattern:  line,
			segments: segs,
		})
	}
	return rules
}

func (r rule) matches(relSlash string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	candSegs := textutil.PathSegments(relSlash)
	if len(candSegs) == 0 {
		return false
	}
	if !r.anchored {
		base := candSegs[len(candSegs)-1]
		ok, err := path.Match(r.pattern, base)
		return err == nil && ok
	}
	return textutil.MatchSegments(r.segments, candSegs, func(pat, name string) bool {
		ok, err := path.Match(pat, name)
		return err == nil && ok
	})
}
