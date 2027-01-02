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

// CheckSecretEdit judges a change of the file p by where it lies: where the home has secrets,
// those of skills too, the mode that lets kode edit alone does not count. ask is set when
// somebody has to agree, and refusal when auto mode does not even ask.
func (a *Authorizer) CheckSecretEdit(p string) (ask bool, refusal string) {
	if a == nil || a.Bypasses() {
		return false, ""
	}
	paths := newPathChecker(a)
	if !paths.amongSecrets(p) {
		return false, ""
	}
	refusal = a.unlessNamed(paths.landsAt(p), homeSecretSuffix)
	return refusal == "", refusal
}

// secretPlace is one of config.HomeSecrets that the workspace holds.
type secretPlace struct {
	path  string           // with its links followed
	guard *pathguard.Guard // nil while nothing is there
	// above is the nearest directory over it that is there, and below the way from that to
	// it, in small letters: some file systems take any others for the same.
	above os.FileInfo
	below string
}

func (s secretPlace) holds(abs string) bool {
	if s.guard != nil {
		loc, err := s.guard.Locate(abs)
		return err != nil || loc.InWorktree
	}
	rel, ok := pathguard.BelowByIdentity(s.above, abs)
	return ok && pathguard.LexicallyWithin(s.below, strings.ToLower(rel))
}

func (c *pathChecker) homeSecret(p string) bool {
	return c.amongSecrets(p) && c.skillDirOf(c.landsAt(p)) == ""
}

// amongSecrets is homeSecret for a change, which the files of skills are not open to.
func (c *pathChecker) amongSecrets(p string) bool {
	if len(c.homeSecrets()) == 0 {
		return false
	}
	at, err := c.guard.Locate(p)
	if err != nil || !at.InWorktree {
		return false // the other checks refuse it, or ask
	}
	return slices.ContainsFunc(c.homeSecrets(), func(s secretPlace) bool { return s.holds(at.Abs) })
}

// outsideFor is outside, and for a command that writes also the secrets that are not there yet,
// whose plain names could mean anything else, and the files of skills.
func (c *pathChecker) outsideFor(s string, use wordUse) bool {
	return use == useWrite && c.amongSecrets(s) || c.outside(s)
}

// homeSecrets are the places of config.HomeSecrets that the workspace holds. A project in one
// of them, such as a skill in ~/.claude, does not hold it.
func (c *pathChecker) homeSecrets() []secretPlace {
	switch {
	case c == nil || c.home == "":
		return nil
	case c.secrets != nil:
		return c.secrets
	}
	c.secrets = []secretPlace{}
	holds := map[string]bool{} // by the directory above, of which there are few
	for _, rel := range config.HomeSecrets {
		place := filepath.Join(c.home, filepath.FromSlash(rel))
		dir := filepath.Dir(place)
		if _, known := holds[dir]; !known {
			at, err := c.guard.Locate(dir)
			holds[dir] = err == nil && at.InWorktree
		}
		if !holds[dir] || rel == ".kode" {
			continue
		}
		if real, err := pathguard.Resolve(place); err == nil {
			place = real
		}
		secret := secretPlace{path: place}
		var err error
		if secret.guard, err = pathguard.New(place, ""); err != nil {
			secret.guard = nil
			at, info := nearest(place)
			below, _ := pathguard.LexicalRel(at, place)
			secret.above, secret.below = info, strings.ToLower(below)
		}
		c.secrets = append(c.secrets, secret)
	}
	return c.secrets
}

// hasSecrets reports whether p is a directory with home secrets in it that are there.
func (c *pathChecker) hasSecrets(p string) bool {
	if len(c.homeSecrets()) == 0 {
		return false
	}
	g, err := pathguard.New(c.landsAt(p), "")
	if err != nil {
		return false
	}
	return slices.ContainsFunc(c.homeSecrets(), func(s secretPlace) bool {
		loc, err := g.Locate(s.path)
		return s.guard != nil && (err != nil || loc.InWorktree)
	})
}

// readsSecrets reports whether cmd, which the sandbox does not hold, reads home secrets that
// it does not name, as a grep of a whole directory does. What git has the user gave it, but
// git grep --untracked reads the files that it does not have.
func (c *pathChecker) readsSecrets(cmd string, args []string) bool {
	given := cmd == "git" && !(gitVerb(args) == "grep" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--u") }))
	if given || !readsUnseen(cmd, args) || len(c.homeSecrets()) == 0 {
		return false
	}
	named := false
	for _, arg := range args {
		places, all := c.operand(arg)
		if !all || slices.ContainsFunc(places, c.hasSecrets) {
			return true
		}
		named = named || slices.ContainsFunc(places, func(p string) bool { return pathExists(c.landsAt(p)) })
	}
	return !named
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

// movesSecrets returns what a command does to home secrets that none of its operands is: it
// takes a directory away that has some, or puts something among them by its own name, as
// "mv x/.netrc ." does.
func (c *pathChecker) movesSecrets(argv []string) (named string, found bool) {
	cmd := normCmd(argv[0])
	spec, edits := editCmds[cmd]
	if !edits || len(c.homeSecrets()) == 0 {
		return "", false
	}
	operands, _, ok := spec.opts.parse(argv[1:])
	if !ok || len(operands) < spec.minOps {
		return "", false // it is asked about, or is no such command
	}
	from, to := operands, ""
	if spec.minOps == 2 { // mv and cp
		from, to = operands[:len(operands)-1], operands[len(operands)-1]
	}
	for _, arg := range from {
		places, all := c.operand(arg)
		if !all {
			return arg, true
		}
		for _, p := range places {
			if slices.Contains([]string{"mv", "rm", "rmdir"}, cmd) && c.hasSecrets(p) {
				return arg, true
			}
			if at, found := c.putsAmongSecrets(p, to); found {
				return at, true
			}
		}
	}
	return "", false
}

// putsAmongSecrets returns where in to a file or a directory p lands that is, or has in it,
// what would be a home secret there.
func (c *pathChecker) putsAmongSecrets(p, to string) (at string, found bool) {
	if to == "" {
		return "", false
	}
	for _, dir := range c.from(to) {
		at, landed := to, c.landsAt(dir)
		if isDir(landed) {
			at, landed = filepath.Join(to, filepath.Base(p)), filepath.Join(landed, filepath.Base(p))
		}
		if c.amongSecrets(landed) || slices.ContainsFunc(c.homeSecrets(), func(s secretPlace) bool {
			below, ok := pathguard.LexicalRel(landed, s.path)
			return ok && below != "." && pathExists(filepath.Join(c.landsAt(p), below))
		}) {
			return at, true
		}
	}
	return "", false
}

// homeSecretSuffix follows a path that lands in one of homeSecrets.
const homeSecretSuffix = ", where the home of the user has credentials or private data"

// sayWhere follows p in the reason for asking about it. through says by which link or cd a
// path may lead out.
func (c *pathChecker) sayWhere(p, through string) string {
	if c != nil && slices.ContainsFunc(c.from(p), c.amongSecrets) {
		return homeSecretSuffix
	}
	return outsideWorkspaceSuffix + through
}

// saysWhere reports whether why names a place that is asked about.
func saysWhere(why string) bool {
	return strings.HasSuffix(why, outsideWorkspaceSuffix) || strings.HasSuffix(why, homeSecretSuffix)
}
