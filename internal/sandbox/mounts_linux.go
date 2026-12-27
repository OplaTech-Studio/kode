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
	mountsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		res, err := procgroup.Run(ctx, procgroup.Spec{Path: selfExe, Args: []string{HelperSubcommand, probeMounts}, Env: []string{}, OwnMounts: true})
		mountsWork = err == nil && res.ExitCode == 0
	})
	return mountsWork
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
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("keep mounts private: %w", err)
	}
	for _, root := range roots {
		if err := guardGitDir(filepath.Join(root, ".git"), canonDenies); err != nil {
			return err
		}
	}
	tmp, err := CanonicalPath(policy.ProjectTmpDir)
	if err != nil {
		return err
	}
	beside, covered := filepath.Dir(tmp), []string(nil)
	for _, denied := range slices.Sorted(slices.Values(canonDenies)) {
		info, err := os.Lstat(denied)
		if err != nil || underAny(denied, covered) || slices.Contains(roots, denied) || !underAny(denied, roots) {
			continue
		}
		cover := closedFile
		if info.IsDir() {
			cover = closedDir
		}
		if err := bindReadOnly(filepath.Join(beside, cover), denied); err != nil {
			return err
		}
		covered = append(covered, denied)
	}
	return dropCapabilities()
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
		if err := syscall.Mount(p, p, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
			return fmt.Errorf("mount %s: %w", p, err)
		}
	}
	return makeReadOnly(git)
}

func bindReadOnly(source, at string) error {
	if err := syscall.Mount(source, at, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("cover %s: %w", at, err)
	}
	return makeReadOnly(at)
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
		syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""),
		bindReadOnly(os.DevNull, os.DevNull),
		dropCapabilities(),
	)
}
