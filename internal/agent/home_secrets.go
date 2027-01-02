package agent

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// HomeSecret reports whether p, absolute or from the root of the workspace, lands in one of
// config.HomeSecrets of a home that the workspace holds, as it does when kode is started in
// it. Such a file is read as one outside the workspace is. What belongs to a skill is not
// counted, nor ~/.kode, which has rules of its own.
func (a *Authorizer) HomeSecret(p string) bool {
	return a != nil && newPathChecker(a).homeSecret(p)
}

func (c *pathChecker) homeSecret(p string) bool {
	if c == nil {
		return false
	}
	at, err := c.guard.Locate(p)
	if err != nil || !at.InWorktree {
		return false // the other checks refuse it, or ask
	}
	return slices.ContainsFunc(c.homeSecrets(), func(g *pathguard.Guard) bool {
		loc, err := g.Locate(at.Abs)
		return err != nil || loc.InWorktree
	}) && c.skillDirOf(at.Abs) == ""
}

// homeSecrets are the places of config.HomeSecrets that are there and that the workspace holds.
// A project in one of them, such as a skill in ~/.claude, does not hold it.
func (c *pathChecker) homeSecrets() []*pathguard.Guard {
	switch {
	case c == nil || c.home == "":
		return nil
	case c.secrets != nil:
		return c.secrets
	}
	c.secrets = []*pathguard.Guard{}
	holds := map[string]bool{} // by the directory above, of which there are few
	for _, rel := range config.HomeSecrets {
		place := filepath.Join(c.home, filepath.FromSlash(rel))
		above := filepath.Dir(place)
		if _, known := holds[above]; !known {
			at, err := c.guard.Locate(above)
			holds[above] = err == nil && at.InWorktree
		}
		if !holds[above] || rel == ".kode" {
			continue
		}
		if g, err := pathguard.New(place, ""); err == nil {
			c.secrets, c.secretPlaces = append(c.secrets, g), append(c.secretPlaces, place)
		}
	}
	return c.secrets
}

// reachesSecrets reports whether cmd, which the sandbox does not hold, reads home secrets
// that it does not name, or gives them another name: it takes a directory that has some.
func (c *pathChecker) reachesSecrets(cmd string, args []string) bool {
	reads := cmd != "git" && readsUnseen(cmd, args) // git has what the user gave it
	if !reads && !pathMutators[cmd] || len(c.homeSecrets()) == 0 {
		return false
	}
	named := false
	for _, arg := range args {
		places := c.from(arg)
		if strings.ContainsAny(arg, "*?[") {
			found, all := c.list(arg)
			if !all {
				return true
			}
			places = found
		}
		for _, p := range places {
			g, err := pathguard.New(c.landsAt(p), "")
			if err != nil {
				continue // an option, a pattern, or a file that is to be made
			}
			named = true
			if slices.ContainsFunc(c.secretPlaces, func(place string) bool {
				loc, err := g.Locate(place)
				return err != nil || loc.InWorktree
			}) {
				return true
			}
		}
	}
	return reads && !named
}

// homeSecretSuffix follows a path that lands in one of homeSecrets.
const homeSecretSuffix = ", where the home of the user has credentials or private data"

// sayWhere follows p in the reason for asking about it. through says by which link or cd a
// path may lead out.
func (c *pathChecker) sayWhere(p, through string) string {
	if c != nil && slices.ContainsFunc(c.from(p), c.homeSecret) {
		return homeSecretSuffix
	}
	return outsideWorkspaceSuffix + through
}

// saysWhere reports whether why names a place that is asked about.
func saysWhere(why string) bool {
	return strings.HasSuffix(why, outsideWorkspaceSuffix) || strings.HasSuffix(why, homeSecretSuffix)
}
