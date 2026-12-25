package procgroup_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestInspectDescribesThisProcess(t *testing.T) {
	t.Parallel()
	info, err := procgroup.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(info.Executable) != filepath.Base(self) || !slices.Equal(info.Args, os.Args) {
		t.Errorf("program %q %q, want %q %q", info.Executable, info.Args, self, os.Args)
	}
	if info.PPID != os.Getppid() || info.UID != os.Getuid() || info.EUID != os.Geteuid() || info.Started == "" {
		t.Errorf("info = %+v", info)
	}
	again, err := procgroup.Inspect(os.Getpid())
	if err != nil || again.Started != info.Started {
		t.Errorf("started %q, then %q (%v)", info.Started, again.Started, err)
	}
}

func TestInspectOfOtherProcesses(t *testing.T) {
	t.Parallel()
	init, err := procgroup.Inspect(1)
	if err != nil {
		t.Fatal(err)
	}
	if init.PID != 1 || init.PPID != 0 {
		t.Errorf("process 1 = %+v", init)
	}
	// Linux shows everybody the arguments, and the program only to its user.
	if os.Getuid() != 0 && (init.UID != 0 || runtime.GOOS == "darwin" && len(init.Args) != 0 && init.Executable == "") {
		t.Errorf("process 1 = %+v", init)
	}
	for _, pid := range []int{0, -1, 1 << 30} {
		if info, err := procgroup.Inspect(pid); err == nil {
			t.Errorf("Inspect(%d) = %+v", pid, info)
		}
	}
	for pid, want := range map[int]bool{os.Getpid(): true, os.Getppid(): true, 1 << 30: false} {
		if got := procgroup.IsSelfOrAncestor(pid); got != want {
			t.Errorf("IsSelfOrAncestor(%d) = %v", pid, got)
		}
	}
}
