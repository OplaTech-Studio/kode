//go:build linux

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"github.com/landlock-lsm/go-landlock/landlock"
	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// Detect probes Linux Landlock ABI availability on the running kernel.
func Detect(selfExe string) Status {
	if strings.TrimSpace(selfExe) == "" {
		return Status{Available: false, Backend: "landlock", Detail: "kode executable path unknown"}
	}
	st := landlockStatus(queryLandlockABI())
	st.Listens = func(ctx context.Context) bool {
		return ownUnixSockets() || os.Getuid() != 0 && mountsAllowed(ctx, selfExe) && loopbackAllowed(ctx, selfExe)
	}
	st.Gap = func(ctx context.Context) string {
		if mountsAllowed(ctx, selfExe) {
			return ""
		}
		return "programs cannot create anything directly in the root of the project (mkdir -p and > can), as this system lets no ordinary user mount; " +
			"on Ubuntu, sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 allows it"
	}
	return st
}

// ownUnixSockets reports whether Landlock tells the unix sockets of a command from those of
// others; below that the filter closes them all.
func ownUnixSockets() bool { return queryLandlockABI() >= landlockUnixABI }

// Wrap rewrites spec on Linux to invoke "<selfExe> __sandbox <policy-json> -- <cmd> <args...>".
func Wrap(ctx context.Context, selfExe string, spec procgroup.Spec, policy Policy) (procgroup.Spec, error) {
	st := Detect(selfExe)
	if !st.Available {
		return procgroup.Spec{}, errors.New(st.Detail)
	}
	env, err := withSandboxTmpDir(spec.Env, policy)
	if err != nil {
		return procgroup.Spec{}, err
	}
	env, bin, err := withOffice(env, policy.ProjectTmpDir)
	if err != nil {
		return procgroup.Spec{}, err
	}
	if bin != "" {
		policy.ReadOnlyPaths = append(slices.Clip(policy.ReadOnlyPaths), bin)
	}
	policy.OwnMounts = prepareMounts(ctx, selfExe, policy)
	// Root could go back into the network of the machine.
	policy.PrivateLoopback = policy.PrivateLoopback && !policy.AllowNetwork && policy.OwnMounts && os.Getuid() != 0 && loopbackAllowed(ctx, selfExe)
	encoded, err := json.Marshal(policy)
	if err != nil {
		return procgroup.Spec{}, fmt.Errorf("marshal landlock policy: %w", err)
	}

	args := make([]string, 0, 4+len(spec.Args))
	args = append(args, HelperSubcommand, string(encoded), "--", spec.Path)
	args = append(args, spec.Args...)

	return procgroup.Spec{
		Path:       selfExe,
		Args:       args,
		Dir:        spec.Dir,
		Env:        env,
		Stdin:      spec.Stdin,
		KeepEnds:   spec.KeepEnds,
		OwnMounts:  policy.OwnMounts,
		OwnNetwork: policy.PrivateLoopback,
	}, nil
}

// RunHelper applies Landlock restrictions in the intermediate "kode __sandbox" process
// and replaces itself with the target binary via syscall.Exec.
func RunHelper(args []string) (int, error) {
	runtime.LockOSThread() // mounts and capabilities are those of a thread
	if len(args) == 1 && probes[args[0]] != nil {
		if err := probes[args[0]](); err != nil {
			return 1, err
		}
		return 0, nil
	}
	// Expected args after "__sandbox": <policy-json> "--" <target> [targetArgs...]
	if len(args) < 3 || args[1] != "--" {
		return 2, errors.New("usage: kode __sandbox <policy-json> -- <command> [args...]")
	}
	var policy Policy
	if err := json.Unmarshal([]byte(args[0]), &policy); err != nil {
		return 2, fmt.Errorf("decode sandbox policy: %w", err)
	}

	if policy.PrivateLoopback {
		if err := raiseLoopback(); err != nil {
			return 1, err
		}
	}
	if err := applyLandlock(policy); err != nil {
		return 1, fmt.Errorf("apply landlock: %w", err)
	}
	if err := closeSockets(policy, queryLandlockABI()); err != nil {
		return 1, err
	}

	target := args[2]
	resolvedTarget, err := exec.LookPath(target)
	if err != nil {
		return 127, fmt.Errorf("lookpath %s: %w", target, err)
	}
	execArgv := append([]string{target}, args[3:]...)
	if err := syscall.Exec(resolvedTarget, execArgv, os.Environ()); err != nil {
		return 126, fmt.Errorf("exec %s: %w", resolvedTarget, err)
	}
	return 0, nil
}

func applyLandlock(policy Policy) error {
	// What is typed into the user's terminals, the one kode runs in included:
	// pseudo-terminals, virtual consoles and serial lines.
	consoles, err := filepath.Glob("/dev/tty?*")
	if err != nil {
		return err
	}
	canonDenies := append(consoles, "/dev/pts", "/dev/console")
	for _, d := range policy.DenyReadPaths {
		if strings.TrimSpace(d) == "" {
			continue
		}
		if cd, err := CanonicalPath(d); err == nil && !slices.Contains(canonDenies, cd) {
			canonDenies = append(canonDenies, cd)
		}
	}

	var roDirs []string
	var roFiles []string
	collectAllowedReadPaths("/", canonDenies, &roDirs, &roFiles)
	// Read-only paths inside a denied dir (kode's logs), and a task worktree
	// under ~/.kode whose root directory would otherwise not be listable.
	var rules []landlock.Rule
	if wt, err := CanonicalPath(policy.WorktreeRoot); err == nil && underAny(wt, canonDenies) {
		dirs, files := readableBelow(wt, canonDenies)
		roDirs, roFiles = append(roDirs, dirs...), append(roFiles, files...)
		rules = append(rules, landlock.PathAccess(landlock.AccessFSSet(llsyscall.AccessFSReadDir), wt).IgnoreIfMissing())
	}
	for _, p := range policy.ReadOnlyPaths {
		cp, err := CanonicalPath(p)
		if err != nil {
			continue
		}
		if info, err := os.Stat(cp); err == nil && !info.IsDir() {
			roFiles = append(roFiles, cp)
		} else {
			dirs, files := readableBelow(cp, canonDenies)
			roDirs, roFiles = append(roDirs, dirs...), append(roFiles, files...)
		}
	}

	if len(roDirs) > 0 {
		rules = append(rules, landlock.RODirs(roDirs...).IgnoreIfMissing())
	}
	if len(roFiles) > 0 {
		rules = append(rules, landlock.ROFiles(roFiles...).IgnoreIfMissing())
	}

	rwDirs, rwFiles, err := writablePaths(policy, canonDenies)
	if err != nil {
		return err
	}
	if len(rwDirs) > 0 {
		// Without "refer" nothing can be moved from one directory to another.
		rules = append(rules, landlock.RWDirs(rwDirs...).WithRefer().IgnoreIfMissing())
	}
	if sockets, err := canonicalPaths(policy.LocalUnixSockets); err != nil {
		return err
	} else if len(sockets) > 0 {
		rules = append(rules, landlock.RWDirs(sockets...).WithResolveUnix().IgnoreIfMissing())
	}
	rwFiles = append(rwFiles, "/dev/null")
	rules = append(rules, landlock.RWFiles(rwFiles...).IgnoreIfMissing())

	// BestEffort silently drops what the kernel cannot enforce. For network
	// that would mean "network off" quietly becoming "network on", so refuse
	// instead (Detect already reports such kernels as unavailable).
	if abi := queryLandlockABI(); !policy.AllowNetwork && abi < 4 {
		return fmt.Errorf("landlock ABI %d cannot isolate network", abi)
	}
	// One ruleset covers filesystem, network (TCP from ABI 4, UDP from ABI 10)
	// and IPC scoping (signals and abstract unix sockets, ABI 6+).
	cfg := landlock.V11
	if policy.AllowNetwork || policy.PrivateLoopback { // there is only the loopback to reach
		cfg.HandledAccessNet = 0
	}
	return cfg.BestEffort().Restrict(rules...)
}

// writablePaths returns what a command may write to: the roots as a whole when
// mounts guard what is closed in them, else landlockWritablePaths of each.
func writablePaths(policy Policy, canonDenies []string) (dirs, files []string, err error) {
	roots, err := canonicalPaths(append([]string{policy.WorktreeRoot}, policy.AddedDirs...))
	if err != nil {
		return nil, nil, err
	}
	if dirs, err = canonicalPaths(append([]string{policy.ProjectTmpDir}, policy.ExtraWritePaths...)); err != nil {
		return nil, nil, err
	}
	noWrite := allCanonical(policy.NoWritePaths)
	if policy.OwnMounts {
		shared := CanonicalOrClean(sharedMemory) // on some systems it is a link to /run/shm
		ofMachine := slices.ContainsFunc(append(dirs, roots...), func(d string) bool { return underAny(d, []string{shared}) })
		if !ofMachine && ownSharedMemory() == nil { // who works in there needs what is there
			dirs = append(dirs, shared)
		}
		guarded := errors.Join(guardByMounts(policy, roots, canonDenies), coverSockets(policy)) == nil
		if err := dropCapabilities(); err != nil {
			return nil, nil, err
		}
		// Nothing mounted keeps a command from making one of noWrite that is not there yet.
		if guarded && len(noWrite) == 0 {
			return append(dirs, roots...), nil, nil
		}
	}
	for _, root := range roots {
		d, f := landlockWritablePaths(root, slices.Concat(canonDenies, noWrite))
		dirs, files = append(dirs, d...), append(files, f...)
	}
	return dirs, files, nil
}

// readableBelow grants the reading of dir where part of it is denied. dir is
// itself in a denied directory, as a task worktree is below ~/.kode. Links are
// left out: they may lead out of dir.
func readableBelow(dir string, canonDenies []string) (dirs, files []string) {
	inside := slices.DeleteFunc(slices.Clone(canonDenies), func(d string) bool { return !underAny(d, []string{dir}) || d == dir })
	addGrants(dir, true, inside, &dirs, &files)
	return dirs, files
}

// collectAllowedReadPaths grants the reading of what is in dir, as a whole where nothing in
// canonDenies lies below it, and part by part around that. Links are left out: a grant holds
// for the place that one leads to, which could be a closed one, and what is open there is
// granted where it lies, as the walk begins at the root.
func collectAllowedReadPaths(dir string, canonDenies []string, roDirs, roFiles *[]string) {
	entries, _ := os.ReadDir(dir) // an unreadable directory grants nothing
	for _, ent := range entries {
		full := filepath.Join(dir, ent.Name())
		if ent.Type()&os.ModeSymlink != 0 || underAny(full, canonDenies) {
			continue
		}
		switch {
		case slices.ContainsFunc(canonDenies, func(d string) bool { return underAny(d, []string{full}) }):
			collectAllowedReadPaths(full, canonDenies, roDirs, roFiles)
		case ent.IsDir():
			*roDirs = append(*roDirs, full)
		default:
			*roFiles = append(*roFiles, full)
		}
	}
}

const (
	sysLandlockCreateRuleset = 444 // same syscall number on linux/amd64 and linux/arm64
	landlockCreateVersion    = 1 << 0
)

func queryLandlockABI() int {
	r1, _, errno := syscall.Syscall(sysLandlockCreateRuleset, 0, 0, uintptr(landlockCreateVersion))
	if errno != 0 {
		_ = unsafe.Sizeof(r1)
		return 0
	}
	return int(r1)
}
