package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// HomeSecret reports whether p, absolute or from the root of the workspace, lands in one of
// config.HomeSecrets of a home that the workspace holds, as it does when kode is started in
// it, or would make it. Such a file is read as one outside the workspace is. What belongs to a
// skill is not counted, nor ~/.kode, which has rules of its own.
func (a *Authorizer) HomeSecret(p string) bool {
	return a != nil && newPathChecker(a).homeSecret(p)
}

// CheckHomeEdit judges a change of the file p by where it lies in a home that the workspace
// holds: where that has secrets, those of skills too, or what runs by itself, the mode that lets
// kode edit alone does not count. why is set, for the person, when somebody has to agree, and
// refusal when auto mode does not even ask.
func (a *Authorizer) CheckHomeEdit(p string) (why, refusal string) {
	if a == nil || a.Bypasses() {
		return "", ""
	}
	paths := newPathChecker(a)
	place := paths.placeOf(p)
	if place == nil {
		return "", ""
	}
	file := paths.landsAt(p)
	switch refusal = a.unlessNamed(file, place.suffix()); {
	case refusal != "":
		return "", refusal
	case place.runs:
		return "your shell, login, git or another agent runs what is in " + file + " by itself, outside of the sandbox", ""
	}
	return "your home has credentials or private data in " + file, ""
}

// homePlace is one of config.HomeSecrets or, with runs, of config.HomePrograms that the
// workspace holds.
type homePlace struct {
	name  string // on its list
	runs  bool
	path  string           // with its links followed
	guard *pathguard.Guard // nil while nothing is there
	// above is the nearest directory over it that is there, and below the way from that to
	// it, in small letters: some file systems take any others for the same.
	above os.FileInfo
	below string
}

func (h homePlace) holds(abs string) bool {
	if h.guard != nil {
		loc, err := h.guard.Locate(abs)
		return err != nil || loc.InWorktree
	}
	rel, ok := pathguard.BelowByIdentity(h.above, abs)
	return ok && pathguard.LexicallyWithin(h.below, strings.ToLower(rel))
}

// What follows a path that lands in one of homePlaces.
const (
	homeSecretSuffix  = ", where the home of the user has credentials or private data"
	homeProgramSuffix = ", where the home of the user has what a shell, a login, git or an agent runs by itself"
)

func (h homePlace) suffix() string {
	if h.runs {
		return homeProgramSuffix
	}
	return homeSecretSuffix
}

// homeSecret is for reading, which the files of skills are open to.
func (c *pathChecker) homeSecret(p string) bool {
	place := c.placeOf(p)
	return place != nil && !place.runs && c.skillDirOf(c.landsAt(p)) == ""
}

// placeOf is the one of homePlaces that p lands in, nil for any other path. Nobody changes
// anything there unasked.
func (c *pathChecker) placeOf(p string) *homePlace {
	if len(c.homePlaces()) == 0 {
		return nil
	}
	at, err := c.guard.Locate(p)
	if err != nil || !at.InWorktree {
		return nil // the other checks refuse it, or ask
	}
	return c.placeWhere(func(h homePlace) bool { return h.holds(at.Abs) })
}

func (c *pathChecker) placeWhere(is func(homePlace) bool) *homePlace {
	if i := slices.IndexFunc(c.homePlaces(), is); i >= 0 {
		return &c.places[i]
	}
	return nil
}

// outsideFor is outside, and for a command that writes also homePlaces, whose plain names could
// mean anything else while nothing is there. copied says that it only reads s.
func (c *pathChecker) outsideFor(s string, use wordUse, copied bool) bool {
	if use == useWrite {
		if place := c.placeOf(s); place != nil && (!copied || !place.runs) {
			c.changes = append(c.changes, place.name)
			return true
		}
	}
	return c.outside(s)
}

// homePlaces are the places of config.HomeSecrets and config.HomePrograms that the workspace
// holds. A project in one of them, such as a skill in ~/.claude, does not hold it.
func (c *pathChecker) homePlaces() []homePlace {
	switch {
	case c == nil || c.home == "":
		return nil
	case c.places != nil:
		return c.places
	}
	c.places = []homePlace{}
	holds := map[string]bool{} // by the directory above, of which there are few
	for i, rel := range slices.Concat(config.HomeSecrets, config.HomePrograms) {
		at := filepath.Join(c.home, filepath.FromSlash(rel))
		dir := filepath.Dir(at)
		if _, known := holds[dir]; !known {
			loc, err := c.guard.Locate(dir)
			holds[dir] = err == nil && loc.InWorktree
		}
		if !holds[dir] || rel == ".kode" {
			continue
		}
		if real, err := pathguard.Resolve(at); err == nil {
			at = real
		}
		place := homePlace{name: rel, path: at, runs: i >= len(config.HomeSecrets)}
		var err error
		if place.guard, err = pathguard.New(at, ""); err != nil {
			place.guard = nil
			top, info := nearest(at)
			below, _ := pathguard.LexicalRel(top, at)
			place.above, place.below = info, strings.ToLower(below)
		}
		c.places = append(c.places, place)
	}
	return c.places
}

// hasSecrets reports whether p is a directory with home secrets in it that are there.
func (c *pathChecker) hasSecrets(p string) bool { return c.placeBelow(p, true) != nil }

// placeBelow is one of homePlaces, or of those with secrets, that is there and lies in the
// directory p, if any.
func (c *pathChecker) placeBelow(p string, secret bool) *homePlace {
	if len(c.homePlaces()) == 0 {
		return nil
	}
	g, err := pathguard.New(c.landsAt(p), "")
	if err != nil {
		return nil
	}
	return c.placeWhere(func(h homePlace) bool {
		if h.guard == nil || secret && h.runs {
			return false
		}
		loc, err := g.Locate(h.path)
		return err != nil || loc.InWorktree
	})
}

// searchOptions are the letters of options that take no value and lead a search nowhere else.
var searchOptions = map[string]string{"grep": "acEFGHhIiLlnoPqrsvwxz", "rg": "acFHIilnoPqsSuvwx", "git": "acEFGhHiIlLnoPpqrvwW"}

// readsSecrets reports whether cmd, which the sandbox does not hold, may read home secrets that
// it does not name, as a grep of a whole directory does. What git has the user gave it, but
// git grep --untracked reads the files that it does not have. kode is sure of a search only in
// its plainest form, a pattern and the files behind it: any other option may turn the pattern
// into a file, or the other way round.
func (c *pathChecker) readsSecrets(cmd string, args []string) bool {
	given := cmd == "git" && !(gitVerb(args) == "grep" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--u") }))
	if given || !readsUnseen(cmd, args) || len(c.homePlaces()) == 0 {
		return false
	}
	if cmd == "git" {
		args = slices.DeleteFunc(slices.Clone(args[slices.Index(args, "grep")+1:]), func(a string) bool { return a == "--untracked" })
	}
	letters := searchOptions[strings.TrimLeft(cmd, "ef")] // egrep and fgrep
	var words []string
	for _, arg := range args {
		if option, is := strings.CutPrefix(arg, "-"); !is {
			words = append(words, arg)
		} else if option == "" || strings.Trim(option, letters) != "" {
			return true
		}
	}
	return len(words) < 2 || slices.ContainsFunc(words[1:], func(file string) bool {
		places, all := c.operand(file)
		return !all || slices.ContainsFunc(places, func(p string) bool { return c.hasSecrets(p) || !pathExists(c.landsAt(p)) })
	})
}

// operand is what arg of a command names, from wherever that may run. all is false when
// kode cannot list it.
func (c *pathChecker) operand(arg string) (places []string, all bool) {
	if !strings.ContainsAny(arg, "*?[") {
		return c.from(arg), true
	}
	for _, at := range c.from(arg) {
		if !filepath.IsAbs(at) {
			at = c.worktree + "/" + at
		}
		found, all := c.glob(at)
		if !all || len(places)+len(found) > maxListed {
			return nil, false
		}
		places = append(places, found...)
	}
	return places, true
}

// leavesAlone reports whether the command of view leaves its word i as it is: what cp copies, and
// what tar packs, but not the archive that it writes.
func leavesAlone(view []string, i int) bool {
	plain := func(a, options string) bool { return strings.Trim(strings.TrimPrefix(a, "-"), options) == "" }
	switch cmd := normCmd(view[0]); {
	case cmd == "cp" && i < len(view)-1:
		return !slices.ContainsFunc(view[1:], func(a string) bool { return len(a) > 1 && a[0] == '-' && !plain(a, "finpvPrRaLH") })
	case cmd == "tar" && i > 1:
		return (i > 2 || !strings.Contains(view[1], "f")) && strings.Contains(view[1], "c") && plain(view[1], "cfvzjJph") && !slices.ContainsFunc(view[2:], func(a string) bool { return strings.HasPrefix(a, "-") })
	}
	return false
}

// movesPlaces returns what a command does to homePlaces that none of its operands is: it takes
// a directory away that has some, or puts something there by its own name, as "mv x/.netrc ."
// does.
func (c *pathChecker) movesPlaces(argv []string) (named string, place *homePlace) {
	cmd := normCmd(argv[0])
	spec, edits := editCmds[cmd]
	if !edits || len(c.homePlaces()) == 0 {
		return "", nil
	}
	operands, _, ok := spec.opts.parse(argv[1:])
	if !ok || len(operands) < spec.minOps {
		return "", nil // it is asked about, or is no such command
	}
	from, to := operands, ""
	if spec.minOps == 2 { // mv and cp
		from, to = operands[:len(operands)-1], operands[len(operands)-1]
	}
	for _, arg := range from {
		names, all := c.operand(arg)
		if !all {
			return arg, &c.places[0]
		}
		for _, p := range names {
			if slices.Contains([]string{"mv", "rm", "rmdir"}, cmd) {
				place = c.placeBelow(p, false)
			}
			if place != nil {
				return arg, place
			}
			if named, place = c.putsAt(p, to); place != nil {
				return named, place
			}
		}
	}
	return "", nil
}

// putsAt returns where in to a file or a directory p lands that is, or has in it, what would be
// one of homePlaces there.
func (c *pathChecker) putsAt(p, to string) (at string, place *homePlace) {
	if to == "" {
		return "", nil
	}
	for _, dir := range c.from(to) {
		at, landed := to, c.landsAt(dir)
		if isDir(landed) {
			at, landed = filepath.Join(to, filepath.Base(p)), filepath.Join(landed, filepath.Base(p))
		}
		if place := c.placeOf(landed); place != nil {
			return at, place
		}
		if place := c.placeWhere(func(h homePlace) bool {
			below, ok := pathguard.LexicalRel(landed, h.path)
			return ok && below != "." && pathExists(filepath.Join(c.landsAt(p), below))
		}); place != nil {
			return at, place
		}
	}
	return "", nil
}

// sayWhere follows p in the reason for asking about it. through says by which link or cd a
// path may lead out.
func (c *pathChecker) sayWhere(p, through string) string {
	if c != nil {
		for _, q := range c.from(p) {
			if place := c.placeOf(q); place != nil {
				return place.suffix()
			}
		}
	}
	return outsideWorkspaceSuffix + through
}

// saysWhere reports whether why names a place that is asked about.
func saysWhere(why string) bool {
	return slices.ContainsFunc([]string{outsideWorkspaceSuffix, homeSecretSuffix, homeProgramSuffix}, func(suffix string) bool { return strings.HasSuffix(why, suffix) })
}
