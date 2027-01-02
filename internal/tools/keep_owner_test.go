package tools

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"syscall"
	"testing"
)

type infoOf struct {
	os.FileInfo
	stat *syscall.Stat_t
}

func (i infoOf) Sys() any { return i.stat }

// Only root can try this with a real file.
func TestAFileThatIsReplacedKeepsItsOwner(t *testing.T) {
	t.Parallel()
	var asked [][2]int
	chown := func(allowed bool) func(uid, gid int) error {
		return func(uid, gid int) error {
			asked = append(asked, [2]int{uid, gid})
			if allowed || uid == -1 {
				return nil
			}
			return &fs.PathError{Op: "chown", Err: errors.ErrUnsupported}
		}
	}
	was := infoOf{stat: &syscall.Stat_t{Uid: 33, Gid: 44}}
	keepOwner(chown(true), was)
	if want := [][2]int{{33, 44}}; !slices.Equal(asked, want) {
		t.Errorf("as root: %v", asked)
	}
	asked = nil
	keepOwner(chown(false), was)
	if want := [][2]int{{33, 44}, {-1, 44}}; !slices.Equal(asked, want) {
		t.Errorf("as an ordinary user: %v", asked)
	}
}
