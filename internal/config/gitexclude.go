package config

import (
	"os"
	"path/filepath"
	"strings"
)

// GitExcludeRules returns the text of the ignore files git applies besides
// .gitignore, lowest priority first: the user's core.excludesFile, then the
// repository's info/exclude. The excludes file is found by reading git's config
// files; git is not run. Missing or unreadable files are left out.
func GitExcludeRules(ws WorkspacePaths) []string {
	var paths []string
	if global := globalExcludesFile(ws.UserHomeDir); global != "" {
		paths = append(paths, global)
	}
	if ws.ProjectRoot != "" {
		paths = append(paths, filepath.Join(ws.ProjectRoot, ".git", "info", "exclude"))
	}
	var out []string
	for _, p := range paths {
		if raw, err := readConfigFile(p); err == nil && len(raw) > 0 {
			out = append(out, string(raw))
		}
	}
	return out
}

// globalGitConfigs are the config files of git for a user, the later one wins, and the
// XDG directory.
func globalGitConfigs(home string) (configs []string, xdg string) {
	xdg, _ = os.LookupEnv("XDG_CONFIG_HOME")
	xdg = strings.TrimSpace(xdg)
	if xdg == "" && home != "" {
		xdg = filepath.Join(home, ".config")
	}
	if xdg != "" {
		configs = append(configs, filepath.Join(xdg, "git", "config"))
	}
	if home != "" {
		configs = append(configs, filepath.Join(home, ".gitconfig"))
	}
	return configs, xdg
}

// GitUserEmail is the user.email of the user's own git config, "" without one.
func GitUserEmail(home string) string {
	configs, _ := globalGitConfigs(home)
	email := ""
	for _, c := range configs {
		if v, ok := gitConfigValue(c, "user", "email"); ok {
			email = v
		}
	}
	return email
}

// globalExcludesFile resolves core.excludesFile the way git does: the XDG config
// is read before ~/.gitconfig, so a value in ~/.gitconfig wins, and with no value
// the default is $XDG_CONFIG_HOME/git/ignore.
func globalExcludesFile(home string) string {
	configs, xdg := globalGitConfigs(home)
	value := ""
	for _, c := range configs {
		if v, ok := gitConfigValue(c, "core", "excludesfile"); ok {
			value = v
		}
	}
	switch {
	case value == "" && xdg != "":
		return filepath.Join(xdg, "git", "ignore")
	case strings.HasPrefix(value, "~/") && home != "":
		return filepath.Join(home, value[2:])
	case filepath.IsAbs(value):
		return value
	}
	return ""
}

// gitConfigValue returns the last value of section.key in a git config file.
// ponytail: include directives and subsections are not followed; add them if
// someone keeps core.excludesFile in an included file.
func gitConfigValue(path, section, key string) (string, bool) {
	raw, err := readConfigFile(path)
	if err != nil {
		return "", false
	}
	cur, value, found := "", "", false
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				cur = ""
				continue
			}
			cur = strings.ToLower(strings.TrimSpace(line[1:end]))
			line = strings.TrimSpace(line[end+1:])
		}
		if line == "" || line[0] == '#' || line[0] == ';' || cur != section {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), key) {
			value, found = GitConfigString(v), true
		}
	}
	return value, found
}

// GitConfigString strips quotes, backslash escapes and a trailing comment.
func GitConfigString(v string) string {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"':
			inQuote = !inQuote
		case c == '\\' && i+1 < len(v):
			i++
			b.WriteByte(v[i])
		case !inQuote && (c == '#' || c == ';'):
			return strings.TrimSpace(b.String())
		default:
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}
