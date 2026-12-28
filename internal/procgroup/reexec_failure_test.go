package procgroup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A descriptor that is neither a pipe nor a regular file is refused before
// anything is read from it.
func TestReadInheritedFDRefusesADirectoryDescriptor(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := syscall.Dup(int(dir.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInheritedFD(fd, 10); err == nil || !strings.Contains(err.Error(), "neither a pipe nor a file") {
		t.Errorf("ReadInheritedFD(directory) = %v, want the descriptor type refused", err)
	}
}

// When the private temporary directory cannot be made, a payload too big for
// the pipe is refused and the process is not re-executed.
func TestReexecSelfReportsAnUnwritablePayloadDirectory(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	payload := bytes.Repeat([]byte("x"), 1<<20)
	err := ReexecSelf([]string{"PATH=/bin"}, "KODE_TEST_PAYLOAD", payload)
	if err == nil {
		t.Fatal("ReexecSelf succeeded with no place for the payload file")
	}
	if !strings.Contains(err.Error(), "private temp dir") {
		t.Errorf("ReexecSelf error = %v, want the temp dir refusal", err)
	}
}

func TestReadStatusRefusesAStatusThatIsNotAnExitCode(t *testing.T) {
	for _, body := range []string{"300\n", "abc\n", "\n"} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString(body); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		if code, ok := readStatus(r); ok {
			t.Errorf("readStatus(%q) = %d, true; want refused", body, code)
		}
		_ = r.Close()
	}
}

func TestKillGroupRefusesNonPositiveGroupIDs(t *testing.T) {
	for _, pgid := range []int{0, -1} {
		if err := killGroup(pgid, syscall.SIGTERM); err != nil {
			t.Errorf("killGroup(%d) = %v, want nil without signalling", pgid, err)
		}
	}
}
