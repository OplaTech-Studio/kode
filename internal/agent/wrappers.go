package agent

import (
	"fmt"
	"strings"
)

// wrapperSpec describes a command that runs another command given as its
// arguments.
type wrapperSpec struct {
	opts      optSpec
	fixedArgs int // words between the options and the command, as timeout's duration
	// transparent wrappers do not change what the inner command may do, so the
	// inner command is judged on its own.
	transparent bool
	env         bool // NAME=value words may precede the command
	// keyword marks zsh's repeat: the fixed argument is its count, and what
	// follows is a command of its own, assignments and "{" included.
	keyword bool
}

var wrappers = map[string]wrapperSpec{
	"timeout":    {opts: opts("vs:k:", "signal:", "kill-after:", "preserve-status", "foreground", "verbose"), fixedArgs: 1, transparent: true},
	"nice":       {opts: opts("n:#", "adjustment:"), transparent: true},
	"nohup":      {transparent: true},
	"stdbuf":     {opts: opts("i:o:e:", "input:", "output:", "error:"), transparent: true},
	"caffeinate": {opts: opts("dimsut:w:"), transparent: true},
	"command":    {opts: opts("pvV"), transparent: true},
	"builtin":    {transparent: true},
	"exec":       {opts: opts("cla:"), transparent: true},
	"noglob":     {transparent: true},
	"nocorrect":  {transparent: true},
	"-":          {transparent: true},
	"time":       {opts: opts("p"), transparent: true},
	"repeat":     {fixedArgs: 1, transparent: true, keyword: true},
	"env":        {opts: opts("i0vu:C:S:P:", "ignore-environment", "null", "unset:", "chdir:", "split-string:"), transparent: true, env: true},
	"sudo":       {opts: opts("AbEeHKkLlnPSsVvC:g:h:p:R:r:T:U:u:D:")},
	"doas":       {opts: opts("Lnsa:C:u:")},
	"xargs":      {opts: opts("0oprtxE:I:J:L:n:P:R:S:s:d:")},
}

// unwrapStrict strips the wrappers in front of a command before it is judged
// for auto-approval. It refuses wrappers that change privileges or feed
// arguments (sudo, doas, xargs), options it does not know, env assignments, and
// a wrapper with nothing to run, so a bare wrapper can never be approved or
// persisted with [p].
func unwrapStrict(argv []string) (inner []string, wrapped bool, why string) {
	for {
		name := argv[0]
		w, ok := wrappers[normCmd(name)]
		if !ok {
			return argv, wrapped, ""
		}
		if !w.transparent {
			return nil, true, fmt.Sprintf("%q runs another command with changed privileges or arguments", name)
		}
		n, ok := w.opts.leading(argv[1:])
		if !ok || (w.env && n > 0) {
			return nil, true, fmt.Sprintf("%q is used with options that require approval", name)
		}
		rest := argv[1+n:]
		if w.env && len(rest) > 0 && isAssignment(rest[0]) {
			return nil, true, "inline environment assignment requires approval"
		}
		if len(rest) <= w.fixedArgs {
			return nil, true, fmt.Sprintf("%q has no command to run", name)
		}
		// zsh evaluates the count as arithmetic, which can run commands.
		if w.keyword && (!allDigits(rest[0]) || beforeCommand(rest[1])) {
			return nil, true, fmt.Sprintf("%q is used in a form that requires approval", name)
		}
		argv, wrapped = rest[w.fixedArgs:], true
	}
}

// onlyLooksUp reports whether "command" with args says where a program is, as
// "command -v bash" and "command -pV bash" do, and runs nothing.
func onlyLooksUp(args []string) bool {
	for _, a := range args {
		if len(a) < 2 || a[0] != '-' || strings.Trim(a[1:], "pvV") != "" {
			return false
		}
		if strings.ContainsAny(a, "vV") {
			return true
		}
	}
	return false
}

// unwrapLiberal strips one wrapper for deny and ask matching. It skips options
// it cannot parse instead of giving up, so "timeout --weird 5 rm -rf /" still
// reaches "rm -rf /".
func unwrapLiberal(argv []string) ([]string, bool) {
	w, ok := wrappers[normCmd(argv[0])]
	if !ok {
		return nil, false
	}
	rest := argv[1:]
	if normCmd(argv[0]) == "command" && onlyLooksUp(rest) {
		return nil, false
	}
	n, ok := w.opts.leading(rest)
	if !ok {
		for n = 0; n < len(rest) && strings.HasPrefix(rest[n], "-") && rest[n] != "-"; n++ {
			if rest[n] == "--" {
				n++
				break
			}
		}
	}
	rest = rest[n:]
	for w.env && len(rest) > 0 && isAssignment(rest[0]) {
		rest = rest[1:]
	}
	if len(rest) <= w.fixedArgs {
		return nil, false
	}
	rest = rest[w.fixedArgs:]
	for w.keyword && len(rest) > 0 && beforeCommand(rest[0]) {
		rest = rest[1:]
	}
	return rest, len(rest) > 0
}

// beforeCommand reports whether s may stand between repeat's count and the
// command it runs.
func beforeCommand(s string) bool {
	return s == "{" || s == "!" || isAssignment(s)
}

func isAssignment(s string) bool {
	name, _, ok := strings.Cut(s, "=")
	if !ok || name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}
