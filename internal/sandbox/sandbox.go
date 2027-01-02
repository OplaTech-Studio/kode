// Package sandbox wraps child processes (shell commands and project post-edit
// hooks) in OS-level filesystem and network confinement: Seatbelt on macOS and
// Landlock (via a kode __sandbox intermediate helper) on Linux.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// HelperSubcommand is the hidden internal CLI subcommand used on Linux to apply
// irrevocable Landlock rules before exec'ing the target binary.
const HelperSubcommand = "__sandbox"

// Policy defines filesystem and network boundaries for a sandboxed child process.
type Policy struct {
	WorktreeRoot    string   `json:"worktree_root"`
	ProjectTmpDir   string   `json:"project_tmp_dir"`
	ExtraWritePaths []string `json:"extra_write_paths,omitempty"`
	// AddedDirs are writable like the worktree, git metadata excepted.
	AddedDirs []string `json:"added_dirs,omitempty"`
	// GitWritePaths are git metadata directories outside the worktree that
	// commits need (see config.WorkspacePaths.GitWritePaths). Only Seatbelt
	// honors them, because its rule that keeps hooks, config and commondir
	// read-only still applies inside them; Landlock cannot carve those out, so
	// on Linux they stay read-only and commits fail, as in the main worktree.
	GitWritePaths []string `json:"git_write_paths,omitempty"`
	// GitIndexDir is a git admin directory in which only the index may be
	// written (see config.WorkspacePaths.GitIndexDir). Landlock cannot grant a
	// file that git replaces, so on Linux it stays read-only.
	GitIndexDir   string   `json:"git_index_dir,omitempty"`
	DenyReadPaths []string `json:"deny_read_paths,omitempty"`
	// ReadOnlyPaths stay readable (never writable) even inside DenyReadPaths:
	// kode's own logs in the project state dir, Go's `go env -w` file, and the
	// directories of skills. What is denied inside one of them stays denied.
	ReadOnlyPaths []string `json:"read_only_paths,omitempty"`
	// NoWritePaths may be read and not changed, though they lie in the worktree: what runs by
	// itself in a home that the worktree holds (config.HomePrograms).
	NoWritePaths []string `json:"no_write_paths,omitempty"`
	AllowNetwork bool     `json:"allow_network"`
	// ClosedSockets are the sockets of container daemons, or directories that hold them. A
	// daemon starts whatever it is told outside the sandbox, so not even a command with
	// network reaches one. Linux covers those that are there, where it has mounts.
	ClosedSockets []string `json:"closed_sockets,omitempty"`
	// AllowLocalDebug permits a debug adapter inside the sandbox to trace child
	// processes in the same sandbox instance (macOS system-debug, same-sandbox
	// task ports, and loopback-only sockets for Apple's debugserver stub) while
	// keeping external network off and workspace write confinement intact.
	AllowLocalDebug bool `json:"allow_local_debug,omitempty"`
	// AllowAttach also lets the debugger trace processes outside the sandbox.
	// Only the adapter of a debug_attach the user agreed to gets it, and nothing
	// of the repository runs beside that one.
	AllowAttach bool `json:"allow_attach,omitempty"`
	// SeeProcesses lets the command run ps, top, lsof and pgrep of macOS, which show
	// what runs on the machine and change nothing. The first two are setuid, so they
	// have to leave the sandbox. They also show what other programs were started with, so
	// a command with network never gets this. Linux needs nothing for it.
	SeeProcesses bool `json:"see_processes,omitempty"`
	// LocalUnixSockets lets commands connect to and listen at AF_UNIX sockets in
	// directories owned by kode (for example a 0700 DAP transport dir).
	LocalUnixSockets []string `json:"local_unix_sockets,omitempty"`
	// PrivateLoopback asks for a network of the command's own, with nothing but its
	// loopback: a test can then open a port and connect to it, and still reaches
	// neither the internet nor what listens on this machine. Wrap takes it back
	// where the system has no such thing, as macOS.
	PrivateLoopback bool `json:"private_loopback,omitempty"`
	// Terminal is the pseudo-terminal that kode made for the command, such as
	// /dev/ttys012. The command may use it and make terminals of its own, but reaches
	// none that somebody else has.
	Terminal string `json:"terminal,omitempty"`
	// OwnMounts tells the Linux helper that it may mount; Wrap sets it.
	OwnMounts bool `json:"own_mounts,omitempty"`
}

// Status describes OS sandbox support on the current host.
type Status struct {
	Available bool
	Backend   string
	Detail    string
	// Coverage states in one line what the backend really enforces on this
	// host, gaps included, for /doctor. It may be set when Available is false
	// to say what the kernel offers and why that is not enough.
	Coverage string
	// Listens reports whether a command without network can open a port or a socket that
	// others of its own reach, as the kernel of a notebook does. nil where that is not known.
	Listens func(ctx context.Context) bool
	// Gap is what ordinary commands cannot do on this host, "" when that is
	// nothing. It is found out at the first call. nil when there is no gap.
	Gap func(ctx context.Context) string
}

// homeReadOnly are paths inside config.HomeSecrets that toolchains read: Go keeps
// `go env -w` settings (GOPRIVATE, GOFLAGS, GOTOOLCHAIN) there.
var homeReadOnly = []string{"Library/Application Support/go/env"}

// DefaultPolicy constructs the baseline sandbox policy for ws: writes confined to
// WorktreeRoot and ws.SandboxTmpDir, kode's logs (ws.TmpDir) read-only,
// credential stores and histories under the home directory (config.HomeSecrets)
// unreadable and unwritable, and network disabled unless allowNetwork is true.
func DefaultPolicy(ws config.WorkspacePaths, allowNetwork bool) Policy {
	var deny []string
	addUnique := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(deny, p) {
			deny = append(deny, p)
		}
	}

	addUnique(ws.HomeDir)
	for _, p := range ws.HiddenPaths {
		addUnique(p)
	}
	var readOnly, noWrite []string
	if strings.TrimSpace(ws.TmpDir) != "" {
		readOnly = append(readOnly, ws.TmpDir)
	}
	if ws.UserHomeDir != "" {
		for _, rel := range config.HomeSecrets {
			addUnique(filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel)))
		}
		for _, rel := range homeReadOnly {
			readOnly = append(readOnly, filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel)))
		}
		root := []string{CanonicalOrClean(ws.WorktreeRoot)}
		for _, rel := range config.HomePrograms {
			if p := filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel)); underAny(CanonicalOrClean(filepath.Dir(p)), root) {
				noWrite = append(noWrite, p)
			}
		}
	}

	return Policy{
		WorktreeRoot:  ws.WorktreeRoot,
		ProjectTmpDir: ws.SandboxTmpDir,
		GitWritePaths: ws.GitWritePaths,
		GitIndexDir:   ws.GitIndexDir,
		DenyReadPaths: deny,
		ReadOnlyPaths: readOnly,
		NoWritePaths:  noWrite,
		AllowNetwork:  allowNetwork,
		ClosedSockets: containerSockets(ws.UserHomeDir),
	}
}

// containerSockets are the places where the daemons of Docker, Podman, containerd and what is
// built on them listen, those in home first and those that the user has named last.
func containerSockets(home string) (out []string) {
	if home != "" {
		for _, rel := range []string{".docker/run", ".docker/desktop", ".colima", ".config/colima", ".orbstack/run", ".rd/docker.sock", ".lima", ".local/share/containers/podman"} {
			out = append(out, filepath.Join(home, filepath.FromSlash(rel)))
		}
	}
	// Without root they listen in the directory of the user, and Podman on macOS beside TMPDIR.
	own := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	out = append(out, filepath.Join(os.TempDir(), "podman"))
	for _, dir := range []string{"/run", "/var/run", own} {
		for _, name := range []string{"docker.sock", "docker", "containerd", "containerd-rootless", "podman", "crio", "cri-dockerd.sock", "k0s", "k3s", "buildkit"} {
			out = append(out, filepath.Join(dir, name))
		}
	}
	for _, socket := range config.ContainerSockets(home) {
		// What cannot be written into a profile would take the network from every command, and
		// where kode cannot look no command gets to.
		if at, err := CanonicalPath(socket); err == nil {
			if _, err := escapeSBPLString(at); err == nil {
				out = append(out, at)
			}
		}
	}
	return out
}

// CanonicalPath resolves symlinks on p or on its deepest existing ancestor when
// p (or trailing segments of p) has not been created on disk yet.
func CanonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("sandbox path is empty")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("abs %s: %w", p, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("eval symlinks %s: %w", abs, err)
	}

	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		resolvedParent, evalErr := filepath.EvalSymlinks(parent)
		if evalErr == nil {
			slices.Reverse(tail)
			parts := append([]string{resolvedParent}, tail...)
			return filepath.Join(parts...), nil
		}
		if !errors.Is(evalErr, fs.ErrNotExist) {
			return "", fmt.Errorf("eval symlinks %s: %w", parent, evalErr)
		}
		cur = parent
	}
}

// CanonicalOrClean is CanonicalPath, or p cleaned and absolute where that cannot be told.
func CanonicalOrClean(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	if c, err := CanonicalPath(p); err == nil {
		return c
	}
	abs, err := filepath.Abs(p)
	if err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// allOnTheWay are the places that decide what is read at each of paths: every link on the way, as
// another one in its place leads elsewhere, and the end, also one that is not there yet.
func allOnTheWay(paths []string) (out []string) {
	parts := func(p string) []string {
		return strings.FieldsFunc(p, func(r rune) bool { return r == filepath.Separator })
	}
	for _, p := range paths {
		at, links := string(filepath.Separator), 0
		for rest := parts(p); len(rest) > 0; {
			next := filepath.Join(at, rest[0])
			rest = rest[1:]
			target, err := os.Readlink(next)
			if err != nil || links == maxLinks {
				at = next
				continue
			}
			links++
			out = append(out, next)
			if filepath.IsAbs(target) {
				at = string(filepath.Separator)
			}
			rest = append(parts(target), rest...)
		}
		out = append(out, at)
	}
	return out
}

const maxLinks = 40 // on one way, as the system has it; else a link to itself would never end

// seatbeltBase is the fixed part of every profile. It denies by default and
// then grants only what ordinary dev tools (sh/zsh, go, git, rg, coreutils)
// were observed to need. Leaving an operation out is what blocks it: there is
// no lsopen, appleevent-send or LaunchServices mach service, so `open x.app`,
// osascript and launchctl cannot ask a system daemon to start code outside the
// sandbox; setuid binaries cannot be exec'd, but for those of SeeProcesses; the pasteboard is unreachable.
// Modelled on Chromium's and Codex's deny-default Seatbelt profiles.
const seatbeltBase = `(version 1)
(deny default)
(allow process-exec process-fork)
(allow signal (target same-sandbox))
; deny-default does not cover process-info: without this pair a child could read
; kode's own argv and environment through kern.procargs2. With SIP disabled
; macOS answers that sysctl anyway, so kode also keeps API keys out of its
; exec-time environment (cmd/kode scrubSecretEnv).
(deny process-info*)
(allow process-info* (target same-sandbox))
(allow sysctl-read
  (sysctl-name-prefix "hw.")
  (sysctl-name-prefix "machdep.cpu.")
  (sysctl-name-prefix "sysctl.")
  (sysctl-name "kern.argmax")
  (sysctl-name "kern.boottime")
  (sysctl-name "kern.hostname")
  (sysctl-name "kern.maxfiles")
  (sysctl-name "kern.maxfilesperproc")
  (sysctl-name "kern.maxproc")
  (sysctl-name "kern.ngroups")
  (sysctl-name "kern.osproductversion")
  (sysctl-name "kern.osrelease")
  (sysctl-name "kern.ostype")
  (sysctl-name "kern.osvariant_status")
  (sysctl-name "kern.osversion")
  (sysctl-name "kern.secure_kernel")
  (sysctl-name "kern.usrstack64")
  (sysctl-name "kern.version")
  (sysctl-name "vm.loadavg"))
; user/group lookups, logging, notify(3), and confstr(_CS_DARWIN_USER_TEMP_DIR)
; which the /usr/bin/git xcrun shim needs.
(allow mach-lookup
  (global-name "com.apple.bsd.dirhelper")
  (global-name "com.apple.logd")
  (global-name "com.apple.system.logger")
  (global-name "com.apple.system.notification_center")
  (global-name "com.apple.system.opendirectoryd.libinfo")
  (global-name "com.apple.system.opendirectoryd.membership"))
; The processes of Chromium find each other by a name that the first of them registers
; for its own process id; without it the headless browser of Remotion, Playwright and
; Puppeteer ends at once. It answers only to children of its own.
(allow mach-register mach-lookup
  (global-name-regex #"^org\.chromium\.Chromium\.MachPortRendezvousServer\.[0-9]+$"))
(allow ipc-posix-sem)
(allow ipc-posix-shm-read* (ipc-posix-name "apple.shm.notification_center"))
(allow file-read*)
; what is typed into the user's terminals, the one kode runs in included
(deny file-read-data (regex #"^/dev/ttys[0-9]+$"))
(allow file-read* file-write-data file-ioctl
  (literal "/dev/null")
  (literal "/dev/zero")
  (literal "/dev/tty")
  (literal "/dev/dtracehelper")
  (subpath "/dev/fd"))
; swift build writes its files here first, whatever TMPDIR says. Every program has
; directories of its own name, so those of other programs stay closed.
(allow file-write* (regex #"^/private/var/folders/[^/]+/[^/]+/T/(TemporaryItems/)?NSIRD_swift[^/]*(/|$)"))
`

// seatbeltGitMetadataDeny keeps the parts of any git directory that make git
// run commands read-only, wherever they sit under a writable root: hooks,
// config (core.fsmonitor, core.hooksPath, aliases), info, commondir (which
// redirects to another config), the same files of submodules and linked
// worktrees, and the .git entry itself (so it cannot be renamed away or planted
// as a "gitdir:" file). A later unsandboxed git command, or a shell prompt that
// runs git status, would otherwise execute code the sandboxed command chose.
// Objects, refs, index and HEAD stay writable so git add/commit work.
// ponytail: ".+" also matches modules/<name>/objects/info, so git gc inside a
// submodule cannot update objects/info/packs; harmless, tighten if it bites.
const seatbeltGitMetadataDeny = `(deny file-write* (regex #"/\.git(/((modules|worktrees)/.+/)?(hooks|info|config|config\.worktree|commondir)(/.*)?)?$"))
`

// seatbeltNetwork is appended only when the policy allows network. TLS
// verification and DNS go through these daemons; the keychain
// (com.apple.SecurityServer) is deliberately not reachable.
const seatbeltNetwork = `(allow network*)
(allow system-socket)
(allow sysctl-read (sysctl-name-prefix "net.routetable."))
(allow mach-lookup
  (global-name "com.apple.SystemConfiguration.DNSConfiguration")
  (global-name "com.apple.SystemConfiguration.configd")
  (global-name "com.apple.dnssd.service")
  (global-name "com.apple.networkd")
  (global-name "com.apple.trustd.agent"))
`

// seatbeltLocalDebug grants only what a sandboxed debugger (such as dlv +
// Apple's debugserver) needs to trace children inside the same sandbox
// instance, without opening external network interfaces or other processes.
// debugserver reads machdep.virtual_address_size to strip pointer
// authentication bits from thread registers; without it every PC it reports
// still carries the PAC signature and no frame resolves to a function.
// LLDB reads the program's output from a pseudo-terminal.
const seatbeltLocalDebug = `(allow system-debug)
(allow mach-priv-task-port (target same-sandbox))
(allow mach-task-name (target same-sandbox))
(allow sysctl-read (sysctl-name "machdep.virtual_address_size"))
` + seatbeltOwnTerminals

// seatbeltOwnTerminals lets a command make pseudo-terminals: the extension limits those it
// reaches to the ones a process in the sandbox made itself. file-read-data is named because
// the base profile denies it by name, which beats a wildcard.
const seatbeltOwnTerminals = `(allow pseudo-tty)
(allow file-read* file-write* file-ioctl (literal "/dev/ptmx"))
(allow file-read* file-read-data file-write* file-ioctl (require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty")))
`

const seatbeltAttach = `(allow mach-priv-task-port)
(allow mach-task-name)
(allow process-info*)
; to let go of a process the debugger stops it first; refused that, macOS kills it
(allow signal (signal-number SIGSTOP))
`

const seatbeltLocalLoopback = `(allow system-socket)
(allow network-bind (local ip "localhost:*"))
(allow network-inbound (local ip "localhost:*"))
(allow network-outbound (remote ip "localhost:*"))
`

// BuildSeatbeltProfile renders a deny-by-default macOS Seatbelt SBPL profile
// with canonical realpaths and escaped string literals. Rule order matters:
// SBPL applies the last matching rule.
func BuildSeatbeltProfile(policy Policy) (string, error) {
	worktree, err := CanonicalPath(policy.WorktreeRoot)
	if err != nil {
		return "", fmt.Errorf("canonicalize worktree: %w", err)
	}
	extras, err := canonicalPaths(slices.Concat(policy.AddedDirs, policy.ExtraWritePaths, policy.GitWritePaths))
	if err != nil {
		return "", err
	}
	writable := append([]string{worktree}, extras...)
	canonDenies, err := canonicalPaths(policy.DenyReadPaths)
	if err != nil {
		return "", err
	}
	readOnly, err := canonicalPaths(policy.ReadOnlyPaths)
	if err != nil {
		return "", err
	}
	tmpDirs, err := canonicalPaths([]string{policy.ProjectTmpDir}) // none when it is not set
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString(seatbeltBase)
	if err := writeSBPLRule(&b, "allow file-write*", "subpath", writable); err != nil {
		return "", err
	}
	b.WriteString(seatbeltGitMetadataDeny)
	noWrite := allOnTheWay(policy.NoWritePaths)
	if err := errors.Join(writeSBPLRule(&b, "deny file-write*", "subpath", noWrite), writeSBPLRule(&b, "deny file-read* file-write*", "subpath", canonDenies)); err != nil {
		return "", err
	}

	// Some granted paths sit inside a denied directory: the project tmp dir and
	// kode's logs under ~/.kode, and a task sub-agent's worktree under
	// ~/.kode/projects/<repo-id>/worktrees. Grant those back, plus stat (not
	// listing or reading) of their ancestors inside the denied directory.
	var reWritable []string
	for _, w := range writable {
		if underAny(w, canonDenies) {
			reWritable = append(reWritable, w)
		}
	}
	var ancestors []string
	for _, p := range slices.Concat(reWritable, readOnly, tmpDirs) {
		for _, a := range collectDeniedAncestors(p, canonDenies) {
			if !slices.Contains(ancestors, a) {
				ancestors = append(ancestors, a)
			}
		}
	}
	if err := writeSBPLRule(&b, "allow file-read-metadata", "literal", ancestors); err != nil {
		return "", err
	}
	if err := writeSBPLRule(&b, "allow file-read*", "subpath", readOnly); err != nil {
		return "", err
	}
	if len(reWritable) > 0 {
		if err := writeSBPLRule(&b, "allow file-read* file-write*", "subpath", reWritable); err != nil {
			return "", err
		}
		b.WriteString(seatbeltGitMetadataDeny)
	}
	var nested []string
	for _, d := range canonDenies {
		for _, w := range slices.Concat(readOnly, reWritable) {
			if d != w && underAny(d, []string{w}) {
				nested = append(nested, d)
			}
		}
	}
	if err := writeSBPLRule(&b, "deny file-read* file-write*", "subpath", nested); err != nil {
		return "", err
	}
	if err := writeSBPLRule(&b, "allow file-read* file-write*", "subpath", tmpDirs); err != nil {
		return "", err
	}
	closed := slices.Concat(canonDenies, noWrite)
	links := linksTo(slices.Concat(policy.DenyReadPaths, policy.NoWritePaths), writable)
	if err := writeSeatbeltEntries(&b, slices.Concat(writable, tmpDirs, above(closed, writable), links), policy.GitIndexDir); err != nil {
		return "", err
	}

	if err := writeSeatbeltDebugAndNetwork(&b, policy); err != nil {
		return "", err
	}
	return b.String(), nil
}

// above are the directories between the writable roots and what is denied in them.
// Rules name paths, so what is denied has to stay at its own.
func above(denies, writable []string) (dirs []string) {
	for _, d := range denies {
		for dir := filepath.Dir(d); underAny(dir, writable) && !slices.Contains(writable, dir) && !slices.Contains(dirs, dir); dir = filepath.Dir(dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// linksTo are the links in the writable roots on the way to one of paths. The rules name what
// they lead to, and a command could put a file of its own in the place of the link.
func linksTo(paths, writable []string) (links []string) {
	for _, p := range paths {
		for ; underAny(p, writable) && !slices.Contains(writable, p); p = filepath.Dir(p) {
			info, err := os.Lstat(p)
			if err == nil && info.Mode()&os.ModeSymlink != 0 && !slices.Contains(links, p) {
				links = append(links, p)
			}
		}
	}
	return links
}

// writeSeatbeltEntries says which entries themselves a command may replace: none
// of the writable roots or of the directories above something denied, and the
// index in gitIndexDir.
//
// A subpath grant covers the directory itself. The next profile names it by
// path again, so a command that put a link in its place would open what the
// link leads to. Landlock needs no such rule: removing or creating an entry
// takes a right on the directory above it.
//
// Git replaces an index by a new one. That has to be a plain file: git outside
// of the sandbox would write through a link in its place.
func writeSeatbeltEntries(b *strings.Builder, roots []string, gitIndexDir string) error {
	if err := writeSBPLRule(b, "deny file-write-create file-write-unlink", "literal", roots); err != nil || gitIndexDir == "" {
		return err
	}
	dir, err := CanonicalPath(gitIndexDir)
	if err != nil {
		return err
	}
	index, err := escapeSBPLString(filepath.Join(dir, "index"))
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "(allow file-write* (require-all (vnode-type REGULAR-FILE) (require-any (literal \"%s\") (literal \"%s.lock\"))))\n", index, index)
	return nil
}

func writeSeatbeltDebugAndNetwork(b *strings.Builder, policy Policy) error {
	if policy.SeeProcesses && !policy.AllowNetwork {
		b.WriteString(`(allow process-exec (with no-sandbox) (literal "/bin/ps") (literal "/usr/bin/top") (literal "/usr/sbin/lsof"))
(allow mach-lookup (global-name "com.apple.sysmond"))
`)
	}
	if policy.Terminal != "" {
		b.WriteString(seatbeltOwnTerminals)
		// The command has it open. By its name it opens it as /dev/tty only: the system gives
		// the number to somebody else one day, and a process may have outlived the command.
		if err := writeSBPLRule(b, "allow file-ioctl", "literal", []string{policy.Terminal}); err != nil {
			return err
		}
	}
	if policy.AllowLocalDebug {
		b.WriteString(seatbeltLocalDebug)
		if policy.AllowAttach {
			b.WriteString(seatbeltAttach)
		}
		if !policy.AllowNetwork {
			b.WriteString(seatbeltLocalLoopback)
		}
	}
	if policy.AllowNetwork {
		b.WriteString(seatbeltNetwork)
		return closeSeatbeltSockets(b, policy.ClosedSockets)
	}
	sockets, err := canonicalPaths(policy.LocalUnixSockets)
	if err != nil {
		return err
	}
	if len(sockets) > 0 && !policy.AllowLocalDebug {
		b.WriteString("(allow system-socket)\n")
	}
	for _, dir := range sockets {
		esc, err := escapeSBPLString(dir)
		if err != nil {
			return err
		}
		socket := "unix-socket (subpath \"" + esc + "\")"
		b.WriteString("(allow network-outbound (remote " + socket + "))\n(allow network-bind network-inbound (local " + socket + "))\n")
	}
	return nil
}

// closeSeatbeltSockets takes the sockets below paths out of what a command with network may
// reach.
func closeSeatbeltSockets(b *strings.Builder, paths []string) error {
	closed, err := canonicalPaths(paths)
	if err != nil {
		return err
	}
	for _, p := range closed {
		esc, err := escapeSBPLString(p)
		if err != nil {
			return err
		}
		b.WriteString("(deny network-outbound (remote unix-socket (subpath \"" + esc + "\")))\n")
	}
	return nil
}

func canonicalPaths(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		cp, err := CanonicalPath(p)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, cp) {
			out = append(out, cp)
		}
	}
	return out, nil
}

// underAny reports whether p is one of roots or below one of them.
func underAny(p string, roots []string) bool {
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/") { // the root ends in one already
			return true
		}
	}
	return false
}

// writeSBPLRule appends "(<action> (<filter> "p1") (<filter> "p2") ...)" and
// writes nothing when paths is empty.
func writeSBPLRule(b *strings.Builder, action, filter string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	b.WriteString("(" + action)
	for _, p := range paths {
		esc, err := escapeSBPLString(p)
		if err != nil {
			return err
		}
		b.WriteString(" (" + filter + " \"" + esc + "\")")
	}
	b.WriteString(")\n")
	return nil
}

// seatbeltReaper runs the command inside the sandbox and, once it exits or
// kode cancels it, sends SIGKILL to every process in the same sandbox
// instance. The profile only lets a process signal its own sandbox instance,
// so kill(-1) reaches exactly what this command started, including processes
// that left the process group with setsid or daemon(3) and were reparented to
// launchd, and never kode, the user's other programs, or a concurrent command
// (each sandbox-exec is a separate instance). macOS follows POSIX and includes
// the sender in kill(-1), so the reaper dies too: it first writes the
// command's exit status to fd 3 (procgroup.Spec.StatusFD), which the command
// itself does not inherit. The command runs as a background job so a TERM
// from kode runs the trap at once instead of after the command exits; like
// every background job of a non-interactive shell, it starts with SIGINT and
// SIGQUIT ignored.
const seatbeltReaper = `trap 'kill -9 -1 2>/dev/null; exit 143' HUP INT TERM
"$@" <&0 3>&- &
wait $!
echo $? >&3
kill -9 -1`

// terminalReaper is seatbeltReaper for a command in a terminal. Ctrl+C there is for the
// command and not for the reaper. The command gets the two signals back from zsh, as sh
// cannot reset what was ignored when it began.
const terminalReaper = `trap 'kill -9 -1 2>/dev/null; exit 143' HUP TERM
trap '' INT QUIT
/bin/zsh -fc 'trap - INT QUIT; exec "$@"' kode-terminal "$@" <&0 3>&- &
wait $!
echo $? >&3
kill -9 -1`

// WrapForSeatbelt rewrites spec to run under sandboxExecPath with a compiled SBPL
// profile, behind seatbeltReaper, and sets TMPDIR to policy.ProjectTmpDir when
// configured.
func WrapForSeatbelt(sandboxExecPath string, spec procgroup.Spec, policy Policy) (procgroup.Spec, error) {
	env, err := withSandboxTmpDir(spec.Env, policy)
	if err != nil {
		return procgroup.Spec{}, err
	}
	if policy.ProjectTmpDir != "" {
		var bin string
		if env, bin, err = withMktemp(env, policy.ProjectTmpDir); err != nil {
			return procgroup.Spec{}, err
		}
		policy.ReadOnlyPaths = append(slices.Clip(policy.ReadOnlyPaths), bin)
		// Programs talk to their own processes over a socket there, such as Python's
		// multiprocessing, and would need the whole network for it otherwise. On Linux
		// that cannot be told from ssh-agent's before landlockUnixABI, so it stays closed.
		policy.LocalUnixSockets = append(slices.Clip(policy.LocalUnixSockets), policy.ProjectTmpDir)
	}
	profile, err := BuildSeatbeltProfile(policy)
	if err != nil {
		return procgroup.Spec{}, err
	}

	args := []string{"-p", profile, "--"}
	// macOS kills a traced process along with its tracer. The debugger lets go
	// of it when its connection closes, so an attached one is not reaped.
	if !policy.AllowAttach {
		reaper := seatbeltReaper
		if policy.Terminal != "" {
			reaper = terminalReaper
		}
		args = append(args, "/bin/sh", "-c", reaper, "kode-sandbox")
	}
	args = append(append(args, spec.Path), spec.Args...)

	return procgroup.Spec{
		Path:     sandboxExecPath,
		Args:     args,
		Dir:      spec.Dir,
		Env:      env,
		Stdin:    spec.Stdin,
		KeepEnds: spec.KeepEnds,
		StatusFD: !policy.AllowAttach,
	}, nil
}

// offlineSettings make package managers say at once that there is no network. npm tries
// for a minute.
var offlineSettings = []string{"npm_config_fetch_retries=0", "PIP_RETRIES=0"}

func withSandboxTmpDir(env []string, policy Policy) ([]string, error) {
	projectTmpDir := policy.ProjectTmpDir
	if strings.TrimSpace(projectTmpDir) == "" {
		return slices.Clone(env), nil
	}
	canonTmp, err := CanonicalPath(projectTmpDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(canonTmp, 0o700); err != nil {
		return nil, fmt.Errorf("prepare sandbox tmp dir: %w", err)
	}

	settings, err := cacheSettings(env, canonTmp)
	if err != nil {
		return nil, fmt.Errorf("prepare sandbox caches: %w", err)
	}
	if !policy.AllowNetwork {
		settings = append(settings, offlineSettings...)
	}
	// zsh ignores TMPDIR for here-documents and writes them under TMPPREFIX
	// (default /tmp/zsh), which the sandbox does not allow.
	return withSettings(env, append(settings, "TMPDIR="+canonTmp, "TMPPREFIX="+filepath.Join(canonTmp, "zsh"))), nil
}

func collectDeniedAncestors(target string, deniedRoots []string) []string {
	var out []string
	cur := filepath.Dir(target)
	for cur != "/" && cur != "." {
		underDenied := false
		for _, root := range deniedRoots {
			if cur == root || strings.HasPrefix(cur, root+string(filepath.Separator)) {
				underDenied = true
				break
			}
		}
		if underDenied && !slices.Contains(out, cur) {
			out = append(out, cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	slices.Reverse(out)
	return out
}

func escapeSBPLString(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("sandbox path contains control character U+%04X", r)
		}
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String(), nil
}
