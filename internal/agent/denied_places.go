package agent

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxDeniedPlaces bounds how many files and directories are hidden from one
// command. More make the sandbox slow to set up.
const maxDeniedPlaces = 1000

// DeniedPlaces returns the files and directories that deny_paths and the read
// rules forbid, for the sandbox to hide them from a command: those in the
// workspace, and those that a rule names by an absolute path. With an error it
// returns those that it can name.
func (a *Authorizer) DeniedPlaces(ctx context.Context) (places []string, err error) {
	return a.deniedPlaces(ctx.Err)
}

// deniedPlaces is DeniedPlaces until stopped returns an error.
func (a *Authorizer) deniedPlaces(stopped func() error) (places []string, err error) {
	inside := false
	var unnamed error
	for _, rule := range a.readRules() {
		for _, p := range readPatterns(strings.Trim(strings.TrimSpace(a.expandHome(rule)), `"'`)) {
			if !filepath.IsAbs(p) || a.session.anchor(p) != "" {
				inside = true
				continue
			}
			// One that leads into the workspace through a link hides what is below there too.
			inside = inside || slices.ContainsFunc(a.spellings(p), func(form string) bool { return !filepath.IsAbs(form) })
			for _, all := range []string{"/", "/**", "/*"} {
				p = strings.TrimSuffix(p, all)
			}
			if p == "" || strings.ContainsAny(p, "*?[") {
				unnamed = fmt.Errorf("kode cannot list what the deny_paths rule %q names", rule)
				continue
			}
			places = append(places, p)
		}
	}
	if !inside {
		return places, unnamed
	}
	for _, root := range append([]string{a.worktreeRoot}, a.addedDirs...) {
		below, err := a.deniedBelow(stopped, root)
		if err != nil {
			return nil, err
		}
		if places = append(places, below...); len(places) > maxDeniedPlaces {
			return places, fmt.Errorf("deny_paths forbids more than %d places in the workspace: name directories", maxDeniedPlaces)
		}
	}
	return places, unnamed
}

func (a *Authorizer) deniedBelow(stopped func() error, root string) (places []string, err error) {
	a = a.Walking()
	mayBe := a.deniedNames()
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case stopped() != nil:
			return stopped()
		case p == root:
			return err
		case d.IsDir() && d.Name() == "objects" && strings.Contains(filepath.ToSlash(p), "/.git/"):
			return fs.SkipDir // no rule names what is in there, and there is much of it
		}
		if !mayBe.matches(p) {
			return nil
		}
		if dec, _ := a.CheckRead(p); dec == DecisionDeny {
			places = append(places, p)
			switch {
			case d.IsDir():
				return fs.SkipDir
			case len(places) > maxDeniedPlaces:
				return fs.SkipAll
			}
		}
		return nil // nor does a directory stop it that nobody may enter
	})
	return places, err
}

// deniedNames tells by its name alone that nothing forbids a file whose directory
// is not forbidden either. Most files of a workspace need no closer look then,
// which would take seconds in a large one.
type deniedNames struct {
	names []string // patterns of the last part of a path
	below []string // patterns of the directory it is in
	all   bool
}

// readRules are the patterns of deny_paths, and those of the rules against a command that
// reads, such as Read(.env).
func (a *Authorizer) readRules() []string {
	a.session.mu.RLock()
	rules, denyRules := slices.Clone(a.session.denyPaths), slices.Concat(a.session.denyRules, a.extraDeny)
	a.session.mu.RUnlock()
	matchReadDenyCommandRules("", denyRules, func(pat string) bool {
		rules = append(rules, pat)
		return false
	})
	return rules
}

// closedPlaces are the files and directories that the read rules name, up to the first
// pattern in them, whether they are there or not. A rule that is only a name has none.
func (a *Authorizer) closedPlaces() (places []string) {
	for _, rule := range a.readRules() {
		for _, form := range a.spellings(a.expandHome(rule)) {
			form = strings.Trim(strings.TrimSpace(form), `"'`)
			if !filepath.IsAbs(form) {
				if !strings.Contains(form, "/") {
					continue
				}
				form = filepath.Join(a.worktreeRoot, form)
			}
			if named, _ := namedPart(form); named != a.worktreeRoot && named != "/" {
				places = append(places, named)
			}
		}
	}
	return places
}

func (a *Authorizer) deniedNames() (d deniedNames) {
	var forms []string
	for _, rule := range a.readRules() {
		forms = append(forms, a.spellings(a.expandHome(rule))...)
	}
	for _, form := range forms {
		for _, p := range readPatterns(strings.Trim(strings.TrimSpace(form), `"'`)) {
			p, ofAll := strings.CutSuffix(strings.TrimSuffix(foldPath(filepath.ToSlash(p)), "/**"), "/*")
			switch last := path.Base(p); {
			case strings.Contains(last, "**"), last == ".", last == "/": // "./*" is all of the root
				d.all = true
			case ofAll:
				d.below = append(d.below, last)
			default:
				d.names = append(d.names, last)
			}
		}
	}
	return d
}

func (d deniedNames) matches(p string) bool {
	is := func(name string, patterns []string) bool {
		name = foldPath(name)
		return slices.ContainsFunc(patterns, func(pat string) bool {
			ok, err := path.Match(pat, name)
			return pat == name || err == nil && ok
		})
	}
	return d.all || is(filepath.Base(p), d.names) || len(d.below) > 0 && is(filepath.Base(filepath.Dir(p)), d.below)
}

// FirstDenied returns the first of names, slash paths below the directory top, that must not
// be read, or "". They are taken as they are written, as nothing may be there.
func (a *Authorizer) FirstDenied(top string, names []string) string {
	mayBe := a.deniedNames()
	mayBe.all = mayBe.all || len(a.bounds.Forbidden) > 0
	above := false
	for d := top; !above && d != filepath.Dir(d); d = filepath.Dir(d) {
		above = mayBe.matches(d)
	}
	dirs := map[string]bool{".": above} // whether one or a directory above it may be meant
	var suspect func(rel string) bool
	suspect = func(rel string) bool {
		dir := path.Dir(rel)
		if _, known := dirs[dir]; !known {
			dirs[dir] = suspect(dir)
		}
		return dirs[dir] || mayBe.matches(filepath.Join(top, rel))
	}
	for _, rel := range names {
		if rel == "" || path.IsAbs(rel) || !suspect(rel) {
			continue
		}
		p := filepath.Join(top, rel)
		if dec, _ := a.CheckRead(p); dec == DecisionDeny {
			return p
		}
	}
	return ""
}
