package tools

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"
)

// What is known of the files of a conversation lies beside its checkpoints, so that it can
// be said after kode was left which cell was changed in between.
const (
	knownSuffix = ".known"
	// A text with more lines is kept there only as a whole.
	maxLinesOnDisk = 2000
	maxKnownOnDisk = 500
	maxKnownBytes  = 8 << 20
)

type fileOnDisk struct {
	Sum   [32]byte
	Size  int64
	Lines []byte      `json:",omitempty"`
	Cells [][3][]byte `json:",omitempty"` // id, source, outputs
	Gone  bool        `json:",omitempty"`
	Times int         `json:",omitempty"`
}

func (s *sharedFSState) saveKnown() {
	s.recallKnown()
	t, session := s.defaultTracker, s.hooks.currentSessionID()
	t.mu.Lock()
	if !t.changedKnown || !validCheckpointSessionID(session) || s.checkpoints == nil || s.checkpoints.dir == "" {
		t.mu.Unlock()
		return
	}
	t.changedKnown = false
	files := make(map[string]fileOnDisk, len(t.known))
	for key, k := range t.known {
		if !k.since.IsZero() || len(files) == maxKnownOnDisk {
			continue
		}
		f := fileOnDisk{Sum: k.sum, Size: k.size, Gone: k.gone, Times: k.times}
		if len(k.lines) <= maxLinesOnDisk*hashBytes {
			f.Lines = []byte(k.lines)
		}
		for _, c := range k.cells {
			f.Cells = append(f.Cells, [3][]byte{[]byte(c.id), []byte(c.source), []byte(c.outputs)})
		}
		files[key] = f
	}
	t.mu.Unlock()
	data, err := json.Marshal(files)
	if err != nil {
		return
	}
	root, err := openCheckpointBaseRoot(s.checkpoints.dir, true)
	if err != nil { // then the next conversation hears that a file has changed, and not where
		return
	}
	defer func() { _ = root.Close() }()
	_ = atomicWriteViaRoot(root, session+knownSuffix, data, 0o600)
}

// recallKnown reads what was known in the conversation that was resumed, once.
func (s *sharedFSState) recallKnown() {
	if !s.recall.Swap(false) || s.checkpoints == nil || s.checkpoints.dir == "" {
		return
	}
	session := s.hooks.currentSessionID()
	if !validCheckpointSessionID(session) {
		return
	}
	root, err := openCheckpointBaseRoot(s.checkpoints.dir, false)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	data, err := readRegularInRoot(root, session+knownSuffix, maxKnownBytes)
	var files map[string]fileOnDisk
	if err != nil || json.Unmarshal(data, &files) != nil {
		return
	}
	t := s.defaultTracker
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, f := range files {
		if was := t.known[key]; was != nil && was.since.IsZero() || len(f.Lines)%hashBytes != 0 {
			continue // the agent has read it since
		}
		k := &knownFile{sum: f.Sum, size: f.Size, lines: string(f.Lines), gone: f.Gone, times: f.Times}
		for _, c := range f.Cells {
			k.cells = append(k.cells, knownCell{string(c[0]), string(c[1]), string(c[2])})
		}
		t.setKnown(key, k)
	}
}

// pruneKnown removes what is known in conversations that are over, or older than they get.
func pruneKnown(root *os.Root, over func(session string) bool, now time.Time) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		session, ok := strings.CutSuffix(e.Name(), knownSuffix)
		if !ok {
			continue
		}
		if info, err := e.Info(); over(session) || err == nil && now.Sub(info.ModTime()) > checkpointMaxSessionAge {
			errs = append(errs, root.Remove(e.Name()))
		}
	}
	return errors.Join(errs...)
}
