package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// Auto mode with an OS sandbox lets a command read some paths outside the
// workspace without asking. The sandbox already confines writes to the
// worktree and the project tmp dir, blocks the network unless the command
// was approved for it, and makes credential stores under the home directory
// unreadable. What is left to guard is what a prompt-injected model could read
// into its context and pass on later (in a file it writes, or a network
// command the person approves without reading closely). So reads are allowed
// only from system locations that hold software, documentation and machine
// state, never from the home directory, other users' homes, per-process
// files under /proc, /tmp, /var, /run or mounted volumes, and never from
// files under /etc whose names suggest keys or passwords.

// wordUse is how a command uses a word that may name a path; a larger value
// wins when several apply.
type wordUse uint8

const (
	useRead  wordUse = iota
	useList          // an ls operand: only names and metadata are read
	useChdir         // a cd or pushd target: later relative paths move with it
	useWrite         // a redirection target or an operand of a writing command
)

// systemTrees hold installed software, headers and documentation: anything
// below them may be read, listed or searched recursively.
var systemTrees = []string{
	"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
	"/nix/store", "/snap", "/System", "/opt/homebrew", "/Library/Developer", "/Applications",
}

// etcSecretWords mark files and directories under /etc that may hold keys,
// password hashes or connection secrets. Most of them are readable only by
// root anyway; auto mode asks rather than rely on that.
var etcSecretWords = []string{
	"shadow", "sudoers", "master.passwd", "opasswd", "spwd", "key", "secret", "credential",
	"token", "password", "private", "netrc", "environment", "system-connections", "wpa_supplicant",
}

// procFiles are files directly under /proc that describe the machine.
var procFiles = map[string]bool{
	"meminfo": true, "cpuinfo": true, "loadavg": true, "stat": true, "uptime": true, "version": true,
	"mounts": true, "swaps": true, "filesystems": true, "partitions": true, "diskstats": true,
	"vmstat": true, "zoneinfo": true, "buddyinfo": true, "cgroups": true, "devices": true,
	"interrupts": true, "softirqs": true, "net/dev": true,
}

// procTrees are directories under /proc that may be read whole.
var procTrees = []string{"pressure", "sys"}

// procPidFiles are the per-process files that hold no secrets. environ,
// cmdline, mem, maps, auxv, fd, cwd, root and the rest ask.
var procPidFiles = map[string]bool{"status": true, "stat": true, "statm": true, "limits": true, "cgroup": true, "comm": true}

// sysTrees are directories under /sys that may be read whole.
var sysTrees = []string{"fs/cgroup", "class", "devices/system/cpu", "devices/system/node"}

// writesTarget reports whether a redirection writes to its word.
func writesTarget(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.DplOut, syntax.RdrClob,
		syntax.AppClob, syntax.RdrAll, syntax.RdrAllClob, syntax.AppAll, syntax.AppAllClob:
		return true
	}
	return false
}

// markOperandUses records how call uses its words: written by a writing
// command (dd only through of=), changed to by cd or pushd, listed by ls.
// Words after one kode cannot read count as written for a writing command.
func markOperandUses(call *syntax.CallExpr, uses map[*syntax.Word]wordUse) {
	set := func(w *syntax.Word, u wordUse) {
		uses[w] = max(uses[w], u)
	}
	use := useRead
	words := readCall(call.Args)
	for _, view := range slices.Concat(ruleViews(words.known), ruleViews(words.held)) {
		switch cmd := normCmd(view[0]); {
		case writesOperands(cmd, view):
			use = max(use, useWrite)
		case chdirCmds[cmd]:
			use = max(use, useChdir)
		case cmd == "ls":
			use = max(use, useList)
		case cmd == "dd":
			for _, w := range call.Args[1:] {
				if text, ok := literalText(w); !ok || strings.HasPrefix(text, "of=") {
					set(w, useWrite)
				}
			}
		}
	}
	if use == useRead {
		return
	}
	for _, w := range call.Args[1:] {
		set(w, use)
	}
}

// maxGlobMatches bounds how many matches of an absolute glob are checked one
// by one; a larger glob is judged by the directory it starts in.
const maxGlobMatches = 64

// systemReadOK reports whether auto mode may let the sandbox use the outside
// path s without asking. partial means the text was cut back at an expansion
// kode cannot read, so that anything may be meant. A plain absolute glob
// ("/etc/*-release") is expanded and every match checked; any other glob is
// judged like a partial path from its first wildcard on, and not at all with a
// ".." after that. Directories other
// than systemTrees may only be listed, because a recursive read or a cd into
// them could reach what their files may not.
func (c *pathChecker) systemReadOK(s string, use wordUse, partial bool) bool {
	if c == nil || use >= useChdir || partial {
		return false
	}
	i := strings.IndexAny(s, "*?[")
	if i < 0 {
		return c.pathReadOK(s, use, partial)
	}
	// A glob with no match today is judged by its directory: the files it
	// names may exist by the time the shell expands it.
	if matches, ok := plainGlob(s); ok && len(matches) > 0 && !kernelPath(filepath.Clean(s)) {
		return !slices.ContainsFunc(matches, func(m string) bool { return !c.pathReadOK(m, use, partial) })
	}
	if pathguard.HasParentStep(s[i:]) {
		return false
	}
	s = s[:max(strings.LastIndexByte(s[:i], '/'), 0)]
	return s != "" && (c.inPackages(s) || c.pathReadOK(s, use, true))
}

// plainGlob expands an absolute pattern made only of letters, digits, ".",
// "_", "-", "/", "*" and "?", whose zsh matches are a subset of Go's (Go's
// "*" also matches dot files). Other patterns (zsh qualifiers, brackets) and
// globs with more than maxGlobMatches matches are not expanded, nor are globs
// under /proc and /sys, whose entries come and go with processes.
func plainGlob(pattern string) ([]string, bool) {
	if !filepath.IsAbs(pattern) || strings.Trim(pattern, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-/*?") != "" {
		return nil, false
	}
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) > maxGlobMatches {
		return nil, false
	}
	return matches, true
}

// pathReadOK is systemReadOK for a path without wildcards.
func (c *pathChecker) pathReadOK(s string, use wordUse, partial bool) bool {
	if !partial && (c.inPackages(s) || c.inAllowedReadDir(s) || c.skillDirOf(c.landsAt(s)) != "") {
		return true
	}
	listing := use == useList && !partial
	if filepath.IsAbs(s) {
		lit := filepath.Clean(s)
		if kernelPath(lit) {
			// The kernel makes the links under /proc and /sys (/proc/self is a
			// pid), so they are judged as written, ".." refused.
			return !pathguard.HasParentStep(s) && kernelReadOK(lit, listing, partial)
		}
		if !hostReadOK(unprivate(lit), listing, partial || isDir(lit)) {
			return false
		}
	}
	loc, err := c.guard.Locate(s)
	if err != nil {
		return false
	}
	if kernelPath(loc.Abs) {
		return kernelReadOK(loc.Abs, listing, partial)
	}
	return !c.inHome(loc.Abs) && hostReadOK(unprivate(loc.Abs), listing, partial || isDir(loc.Abs))
}

// inHome reports whether abs is the user's home directory, inside it, or one
// of its ancestors (so a recursive read of "/" asks), by file identity.
func (c *pathChecker) inHome(abs string) bool {
	for _, root := range []string{"/home", "/Users", "/root", "/var/root"} {
		if within(abs, root) {
			return true
		}
	}
	g, err := pathguard.New(c.home, "")
	if err != nil {
		return true
	}
	if loc, err := g.Locate(abs); err != nil || loc.InWorktree {
		return true
	}
	target, err := os.Stat(abs)
	if err != nil {
		return false
	}
	home, err := filepath.EvalSymlinks(c.home)
	if err != nil {
		return true
	}
	return upwards(home, sameAs(target))
}

func sameAs(file os.FileInfo) func(p string) bool {
	return func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && os.SameFile(info, file)
	}
}

// upwards reports whether is holds for dir or a directory above it.
func upwards(dir string, is func(string) bool) bool {
	for ; !is(dir); dir = filepath.Dir(dir) {
		if filepath.Dir(dir) == dir {
			return false
		}
	}
	return true
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// unprivate maps macOS's /private/etc, /private/var and /private/tmp back to
// the names their links have.
func unprivate(p string) string {
	if rest, ok := strings.CutPrefix(p, "/private/"); ok {
		return "/" + rest
	}
	return p
}

// within reports whether p is root or lies below it; root is a fixed system
// directory, not something a repository controls.
func within(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

func kernelPath(p string) bool {
	return within(p, "/proc") || within(p, "/sys")
}

// hostReadOK judges a resolved path outside /proc and /sys: systemTrees
// whole, and /etc except names in etcSecretWords, where a directory may only
// be listed.
func hostReadOK(p string, listing, dir bool) bool {
	for _, root := range systemTrees {
		if within(p, root) {
			return true
		}
	}
	if !within(p, "/etc") {
		return false
	}
	lower := strings.ToLower(p)
	for _, word := range etcSecretWords {
		if strings.Contains(lower, word) {
			return false
		}
	}
	return !dir || listing
}

// kernelReadOK judges a path under /proc or /sys against the allowlists. The
// /proc and /sys directories and the parents of sysTrees may be listed.
func kernelReadOK(p string, listing, partial bool) bool {
	if rel, ok := strings.CutPrefix(p, "/proc"); ok {
		rel = strings.TrimPrefix(rel, "/")
		switch {
		case rel == "":
			return listing
		case underAny(rel, procTrees):
			return true
		case partial:
			return false
		case procFiles[rel]:
			return true
		}
		pid, file, ok := strings.Cut(rel, "/")
		return ok && procPidFiles[file] && (pid == "self" || pid == "thread-self" || allDigits(pid))
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(p, "/sys"), "/")
	if underAny(rel, sysTrees) {
		return true
	}
	return listing && slices.ContainsFunc(sysTrees, func(t string) bool {
		return rel == "" || strings.HasPrefix(t, rel+"/")
	})
}

func underAny(rel string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return within(rel, r) })
}

func allDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
