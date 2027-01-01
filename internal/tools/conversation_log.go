package tools

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// conversationLabel begins the names of the files in the log directory with the
// parts of the conversation of a session that compactions replaced.
const conversationLabel = "conversation-"

// SaveConversation writes text, a part of the conversation of sessionID, to a new
// file that read_file and sandboxed commands can read, and returns its path, ""
// when it could not.
func (s *CheckpointStore) SaveConversation(sessionID, text string) string {
	if s == nil || !validCheckpointSessionID(sessionID) {
		return ""
	}
	return saveLog(s.logDir, conversationLabel+sessionID, text)
}

// Conversation returns what SaveConversation wrote to file.
func (s *CheckpointStore) Conversation(file string) (string, error) {
	name := filepath.Base(file)
	if s == nil || !strings.HasPrefix(name, conversationLabel) {
		return "", fs.ErrNotExist
	}
	root, err := os.OpenRoot(s.logDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	text, err := root.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New(logGone)
	}
	return string(text), err
}

func (s *CheckpointStore) deleteConversations(sessionID string) error {
	return s.removeConversations(func(name string, _ fs.DirEntry) bool {
		return strings.HasPrefix(name, sessionID+"-")
	})
}

func (s *CheckpointStore) pruneConversations(gone []string, now time.Time) error {
	if s == nil {
		return nil
	}
	return s.removeConversations(func(name string, e fs.DirEntry) bool {
		if slices.ContainsFunc(gone, func(id string) bool { return strings.HasPrefix(name, id+"-") }) {
			return true
		}
		info, err := e.Info()
		return err == nil && now.Sub(info.ModTime()) > checkpointMaxSessionAge
	})
}

// removeConversations removes the files that are over, which is asked with the
// part of the name after the label.
func (s *CheckpointStore) removeConversations(over func(name string, e fs.DirEntry) bool) error {
	entries, err := os.ReadDir(s.logDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing was logged yet
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(s.logDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var errs []error
	for _, e := range entries {
		if name, ok := strings.CutPrefix(e.Name(), conversationLabel); ok && over(name, e) {
			if err := root.Remove(e.Name()); !errors.Is(err, fs.ErrNotExist) { // another kode may have been faster
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
