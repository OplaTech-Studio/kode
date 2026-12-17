package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	historyFileName = "history.jsonl"
	// historyKeep is how many prompts a new session loads; the file is cut
	// back to at most this many once it holds twice as many.
	historyKeep = 500
	// historyMaxEntryBytes skips prompts (with their pastes) too large to be
	// worth recalling, so one huge paste cannot bloat every later startup.
	historyMaxEntryBytes = 64 << 10
	// historyMaxFileBytes bounds what a startup reads; a larger file is cut
	// back to half of it.
	historyMaxFileBytes = 8 << 20
)

// promptHistory keeps a project's prompts in ~/.kode/projects/<repo-id>/
// history.jsonl (0600, outside the repository), one JSON object per line,
// appended as prompts are sent so concurrent sessions only add lines.
type promptHistory struct {
	path string
	mu   sync.Mutex
}

func newPromptHistory(projectStateDir string) *promptHistory {
	return &promptHistory{path: filepath.Join(projectStateDir, historyFileName)}
}

// Load returns the newest saved prompts, oldest first. A missing or damaged
// file gives what could be read; history is a convenience, never a reason to
// stop the session.
//
// The file is cut back to the newest historyKeep prompts that fit in half of
// historyMaxFileBytes once it holds twice historyKeep prompts or grows past
// historyMaxFileBytes, so neither many small prompts nor a few large ones let
// it grow without bound.
func (h *promptHistory) Load() []ui.HistoryEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, size, err := readTail(h.path, historyMaxFileBytes)
	if err != nil {
		return nil
	}
	var all []ui.HistoryEntry
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), historyMaxEntryBytes+1024)
	for sc.Scan() {
		var e ui.HistoryEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Text != "" {
			all = append(all, e)
		}
	}
	if len(all) >= 2*historyKeep || size > historyMaxFileBytes {
		all = newestThatFit(all, historyKeep, historyMaxFileBytes/2)
		_ = h.rewriteLocked(all)
	}
	return all[max(0, len(all)-historyKeep):]
}

// newestThatFit returns the newest entries, at most n of them, whose encoded
// lines add up to at most limit bytes.
func newestThatFit(entries []ui.HistoryEntry, n int, limit int) []ui.HistoryEntry {
	start, total := len(entries), 0
	for start > 0 && len(entries)-start < n {
		line, err := json.Marshal(entries[start-1])
		if err != nil || total+len(line)+1 > limit {
			break
		}
		total += len(line) + 1
		start--
	}
	return entries[start:]
}

// Append adds one prompt. Errors are dropped for the same reason as in Load.
func (h *promptHistory) Append(e ui.HistoryEntry) {
	line, err := json.Marshal(e)
	if err != nil || len(line) > historyMaxEntryBytes {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(h.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(append(line, '\n'))
}

func (h *promptHistory) rewriteLocked(entries []ui.HistoryEntry) error {
	var buf bytes.Buffer
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	// A unique temp name keeps two sessions trimming at once from writing
	// into the same file. A prompt another session appends between the read
	// above and this rename is lost; history is a convenience, so that is
	// accepted rather than locking every append.
	tmp, err := os.CreateTemp(filepath.Dir(h.path), historyFileName+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(buf.Bytes())
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), h.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// readTail reads at most limit bytes from the end of a regular file, starting
// at a line boundary, and returns the file size.
func readTail(path string, limit int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, &fs.PathError{Op: "read", Path: path, Err: errors.New("not a regular file")}
	}
	off := max(0, info.Size()-limit)
	buf := make([]byte, info.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil {
		return nil, 0, err
	}
	if off > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	return buf, info.Size(), nil
}
