package sandbox

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// The Landlock rule builders live in a file without a build tag so they can be
// unit-tested on any host; only landlock_linux.go applies them.

// landlockStatus describes what Landlock at the given ABI actually enforces.
// Below ABI 4 Landlock cannot restrict TCP, so the backend is reported as
// unavailable rather than pretending network is off: kode then asks before
// every command, exactly as on a host with no sandbox at all.
func landlockStatus(abi int) Status {
	switch {
	case abi <= 0:
		return Status{Backend: "landlock", Detail: "kernel Landlock LSM disabled or unsupported"}
	case abi < 4:
		return Status{
			Backend:  "landlock",
			Detail:   fmt.Sprintf("Landlock ABI %d cannot isolate network (needs ABI 4, Linux 6.7+)", abi),
			Coverage: fmt.Sprintf("landlock ABI %d: filesystem only, network NOT isolated", abi),
		}
	}
	sockets := "local sockets are open to them only while you debug"
	if abi >= 9 {
		sockets = "the local sockets of other programs are closed to them"
	}
	signals := "; they can end other programs of yours, as this version of Linux cannot forbid it"
	if abi >= 6 {
		signals = ""
	}
	return Status{
		Available: true,
		Backend:   "landlock",
		Detail:    fmt.Sprintf("Landlock ABI v%d", abi),
		Coverage: fmt.Sprintf("commands write only in this project and its temporary folder, and not into the hooks and config of git, "+
			"which is why git add and git commit fail in them; they cannot read your keys and sign-ins, and have no network unless they need it; %s%s (landlock %d)", sockets, signals, abi),
	}
}

// gitCodeEntries are the parts of a git directory that make git run commands
// (hooks, core.fsmonitor/core.hooksPath in config, a commondir redirect to
// another config) or change what it reads (info/attributes).
var gitCodeEntries = map[string]bool{
	"hooks": true, "info": true, "config": true, "config.worktree": true, "commondir": true,
}

// landlockWritablePaths lists the paths under worktree to grant read-write.
// Landlock only adds rights (a grant on a directory covers everything below
// it), so .git cannot be carved out of a grant on the worktree. Instead each
// top-level entry except .git is granted, plus each entry of the git
// directory except gitCodeEntries. Limitations that follow, and that Seatbelt
// does not share:
//   - the worktree root itself has no grant, so commands cannot create, rename
//     or delete top-level entries, unless guardByMounts protects .git instead;
//   - creating .git/index.lock or HEAD.lock needs a grant on .git, which would
//     also cover .git/config, so git add/commit/checkout fail in the sandbox;
//   - nested repositories (sub/.git) sit inside a granted entry and stay
//     writable.
//
// Symlinks are never granted: Landlock would resolve them and grant their
// target, which may be .git or a directory outside the worktree. Entries in
// or above a denied path are skipped or descended into, as for reads.
func landlockWritablePaths(worktree string, canonDenies []string) (dirs, files []string) {
	entries, err := os.ReadDir(worktree)
	if err != nil {
		return nil, nil
	}
	for _, e := range entries {
		p := filepath.Join(worktree, e.Name())
		switch {
		case e.Type()&fs.ModeSymlink != 0:
		case e.Name() == ".git":
			// A .git file (linked worktree) is a "gitdir:" pointer: keep it read-only.
			if e.IsDir() {
				addGitDirWritePaths(p, canonDenies, &dirs, &files)
			}
		default:
			addGrants(p, e.IsDir(), canonDenies, &dirs, &files)
		}
	}
	return dirs, files
}

// addGrants grants p, or what is below it when something there is denied.
func addGrants(p string, isDir bool, canonDenies []string, dirs, files *[]string) {
	switch {
	case slices.Contains(canonDenies, p):
	case slices.ContainsFunc(canonDenies, func(d string) bool { return underAny(d, []string{p}) }):
		entries, err := os.ReadDir(p)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.Type()&fs.ModeSymlink == 0 {
				addGrants(filepath.Join(p, e.Name()), e.IsDir(), canonDenies, dirs, files)
			}
		}
	case isDir:
		*dirs = append(*dirs, p)
	default:
		*files = append(*files, p)
	}
}

// addGitDirWritePaths grants the entries of a git directory (one holding HEAD)
// except gitCodeEntries. Directories without HEAD, and modules/ and
// worktrees/, are containers of further git directories (submodule names may
// contain slashes), so they are descended into instead of granted. A grant to write
// lets a command read too, so nothing denied gets one.
func addGitDirWritePaths(dir string, canonDenies []string, dirs, files *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	_, headErr := os.Lstat(filepath.Join(dir, "HEAD"))
	isGitDir := headErr == nil
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		switch {
		case e.Type()&fs.ModeSymlink != 0, slices.Contains(canonDenies, p):
		case !isGitDir || e.Name() == "modules" || e.Name() == "worktrees":
			if e.IsDir() {
				addGitDirWritePaths(p, canonDenies, dirs, files)
			}
		case gitCodeEntries[e.Name()]:
		default:
			addGrants(p, e.IsDir(), canonDenies, dirs, files)
		}
	}
}
