package agent

import (
	"path/filepath"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// SetSkillDirs gives the session the directories of its skills, as canonical
// paths. Every agent may read in them, for the files a skill comes with, and
// none may write. list is called at each check, as the skills may be reloaded.
func (a *Authorizer) SetSkillDirs(list func() []string) {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.skillDirs = list
}

func (a *Authorizer) allSkillDirs() []string {
	if a == nil {
		return nil
	}
	a.session.mu.RLock()
	list := a.session.skillDirs
	a.session.mu.RUnlock()
	if list == nil {
		return nil
	}
	return list()
}

// SkillDirs are the directories of skills that the rules let this agent read.
func (a *Authorizer) SkillDirs() []string {
	return slices.DeleteFunc(slices.Clone(a.allSkillDirs()), func(dir string) bool {
		dec, _ := a.InSkillDirs(dir).CheckRead(dir)
		return dec == DecisionDeny || !unmoved(dir)
	})
}

// SkillDirOf returns the directory of the skill in which p, an absolute path,
// lands with its links followed, or "".
func (a *Authorizer) SkillDirOf(p string) string {
	for _, dir := range a.allSkillDirs() {
		// The spelling only saves looking at every skill. The guard decides.
		if !pathguard.LexicallyWithin(dir, filepath.Clean(p)) {
			continue
		}
		g, err := pathguard.New(dir, "")
		if err != nil {
			continue
		}
		if loc, err := g.Locate(p); err == nil && loc.InWorktree && unmoved(dir) {
			return dir
		}
	}
	return ""
}

// unmoved reports whether the canonical path dir still is one. A command could
// put a link in the place of a directory that it may write to.
func unmoved(dir string) bool {
	now, err := filepath.EvalSymlinks(dir)
	return err == nil && now == dir
}

// InSkillDirs returns a copy that checks reads in dirs, which are directories
// of skills: a relative rule counts from the session's own checkout for a skill
// of the repository, and from the directory for any other.
func (a *Authorizer) InSkillDirs(dirs ...string) *Authorizer {
	if a == nil {
		return nil
	}
	c := *a
	c.addedDirs = slices.Concat(a.addedDirs, []string{a.session.rootDir}, dirs)
	return &c
}
