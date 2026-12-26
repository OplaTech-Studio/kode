package slash

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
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

// skillDirsOf returns the directories of entries, those of the user first.
func skillDirsOf(entries []skillEntry) []string {
	var dirs []string
	for _, tier := range []skillTier{tierUser, tierProject} {
		for _, e := range entries {
			if e.tier == tier && e.dir != "" && !slices.Contains(dirs, e.dir) {
				dirs = append(dirs, e.dir)
			}
		}
	}
	return slices.Clip(dirs[:min(len(dirs), maxSkillDirs)])
}

// openDir returns the canonical directory of the SKILL.md at path. Reading in it
// is free, so it must not be or hold a place that is kept from the model, such
// as the home directory with a SKILL.md in it.
func (s *skillScan) openDir(path string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(s.private, func(p os.FileInfo) bool { return os.SameFile(p, info) }) {
		return "", fmt.Errorf("%s also holds private files", dir)
	}
	return dir, nil
}

// privateDirs returns kode's home and what the sandbox hides under the home
// directory, with every directory above one of them.
func privateDirs(ws config.WorkspacePaths) []os.FileInfo {
	var out []os.FileInfo
	seen := map[string]bool{"": true}
	add := func(p string) {
		for ; !seen[p]; p = filepath.Dir(p) {
			seen[p] = true
			if info, err := os.Stat(p); err == nil {
				out = append(out, info)
			}
		}
	}
	places := []string{ws.HomeDir}
	if ws.UserHomeDir != "" {
		for _, rel := range config.HomeSecrets {
			places = append(places, filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel)))
		}
	}
	for _, p := range places {
		add(p)
		if real, err := filepath.EvalSymlinks(p); err == nil {
			add(real)
		}
	}
	return out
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
