package slash

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// maxSkillDirs bounds the directories that Dirs names: the policy of the
// sandbox holds every one of them, and is an argument of each command.
const maxSkillDirs = 512

// Dirs returns the directories of the skills, with the files that they come
// with, as canonical paths.
func (c *Catalog) Dirs() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.dirs
}

// skillDirsOf returns the directories of entries, those of the user first, without the
// skills that are called by their name only and were not.
func skillDirsOf(entries []skillEntry, called map[string]bool) []string {
	var dirs []string
	for _, tier := range []skillTier{tierUser, tierProject} {
		for _, e := range entries {
			if e.tier == tier && e.dir != "" && (!e.byName || called[e.name]) && !slices.Contains(dirs, e.dir) {
				dirs = append(dirs, e.dir)
			}
		}
	}
	return slices.Clip(dirs[:min(len(dirs), maxSkillDirs)])
}

// agentHomes are the private places, beside the home of kode, in which agents keep skills too.
var agentHomes = []string{".claude", ".codex", ".gemini"}

func isSkillsFolder(name string) bool { return name == skillsDir || name == skillsByNameDir }

// openDir returns the canonical directory of the SKILL.md at path. Reading in it
// is free, so it must not be or hold a place that is kept from the model, such
// as the home directory with a SKILL.md in it. One in the worktree, which is open to the
// model anyhow, may lie below ~/.kode, as the worktrees of kode do.
func (s *skillScan) openDir(path string, tree os.FileInfo) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	same := func(private []os.FileInfo, info os.FileInfo) bool {
		return slices.ContainsFunc(private, func(p os.FileInfo) bool { return os.SameFile(p, info) })
	}
	if same(s.private, info) {
		return "", fmt.Errorf("%s also holds private files", dir)
	}
	if _, inTree := pathguard.BelowByIdentity(tree, dir); inTree {
		return dir, nil
	}
	// Agents keep the skills of their user in a hidden place of theirs, and only what lies in a
	// folder for skills is open there: ~/.claude/skills/x is a skill, ~/.ssh/skills/x is not.
	var below []string
	for at := dir; at != filepath.Dir(at); at = filepath.Dir(at) {
		up, err := os.Stat(at)
		if skill := err == nil && same(s.agents, up) && slices.ContainsFunc(below, isSkillsFolder); err == nil && !skill && same(s.closed, up) {
			return "", fmt.Errorf("%s lies among private files", dir)
		}
		below = append(below, filepath.Base(at))
	}
	return dir, nil
}

// privateDirs has s know kode's home and what the sandbox hides under the home
// directory, and in private the same with every directory above one of them.
func (s *skillScan) privateDirs(ws config.WorkspacePaths) {
	seen := map[string]bool{"": true}
	add := func(p string) {
		for ; !seen[p]; p = filepath.Dir(p) {
			seen[p] = true
			if info, err := os.Stat(p); err == nil {
				s.private = append(s.private, info)
			}
		}
	}
	s.private, s.closed, s.agents = nil, nil, nil
	places := []string{ws.HomeDir}
	if ws.UserHomeDir != "" {
		for _, rel := range config.HomeSecrets {
			places = append(places, filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel)))
		}
	}
	for _, p := range places {
		if info, err := os.Stat(p); err == nil {
			if s.closed = append(s.closed, info); p == ws.HomeDir || slices.Contains(agentHomes, filepath.Base(p)) {
				s.agents = append(s.agents, info)
			}
		}
		add(p)
		if real, err := filepath.EvalSymlinks(p); err == nil {
			add(real)
		}
	}
}

// aboutFiles tells the model where the files are that the text of a skill names
// by a path relative to its SKILL.md.
func (e skillEntry) aboutFiles(body string) string {
	if e.dir == "" {
		return body
	}
	body = strings.ReplaceAll(body, "${CLAUDE_SKILL_DIR}", e.dir)
	return fmt.Sprintf("The scripts and other files of this skill are in %q. Use their full paths.\n\n%s", e.dir, body)
}
