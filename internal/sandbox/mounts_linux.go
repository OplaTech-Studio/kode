package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// Landlock only adds rights, and what it grants for a directory holds for all that
// is below: it cannot let a command create node_modules in the root of the worktree
// and keep it out of .git/config beside it. So where the system allows it, the
// helper first gives the command mounts of its own, in which .git is read-only but
// for what landlockWritablePaths grants, and what is denied is covered. Then the
// whole worktree can be granted. Landlock itself keeps the command from changing
// the mounts: it refuses mount, umount and pivot_root to whoever it restricts.
// Where the system does not allow it, landlockWritablePaths alone decides.

const (
	// probeMounts makes the helper try whether it may mount, and nothing else.
	probeMounts = "mounts?"

	// What covers a denied file and a denied directory. They lie beside the
	// temporary directory of the project, where no command can write.
	closedFile, closedDir = "closed", "closed.d"
)

var (
	mountsOnce sync.Once
	mountsWork bool

	// placeholders are the .git directories that kode made, see holdGitDir.
	placeholders sync.Map
)

// mountsAllowed reports whether a child of kode may have mounts of its own. It
// starts selfExe to find out, once.
func mountsAllowed(ctx context.Context, selfExe string) bool {
	mountsOnce.Do(func() { mountsWork = tryHelper(ctx, selfExe, probeMounts, false) })
	return mountsWork
}

// tryHelper reports whether the helper can do what probe names.
func tryHelper(ctx context.Context, selfExe, probe string, network bool) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	res, err := procgroup.Run(ctx, procgroup.Spec{Path: selfExe, Args: []string{HelperSubcommand, probe}, Env: []string{}, OwnMounts: true, OwnNetwork: network})
	return err == nil && res.ExitCode == 0
}

// prepareMounts makes what the helper mounts for policy, and reports whether it can.
func prepareMounts(ctx context.Context, selfExe string, policy Policy) bool {
	if policy.ProjectTmpDir == "" || policy.AllowAttach || !mountsAllowed(ctx, selfExe) {
		return false
	}
	beside := filepath.Dir(policy.ProjectTmpDir)
	if err := os.Mkdir(filepath.Join(beside, closedDir), 0); err != nil && !errors.Is(err, fs.ErrExist) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(beside, closedFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return false
	}
	for _, root := range append([]string{policy.WorktreeRoot}, policy.AddedDirs...) {
		if holdGitDir(root) != nil {
			return false
		}
	}
	return true
}

// holdGitDir makes an empty .git in a root that has none, for the helper to mount
// on: a command could otherwise plant a repository whose config runs a program as
// soon as the prompt of the user's shell asks git for the state of the directory.
// Git takes an empty one for none. RemovePlaceholders takes it away.
func holdGitDir(root string) error {
	git := filepath.Join(root, ".git")
	switch err := os.Mkdir(git, 0o755); {
	case err == nil:
		placeholders.Store(git, true)
		return nil
	case errors.Is(err, fs.ErrExist):
		if inside, err := os.ReadDir(git); err == nil && len(inside) == 0 {
			placeholders.Store(git, true) // of a kode that was killed
		}
		return nil
	default:
		return err
	}
}

// RemovePlaceholders removes the empty .git directories that kode made. One in
// which somebody has made a repository since is not empty, and stays.
// ponytail: with a second kode in the same directory the commands that it runs at
// this moment lose their mount; a lock file would prevent that.
func RemovePlaceholders() {
	placeholders.Range(func(git, _ any) bool {
		_ = syscall.Rmdir(git.(string))
		placeholders.Delete(git)
		return true
	})
}

// guardByMounts closes, in the mounts of this process, what is denied below roots
// and the parts of their .git that Landlock would keep closed.
func guardByMounts(policy Policy, roots, canonDenies []string) error {
	keep, err := canonicalPaths(slices.Concat([]string{policy.ProjectTmpDir}, policy.ReadOnlyPaths, policy.ExtraWritePaths))
	if err != nil {
		return err
	}
	covered, err := toCover(roots, canonDenies, append(keep, roots...))
	if err != nil {
		return err
	}
	if err := keepPrivate(); err != nil {
		return err
	}
	for _, root := range roots {
		if err := guardGitDir(filepath.Join(root, ".git"), canonDenies); err != nil {
			return err
		}
	}
	// What is mounted on can be neither moved nor removed. Without that a command
	// could move the directory of a denied file away and put another in its place.
	for _, dir := range parentsBelow(roots, covered) {
		if err := bindSelf(dir); err != nil {
			return err
		}
	}
	beside := filepath.Dir(keep[0])
	for _, denied := range covered {
		if err := coverUp(beside, denied); err != nil {
			return err
		}
	}
	return nil
}

// keepPrivate keeps the mounts of this process from showing anywhere else.
func keepPrivate() error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("keep mounts private: %w", err)
	}
	return nil
}

// coverSockets closes the sockets of container daemons to a command with network. It does not
// depend on guardByMounts, which cannot do its part where the home is the worktree: toCover.
func coverSockets(policy Policy) error {
	if !policy.AllowNetwork {
		return nil
	}
	if err := keepPrivate(); err != nil {
		return err
	}
	beside := filepath.Dir(CanonicalOrClean(policy.ProjectTmpDir))
	var covered []string
	var failed error
	for _, p := range policy.ClosedSockets {
		if p, err := filepath.EvalSymlinks(p); err == nil && !underAny(p, covered) { // else none is there, or it is covered
			covered, failed = append(covered, p), errors.Join(failed, coverUp(beside, p))
		}
	}
	return failed
}

func coverUp(beside, denied string) error {
	info, err := os.Lstat(denied)
	if err != nil {
		return err
	}
	cover := closedFile
	if info.IsDir() {
		cover = closedDir
	}
	if err := syscall.Mount(filepath.Join(beside, cover), denied, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("cover %s: %w", denied, err)
	}
	return makeReadOnly(denied)
}

// sharedMemory is where the C library keeps the semaphores and the shared memory that
// programs make by name, whatever TMPDIR says.
const sharedMemory = "/dev/shm"

// ownSharedMemory gives the command an empty one of its own, which goes with it. That of the
// machine stays closed: what other programs of the user keep there is not for a command. But
// without any, Python's multiprocessing, and what stands on it, ends at the first semaphore
// with a bare "Permission denied".
func ownSharedMemory() error {
	if err := keepPrivate(); err != nil {
		return err
	}
	if err := syscall.Mount("kode", sharedMemory, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("mount shared memory: %w", err)
	}
	return nil
}

// toCover returns the denied paths below roots, without those in another one. It
// fails when one does not exist, so that a command could create it, or when
// something that a command needs is in it: both happen when somebody works in
// their home directory.
func toCover(roots, canonDenies, keep []string) (covered []string, err error) {
	for _, denied := range slices.Sorted(slices.Values(canonDenies)) {
		if underAny(denied, covered) || slices.Contains(roots, denied) || !underAny(denied, roots) {
			continue
		}
		if _, err := os.Lstat(denied); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(keep, func(k string) bool { return underAny(k, []string{denied}) }) {
			return nil, fmt.Errorf("%s holds what commands need", denied)
		}
		covered = append(covered, denied)
	}
	return covered, nil
}

// parentsBelow returns the directories between roots and paths, outer ones first.
func parentsBelow(roots, paths []string) []string {
	var dirs []string
	for _, p := range paths {
		for dir := filepath.Dir(p); !slices.Contains(roots, dir) && !slices.Contains(dirs, dir); dir = filepath.Dir(dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// guardGitDir mounts git over itself: read-only, but for what a command may write
// there. A mounted directory can be neither renamed nor removed.
func guardGitDir(git string, canonDenies []string) error {
	info, err := os.Lstat(git)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a link, which cannot be mounted on", git)
	}
	var dirs, files []string
	if info.IsDir() {
		addGitDirWritePaths(git, canonDenies, &dirs, &files)
	}
	for _, p := range slices.Concat([]string{git}, dirs, files) {
		if err := bindSelf(p); err != nil {
			return err
		}
	}
	return makeReadOnly(git)
}

// bindSelf makes a mount point of path.
func bindSelf(path string) error {
	if err := syscall.Mount(path, path, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("mount %s: %w", path, err)
	}
	return nil
}

// makeReadOnly closes the mount at path for writing. What it was mounted with
// before stays: in a user namespace nobody may take away nosuid and the like.
func makeReadOnly(path string) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", path, err)
	}
	const (
		same       = syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC | syscall.MS_NOATIME | syscall.MS_NODIRATIME
		stRelatime = 0x1000
	)
	flags := uintptr(st.Flags) & same
	if uintptr(st.Flags)&stRelatime != 0 {
		flags |= syscall.MS_RELATIME
	}
	if err := syscall.Mount("", path, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY|flags, ""); err != nil {
		return fmt.Errorf("close %s for writing: %w", path, err)
	}
	return nil
}

// dropCapabilities gives up what a user namespace gave this process. Root has its
// own and keeps them, as without mounts.
func dropCapabilities() error {
	if os.Getuid() == 0 {
		return nil
	}
	header := struct {
		version uint32
		pid     int32
	}{version: 0x20080522} // of three sets with 64 bits
	var none [2]struct{ effective, permitted, inheritable uint32 }
	if _, _, errno := syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&none)), 0); errno != 0 {
		return fmt.Errorf("drop capabilities: %w", errno)
	}
	return nil
}

// tryMounts is what the helper does for probeMounts.
func tryMounts() error {
	return errors.Join(
		keepPrivate(),
		bindSelf(os.DevNull),
		makeReadOnly(os.DevNull),
		dropCapabilities(),
	)
}
