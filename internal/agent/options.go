package agent

import "strings"

type argKind uint8

const (
	argNone     argKind = iota // takes no value
	argRequired                // value attached (-n5, --lines=5) or in the next word
	argOptional                // value only when attached (-uno, --stat=80)
)

// optSpec lists the options a command accepts; any other option is unknown and
// makes the command ask.
type optSpec struct {
	short   map[byte]argKind
	long    map[string]argKind
	numeric bool // accepts -<digits>, as in head -20 and git log -5
	// danger lists long options that must not be reached through an
	// abbreviation that happens to be unique in long.
	danger []string
}

// opts builds an optSpec from getopt-style strings: in short, "n:" takes a
// value, "u::" takes an optional attached value and "#" allows -<digits>; long
// names use the same suffixes ("lines:", "stat::").
func opts(short string, long ...string) optSpec {
	s := optSpec{short: map[byte]argKind{}, long: map[string]argKind{}}
	for i := 0; i < len(short); i++ {
		c := short[i]
		if c == '#' {
			s.numeric = true
			continue
		}
		k := argNone
		if strings.HasPrefix(short[i+1:], "::") {
			k, i = argOptional, i+2
		} else if strings.HasPrefix(short[i+1:], ":") {
			k, i = argRequired, i+1
		}
		s.short[c] = k
	}
	for _, l := range long {
		switch {
		case strings.HasSuffix(l, "::"):
			s.long[strings.TrimSuffix(l, "::")] = argOptional
		case strings.HasSuffix(l, ":"):
			s.long[strings.TrimSuffix(l, ":")] = argRequired
		default:
			s.long[l] = argNone
		}
	}
	return s
}

// resolveLong matches name exactly or as a unique prefix, as getopt_long and
// git's parse-options do ("--upload-pac" is "--upload-pack"). An abbreviation
// that could also stand for a dangerous option does not resolve.
func (s optSpec) resolveLong(name string) (string, argKind, bool) {
	if k, ok := s.long[name]; ok {
		return name, k, true
	}
	if name == "" || hasLongPrefix(s.danger, name) {
		return "", argNone, false
	}
	var full string
	var kind argKind
	n := 0
	for l, k := range s.long {
		if strings.HasPrefix(l, name) {
			full, kind = l, k
			n++
		}
	}
	return full, kind, n == 1
}

// hasLongPrefix reports whether name equals or abbreviates one of names.
func hasLongPrefix(names []string, name string) bool {
	for _, d := range names {
		if strings.HasPrefix(d, name) {
			return true
		}
	}
	return false
}

// parse validates args the way GNU getopt_long does: options may follow
// operands and "--" ends options. Besides the operands it returns the option
// words that must also be checked as paths: those after the first operand (BSD
// tools stop reading options there and take them as file names) and those
// that contain a slash.
func (s optSpec) parse(args []string) (operands, paths []string, ok bool) {
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case a == "--":
			return append(operands, args[i+1:]...), paths, true
		case a == "-" || !strings.HasPrefix(a, "-"):
			operands = append(operands, a)
			i++
			continue
		}
		n, ok := s.optionWords(args[i:])
		if !ok {
			return nil, nil, false
		}
		if len(operands) > 0 {
			paths = append(paths, args[i:i+n]...)
		} else if strings.Contains(a, "/") {
			paths = append(paths, a)
		}
		i += n
	}
	return operands, paths, true
}

// leading counts the option words at the start of args, stopping at the first
// operand as POSIX getopt does (wrappers such as timeout and sudo parse this
// way). A "--" that ends the options is counted.
func (s optSpec) leading(args []string) (int, bool) {
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case a == "--":
			return i + 1, true
		case a == "-" || !strings.HasPrefix(a, "-"):
			return i, true
		}
		n, ok := s.optionWords(args[i:])
		if !ok {
			return 0, false
		}
		i += n
	}
	return len(args), true
}

// optionWords validates the option word args[0] and returns how many words it
// spans: 2 when its value is the next word.
func (s optSpec) optionWords(args []string) (int, bool) {
	a := args[0]
	if strings.HasPrefix(a, "--") {
		name, _, hasVal := strings.Cut(a[2:], "=")
		_, k, found := s.resolveLong(name)
		switch {
		case !found, k == argNone && hasVal:
			return 0, false
		case k == argRequired && !hasVal:
			return 2, len(args) >= 2
		}
		return 1, true
	}
	if s.numeric && isDigits(a[1:]) {
		return 1, true
	}
	for j := 1; j < len(a); j++ {
		k, found := s.short[a[j]]
		if !found {
			return 0, false
		}
		if k == argNone {
			continue
		}
		if j+1 == len(a) && k == argRequired {
			return 2, len(args) >= 2
		}
		break
	}
	return 1, true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
