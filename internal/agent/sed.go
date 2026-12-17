package agent

import (
	"runtime"
	"strings"
)

var sedLong = opts("", "expression:", "in-place::", "quiet", "silent", "regexp-extended", "separate", "posix")

// sedOK accepts sed only when every script is made of s/re/repl/flags
// commands and every file is writable. GNU sed lets a bare -i stand alone,
// BSD sed takes the next word as the backup suffix; outside Linux the command
// must be safe under both readings.
func (e *evaluation) sedOK(args []string) (int, bool) {
	n, ok := e.sedDialectOK(args, false)
	if ok && runtime.GOOS != "linux" {
		_, ok = e.sedDialectOK(args, true)
	}
	return n, ok
}

func (e *evaluation) sedDialectOK(args []string, bsd bool) (int, bool) {
	var scripts, files []string
	explicit := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			files = append(files, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") || (bsd && len(files) > 0) {
			files = append(files, a)
			continue
		}
		if strings.HasPrefix(a, "--") {
			if bsd {
				return 0, false
			}
			name, val, hasVal := strings.Cut(a[2:], "=")
			full, _, found := sedLong.resolveLong(name)
			switch {
			case !found:
				return 0, false
			case full == "expression":
				if !hasVal {
					if i++; i >= len(args) {
						return 0, false
					}
					val = args[i]
				}
				scripts, explicit = append(scripts, val), true
			case full == "in-place":
				if !sedSuffixOK(val) {
					return 0, false
				}
			case hasVal:
				return 0, false
			}
			continue
		}
	group:
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'n', 'E', 'r', 's':
			case 'i':
				suffix := a[j+1:]
				if bsd && suffix == "" {
					if i++; i >= len(args) {
						return 0, false
					}
					suffix = args[i]
				}
				if !sedSuffixOK(suffix) {
					return 0, false
				}
				break group
			case 'e':
				script := a[j+1:]
				if script == "" {
					if i++; i >= len(args) {
						return 0, false
					}
					script = args[i]
				}
				scripts, explicit = append(scripts, script), true
				break group
			default:
				return 0, false
			}
		}
	}
	if !explicit {
		if len(files) == 0 {
			return 0, false
		}
		scripts, files = files[:1], files[1:]
	}
	if len(files) == 0 {
		return 0, false
	}
	for _, s := range scripts {
		if !isSafeSedScript(s) {
			return 0, false
		}
	}
	for _, f := range files {
		// An empty name cannot be opened, so sed only reports an error.
		if f != "" && !e.paths.writable(f) {
			return 0, false
		}
	}
	return len(files), true
}

func sedSuffixOK(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isSafeLiteralASCII(s[i:i+1]) && s[i] != '~' || strings.IndexByte("/=:,@%", s[i]) >= 0 {
			return false
		}
	}
	return true
}

// isSafeSedScript accepts commands of the form s<d>re<d>repl<d>flags separated
// by ";" or whitespace, with flags from [gpIi0-9]. Addresses, other commands
// (r, R, w, W, e...) and the w, e and m flags are refused.
func isSafeSedScript(s string) bool {
	i := 0
	for {
		for i < len(s) && strings.IndexByte(" \t\n;", s[i]) >= 0 {
			i++
		}
		if i == len(s) {
			return true
		}
		if s[i] != 's' || i+1 >= len(s) {
			return false
		}
		d := s[i+1]
		if d == '\\' || d == '\n' || d == ' ' || d >= 'a' && d <= 'z' || d >= 'A' && d <= 'Z' || d >= '0' && d <= '9' {
			return false
		}
		i += 2
		for part := 0; part < 2; part++ {
			for {
				if i >= len(s) {
					return false
				}
				if s[i] == '\\' {
					i += 2
					continue
				}
				i++
				if s[i-1] == d {
					break
				}
			}
		}
		for i < len(s) && strings.IndexByte("gpIi0123456789", s[i]) >= 0 {
			i++
		}
		if i < len(s) && strings.IndexByte(" \t\n;", s[i]) < 0 {
			return false
		}
	}
}
