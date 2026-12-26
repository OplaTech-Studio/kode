package agent

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// maxDeniedPlaces bounds how many files and directories are hidden from one
// command. More make the sandbox slow to set up.
const maxDeniedPlaces = 1000

// DeniedPlaces returns the files and directories that deny_paths and the read
// rules forbid, for the sandbox to hide them from a command: those in the
// workspace, and those that a rule names by an absolute path. It fails when it
// cannot name them all.
//
// ponytail: what git has stored of a forbidden file is not hidden, as a build
// asks git for its version. Hide the objects of the repository too once that
// matters, as for agents with forbidden paths.
func (a *Authorizer) DeniedPlaces(ctx context.Context) (places []string, err error) {
	a.session.mu.RLock()
	rules := slices.Clone(a.session.denyPaths)
	a.session.mu.RUnlock()
	inside := false
	for _, rule := range rules {
		for _, p := range readPatterns(strings.Trim(strings.TrimSpace(a.expandHome(rule)), `"'`)) {
			if !filepath.IsAbs(p) || a.session.anchor(p) != "" {
				inside = true
				continue
			}
			for _, all := range []string{"/", "/**", "/*"} {
				p = strings.TrimSuffix(p, all)
			}
			if p == "" || strings.ContainsAny(p, "*?[") {
				return nil, fmt.Errorf("kode cannot list what the deny_paths rule %q names", rule)
			}
			places = append(places, p)
		}
	}
	if !inside {
		return places, nil
	}
	for _, root := range append([]string{a.worktreeRoot}, a.addedDirs...) {
		below, err := a.deniedBelow(ctx, root)
		if err != nil {
			return nil, err
		}
		if places = append(places, below...); len(places) > maxDeniedPlaces {
			return nil, fmt.Errorf("deny_paths forbids more than %d places in the workspace: name directories", maxDeniedPlaces)
		}
	}
	return places, nil
}

func (a *Authorizer) deniedBelow(ctx context.Context, root string) (places []string, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case p == root:
			return err
		case d.IsDir() && d.Name() == ".git":
			return fs.SkipDir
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
