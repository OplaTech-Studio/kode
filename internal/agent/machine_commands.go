package agent

import (
	"regexp"
	"slices"
	"strings"
)

// machineCmds tell how the machine does: its programs, memory, disks, battery and open
// ports. They run without asking like readOnlyCmds, and take no operand for a file. An
// option is left out when it writes, goes on for ever or shows the environment of
// programs, which often holds keys.
var machineCmds = map[string]optSpec{
	"ps": opts("AaCcefHhjLlMmrSTvwXxZ"+"G:g:N:O:o:p:q:s:t:U:u:",
		"cols:", "columns:", "forest", "format:", "headers", "lines:", "no-headers", "pid:", "ppid:", "rows:", "sort:", "user:", "width:"),
	"pgrep":    opts("afilnovxc"+"g:G:P:s:t:u:U:", "count", "full", "ignore-case", "list-full", "list-name", "newest", "oldest", "parent:", "exact"),
	"top":      opts("bcFHhiRSu" + "d:E:e:l:n:O:o:p:s:U:w:"),
	"lsof":     opts("abnOPRtUVwl" + "c:d:g:i::p:s:u:"),
	"df":       opts("aHhIiklmPTYgb"+"t:x:", "all", "block-size:", "human-readable", "inodes", "local", "output::", "portability", "print-type", "si", "total", "type:"),
	"free":     opts("bghklmtwvL", "bytes", "gibi", "giga", "human", "kibi", "kilo", "lohi", "mebi", "mega", "si", "total", "wide"),
	"vm_stat":  opts(""),
	"uptime":   opts("ps", "pretty", "since"),
	"nproc":    opts("", "all"),
	"lscpu":    opts("eJpx", "extended::", "json", "parse::"),
	"lsblk":    opts("abdefilmnOpPrSt"+"o:", "all", "bytes", "fs", "json", "list", "output:", "paths"),
	"sw_vers":  opts("", "buildVersion", "productName", "productVersion"),
	"arch":     opts(""),
	"hostname": opts("fs"),
	"pmset":    opts("g"),
	"sysctl":   opts("aeNnq", "all", "names", "values"),
}

// showsMachine reports whether cmd with args only tells about the machine.
func showsMachine(cmd string, args []string) bool {
	spec, ok := machineCmds[cmd]
	if !ok {
		return false
	}
	operands, _, ok := spec.parse(args)
	if !ok {
		return false
	}
	switch cmd {
	case "ps":
		return !psShowsEnvironment(args, operands)
	case "pgrep":
		return true
	case "top": // else it takes the screen and does not end
		return givesOption(args, "-l -b")
	case "lsof": // of ports: what else is open are files anywhere
		return givesOption(args, "-i")
	case "pmset": // pmset sets, but for -g
		return len(args) > 0 && args[0] == "-g" && len(operands) <= 1
	case "sysctl":
		return !slices.ContainsFunc(operands, func(o string) bool { return strings.ContainsRune(o, '=') })
	case "df":
		return true
	}
	return len(operands) == 0
}

// psEvery matches an option word of ps that means the same in every reading.
var psEvery = regexp.MustCompile(`^-(?:-.*|[AaeFfHjLlMmTwy]*(?:o.*)?)$`)

// psShowsEnvironment reports whether ps may print the environment of programs: for an "e"
// without a dash, or for a column. The ps of Linux takes "-auxe" for "auxe" when there is
// no user xe, so an "e" stands only beside options that it cannot read in two ways.
func psShowsEnvironment(args, operands []string) bool {
	every := slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "e")
	})
	return slices.ContainsFunc(operands, func(o string) bool { return every || strings.ContainsAny(o, "eE") }) ||
		slices.ContainsFunc(args, func(a string) bool {
			return strings.Contains(strings.ToLower(a), "env") || every && strings.HasPrefix(a, "-") && !psEvery.MatchString(a)
		})
}

// awkReadOnlyOK reports whether awk only prints what it works out of readable files, and
// how many of them there are.
func (e *evaluation) awkReadOnlyOK(args []string) (int, bool) {
	at, ok := awkProgramAt(args)
	if !ok || awkProgramRuns(args[at]) {
		return 0, false
	}
	code, _ := awkCode(args[at]) // it can be read, as awkProgramRuns says
	code = strings.ReplaceAll(code, "\\\n", "")
	for _, word := range []string{"ARGV", "ENVIRON", "PROCINFO", "getline"} {
		if strings.Contains(code, word) {
			return 0, false
		}
	}
	// Behind a print, ">" is where it writes to, and else it compares.
	if at := strings.Index(code, "print"); at >= 0 && strings.Contains(code[at:], ">") {
		return 0, false
	}
	files := args[at+1:]
	if slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, "-") }) {
		return 0, false
	}
	return len(files), e.paths.allReadable(files)
}
