package tools_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Who works with others in one folder sets the umask 002, and who shares a machine 077. It is
// not parallel, as the umask is that of the whole process.
func TestANewFileHasTheRightsThatTheUserGivesToNewFiles(t *testing.T) {
	for umask, want := range map[int][2]os.FileMode{0o002: {0o664, 0o775}, 0o077: {0o600, 0o700}} {
		env, reg := newEdgeRegistry(t)
		writeWorktreeFile(t, env.ws.WorktreeRoot, "old.sh", "one\n")
		if err := os.Chmod(filepath.Join(env.ws.WorktreeRoot, "old.sh"), 0o751); err != nil {
			t.Fatal(err)
		}
		before := syscall.Umask(umask)
		execToolOK(t, reg, "write_file", map[string]any{"path": "sub/new.txt", "content": "x\n"})
		execToolOK(t, reg, "read_file", map[string]any{"path": "old.sh"})
		execToolOK(t, reg, "write_file", map[string]any{"path": "old.sh", "content": "two\n"})
		syscall.Umask(before)
		for name, mode := range map[string]os.FileMode{"sub/new.txt": want[0], "sub": want[1], "old.sh": 0o751} {
			if info, err := os.Stat(filepath.Join(env.ws.WorktreeRoot, name)); err != nil || info.Mode().Perm() != mode {
				t.Errorf("umask %03o: %s is %v, %v; want %v", umask, name, info.Mode().Perm(), err, mode)
			}
		}
	}
}
