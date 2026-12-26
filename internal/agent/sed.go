package agent

import (
	"regexp"
	"runtime"
	"slices"
	"strings"
)

var sedLong = opts("", "expression:", "in-place::", "quiet", "silent", "regexp-extended", "separate", "posix")

// sedOK accepts sed only when every script is made of s/re/repl/flags
// commands and every file is writable. GNU sed lets a bare -i stand alone,
// BSD sed takes the next word as the backup suffix; outside Linux the command
// must be safe under both readings.
func (e *evaluation) sedOK(args []string) (int, bool) {
	n, ok := e.sedDialectOK(args, false, true)
	if ok && runtime.GOOS != "linux" {
		var m int
		m, ok = e.sedDialectOK(args, true, true)
		n = min(n, m)
	}
	return n, ok && n > 0
}

// sedDialectOK splits args as GNU or BSD sed does. With edits every script
// must be made of s commands and every file be writable, and it returns the
// number of files; without, it is enough that no script can run a program.
func (e *evaluation) sedDialectOK(args []string, bsd, edits bool) (int, bool) {
	var scripts, files []string
	c := sedCursor{args: args, bsd: bsd}
	for ; c.i < len(args); c.i++ {
		a := args[c.i]
		if a == "--" {
			files = append(files, args[c.i+1:]...)
			break
		}
		if c.isFile(a, len(files) > 0) {
			files = append(files, a)
			continue
		}
		script, named, ok := c.optionWord(a)
		if !ok {
			return 0, false
		}
		if named {
			scripts = append(scripts, script)
		}
	}
	var hasScript bool
	scripts, files, hasScript = sedImplicitScript(scripts, files)
	if !hasScript {
		return 0, false
	}
	if !edits {
		return 0, sedScriptsPlain(scripts)
	}
	if !sedScriptsSafe(scripts) || !e.sedFilesWritable(files) {
		return 0, false
	}
	return len(files), true
}

// sedCursor reads the words of a sed call one at a time, as GNU or BSD sed
// does.
type sedCursor struct {
	args []string
	bsd  bool
	i    int // the word being read
}

// isFile reports whether a word is a file name: every word but an option, and
// past the first file BSD sed reads no more options.
func (c *sedCursor) isFile(a string, haveFiles bool) bool {
	return a == "-" || !strings.HasPrefix(a, "-") || c.bsd && haveFiles
}

// next takes the word after the one being read as the value of the option
// there, and reports whether there is one.
func (c *sedCursor) next() (string, bool) {
	if c.i++; c.i >= len(c.args) {
		return "", false
	}
	return c.args[c.i], true
}

// optionWord reads the option word a, long or short, and returns the script
// of an option that names one.
func (c *sedCursor) optionWord(a string) (script string, named, ok bool) {
	if strings.HasPrefix(a, "--") {
		return c.longOption(a)
	}
	return c.shortGroup(a)
}

// longOption reads the GNU long option in a, taking the next word as its value
// when it needs one and a has none.
func (c *sedCursor) longOption(a string) (script string, named, ok bool) {
	if c.bsd {
		return "", false, false
	}
	name, val, hasVal := strings.Cut(a[2:], "=")
	full, _, found := sedLong.resolveLong(name)
	switch {
	case !found:
		return "", false, false
	case full == "expression":
		if !hasVal {
			var got bool
			if val, got = c.next(); !got {
				return "", false, false
			}
		}
		return val, true, true
	case full == "in-place":
		return "", false, sedSuffixOK(val)
	case hasVal:
		return "", false, false
	}
	return "", false, true
}

// shortGroup reads the short options of the word a, one letter after another
// until one of them ends the word's options or is not one sed takes. It
// returns the script of the -e it reads, if it reads one.
func (c *sedCursor) shortGroup(a string) (script string, named, ok bool) {
	for j := 1; j < len(a); j++ {
		switch a[j] {
		case 'n', 'E', 'r', 's', 'u', 'z':
		case 'i':
			return "", false, c.inPlace(a[j+1:])
		case 'e':
			script, ok = c.expression(a[j+1:])
			return script, ok, ok
		default:
			return "", false, false
		}
	}
	return "", false, true
}

// inPlace reads the -i option, whose rest of the word is the backup suffix.
// BSD sed takes the next word as the suffix when it is empty.
func (c *sedCursor) inPlace(suffix string) bool {
	if c.bsd && suffix == "" {
		var ok bool
		if suffix, ok = c.next(); !ok {
			return false
		}
	}
	return sedSuffixOK(suffix)
}

// expression reads the -e option, whose script is the rest of the word or the
// next word when the rest is empty.
func (c *sedCursor) expression(script string) (string, bool) {
	if script == "" {
		var ok bool
		if script, ok = c.next(); !ok {
			return "", false
		}
	}
	return script, true
}

// sedImplicitScript takes the first file as the script when no option named
// one, and reports whether the call has a script at all.
func sedImplicitScript(scripts, files []string) ([]string, []string, bool) {
	if len(scripts) > 0 {
		return scripts, files, true
	}
	if len(files) == 0 {
		return nil, nil, false
	}
	return files[:1], files[1:], true
}

// sedScriptsPlain reports whether no script can run a program.
func sedScriptsPlain(scripts []string) bool {
	return !slices.ContainsFunc(scripts, func(s string) bool { return !isPlainSedScript(s) })
}

// sedScriptsSafe reports whether every script is made of s commands that edit.
func sedScriptsSafe(scripts []string) bool {
	for _, s := range scripts {
		if !isSafeSedScript(s) {
			return false
		}
	}
	return true
}

// sedFilesWritable reports whether sed can edit every file of the call.
func (e *evaluation) sedFilesWritable(files []string) bool {
	for _, f := range files {
		// An empty name cannot be opened, so sed only reports an error.
		if f != "" && !e.paths.writable(f) {
			return false
		}
	}
	return true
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
	for {
		s = strings.TrimLeft(s, " \t\n;")
		if s == "" {
			return true
		}
		n, ok := sedSubstitution(s)
		if !ok || n < len(s) && strings.IndexByte(" \t\n;", s[n]) < 0 {
			return false
		}
		s = s[n:]
	}
}

// sedPrints is a command that only prints, deletes or moves text.
var sedPrints = regexp.MustCompile(`^[pPdDqQnNhHgGx=](?:[ \t\n;}]|$)`)

// sedText is an a, i or c command: the rest of the line, with the lines a "\"
// joins to it, is its text.
var sedText = regexp.MustCompile(`(?s)^[aic](?:\\.|[^\\\n])*`)

// isPlainSedScript reports whether nothing in s can run a program, as GNU
// sed's e command and e flag do: it holds only addresses, blocks, s and y
// commands and commands that add, print, delete or move text.
func isPlainSedScript(s string) bool {
	// A script with a part kode cannot read may hold any command there.
	if strings.ContainsAny(s, oneWord+anyWords) {
		return false
	}
	for {
		s = strings.TrimLeft(s, " \t\n;{}")
		if s == "" {
			return true
		}
		n, ok := sedAddress(s)
		if !ok {
			return false
		}
		s = s[n:]
		if jump := sedJump.FindString(s); jump != "" {
			s = s[len(jump):]
			// BSD sed reads the rest of the line as the name and runs none of
			// it, so no later line may be read differently for that.
			if !strings.HasSuffix(jump, "\n") && strings.Contains(s, "\n") {
				return false
			}
			continue
		}
		if strings.HasPrefix(s, "{") || sedPrints.MatchString(s) {
			s = s[1:]
			continue
		}
		if text := sedText.FindString(s); text != "" {
			s = s[len(text):]
			continue
		}
		if strings.HasPrefix(s, "y") {
			n, ok = sedReplacement(s, 'y', bracketsPlain)
		} else {
			// GNU sed cuts the expression at a delimiter a bracket holds and
			// fails to compile it, so only the other reading can run.
			n, ok = sedReplacement(s, 's', bracketsHold)
		}
		if !ok || n < len(s) && strings.IndexByte(" \t\n;}", s[n]) < 0 {
			return false
		}
		s = s[n:]
	}
}

// sedJump is a label or a jump to one. The name ends at ";", a newline or the
// end of the script; "}" may follow it, which some versions count to the name.
var sedJump = regexp.MustCompile(`^[:btT][ \t]*[A-Za-z0-9_.-]*[ \t]*(?:\}[ \t]*)*(?:;|\n|$)`)

var sedLineAddress = regexp.MustCompile(`^(?:\d+~\d+|[+~]?\d+|\$)`)

// sedAddress returns the length of the address or range at the start of s,
// "!" and blanks included; ok is false when a regular expression in it cannot
// be read.
func sedAddress(s string) (int, bool) {
	i := 0
	for range 2 {
		delim := i
		if strings.HasPrefix(s[i:], `\`) {
			delim++ // "\%re%" names its own delimiter
		}
		if delim < len(s) && (s[delim] == '/' || delim > i && sedDelimiter(s[delim])) {
			end, ok := sedDelimited(s, delim+1, s[delim], 1, bracketsApart)
			if !ok {
				return 0, false
			}
			i = end
		} else {
			i += len(sedLineAddress.FindString(s[i:]))
		}
		if i == 0 || !strings.HasPrefix(s[i:], ",") {
			break
		}
		i++
	}
	return len(s) - len(strings.TrimLeft(s[i:], " \t!")), true
}

// sedBracket is a bracket expression whose end every sed agrees on: no
// backslash in front of a bracket, no second "^" at the start, and "[" opens a
// [:name:] class or stands for itself, which it does unless ":", "." or "="
// follows. "]" may come first, as plain text; the first item excludes "^" so
// "[^]" never matches as a whole.
var sedBracket = regexp.MustCompile(`^\[\^?(?:(?:\]|[^\]\[^\\\n]|\[:[a-z]+:\]|\\[^\]\[\n]|\[+[^\]\[^:.=\\\n])` +
	`(?:[^\]\[\\\n]|\[:[a-z]+:\]|\\[^\]\[\n]|\[+[^\]\[:.=\\\n])*\[*|\[+)\]`)

// sedSubstitution returns the length of the s command at the start of s, flags
// included, as sed scripts that edit files must be read.
func sedSubstitution(s string) (int, bool) {
	return sedReplacement(s, 's', bracketsApart)
}

// sedReplacement is sedSubstitution for the command named name, which is s or
// y: two fields between delimiters and, after s, flags.
func sedReplacement(s string, name byte, brackets sedBrackets) (int, bool) {
	if len(s) < 2 || s[0] != name {
		return 0, false
	}
	d := s[1]
	if !sedDelimiter(d) {
		return 0, false
	}
	i, ok := sedDelimited(s, 2, d, 2, brackets)
	if !ok {
		return 0, false
	}
	if name == 's' {
		return len(s) - len(strings.TrimLeft(s[i:], "gpIi0123456789")), true
	}
	return i, true
}

// sedDelimiter reports whether d may delimit an expression of one's choosing.
func sedDelimiter(d byte) bool {
	return d != '\\' && d != '\n' && d != ' ' && (d < 'a' || d > 'z') && (d < 'A' || d > 'Z') && (d < '0' || d > '9')
}

// sedBrackets says how "[" is read in the first field of a command.
type sedBrackets uint8

const (
	bracketsApart sedBrackets = iota // a bracket may not hold the delimiter
	bracketsHold                     // it may, as BSD sed reads it
	bracketsPlain                    // "[" is plain text, as in y
)

// sedDelimited reads parts fields of s from i, each ended by d, and returns
// the index after the last. The first field is a regular expression: BSD sed
// reads a delimiter inside a bracket expression as plain text and GNU sed does
// not, so a bracket whose end is unclear is refused.
func sedDelimited(s string, i int, d byte, parts int, brackets sedBrackets) (int, bool) {
	for part := 0; part < parts; {
		switch {
		case i >= len(s):
			return 0, false
		case s[i] == '\\':
			i += 2
		case s[i] == d:
			i++
			part++
		case s[i] == '[' && part == 0 && brackets != bracketsPlain:
			m := sedBracket.FindString(s[i:])
			if m == "" || brackets == bracketsApart && strings.IndexByte(m, d) >= 0 {
				return 0, false
			}
			i += len(m)
		default:
			i++
		}
	}
	return i, true
}
