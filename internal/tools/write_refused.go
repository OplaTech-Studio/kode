package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"
)

// cannotRead says why a file could not be opened, without the name of a system call.
func cannotRead(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "there is no such file"
	case errors.Is(err, fs.ErrPermission):
		return "its permissions forbid to read it; chmod u+r opens it"
	}
	return err.Error()
}

// writeProtected refuses a file without any write permission. Replacing it would work, as
// that takes only its directory, and the user who has closed the file would never know.
func writeProtected(relPath string, mode fs.FileMode) *CallOutput {
	if mode.Perm()&0o222 != 0 {
		return nil
	}
	return &CallOutput{
		Content: fmt.Sprintf("%s is read-only (%s), so it is left as it is. If the user wants it changed all the same: chmod u+w %s", relPath, mode.Perm(), relPath),
		IsError: true,
	}
}

// writeFailure says why a file could not be written, in words for whoever has to change
// that: the file that the error itself names is a temporary one.
func (s *sharedFSState) writeFailure(op, relPath string, err error) *CallOutput {
	why := fmt.Sprintf("%s %s: %v", op, relPath, err)
	switch {
	case errors.Is(err, fs.ErrPermission):
		root, below := s.at(relPath)
		dir := filepath.Dir(below)
		if info, statErr := root.Stat(dir); statErr == nil && info.Mode().Perm()&0o200 == 0 {
			why = fmt.Sprintf("%s was not written: its folder %s is read-only (%s). To open it: chmod u+w %s", relPath, filepath.Dir(relPath), info.Mode().Perm(), filepath.Dir(relPath))
		} else {
			why = fmt.Sprintf("%s was not written: the system does not let kode write in its folder %s", relPath, filepath.Dir(relPath))
		}
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		why = relPath + " was not written: the disk is full. What was there before is unchanged"
	case errors.Is(err, syscall.EROFS):
		why = relPath + " was not written: it lies on a disk that is mounted read-only"
	}
	return &CallOutput{Content: why, IsError: true}
}
