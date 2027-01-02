package tools

import (
	"bytes"
	"cmp"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// maxUndoBytes is the size of a file of which kode keeps what it has written, to take out its own
// lines when others have gone on with the file.
const maxUndoBytes = 1 << 20

// writtenName is the file in the directory of a session with what kode has written to path last.
func writtenName(path string) string { return "written-" + sha256Hex([]byte(path))[:32] }

// keepWritten notes what path has after a change of kode, or after a rewind. Whoever reads it
// compares its digest, so one that is old or could not be written does no harm.
func keepWritten(sessRoot *os.Root, path string, content []byte) {
	if len(content) <= maxUndoBytes {
		_ = writeAtomicInRoot(sessRoot, writtenName(path), content)
	}
}

// inSession runs do with the directory of a session, if it has one.
func (s *CheckpointStore) inSession(sessionID string, do func(sessRoot *os.Root)) {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if err != nil {
		return
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if err != nil {
		return
	}
	defer func() { _ = sessRoot.Close() }()
	do(sessRoot)
}

// withoutKode is the content now of a file without what kode did to it in chain, which others have
// gone on with. It is an error when the two cannot be told apart.
func (s *CheckpointStore) withoutKode(sessionID, path string, chain []loadedChainEntry, now []byte) ([]byte, error) {
	before, last := chain[0], chain[len(chain)-1].entry.PostSHA256
	err := errors.New("what kode has written is not known any more")
	var written []byte
	s.inSession(sessionID, func(sessRoot *os.Root) {
		written, err = readRegularInRoot(sessRoot, writtenName(path), maxUndoBytes)
	})
	switch {
	case err != nil:
		return nil, err
	case sha256Hex(written) != last:
		return nil, fs.ErrNotExist
	case before.entry.PreState != CheckpointPrePresent || slices.ContainsFunc([][]byte{before.preBytes, written, now}, func(b []byte) bool { return bytes.IndexByte(b, 0) >= 0 }):
		return nil, errors.New("there are no lines to go by")
	}
	out, ok := withoutEdit(linesWithEnds(before.preBytes), linesWithEnds(written), linesWithEnds(now))
	if !ok {
		return nil, errors.New("others have changed the same lines")
	}
	return []byte(strings.Join(out, "")), nil
}

func linesWithEnds(content []byte) []string { return strings.SplitAfter(string(content), "\n") }

// lineEdit puts lines in the place of those of a base from from to to.
type lineEdit struct {
	from, to int
	lines    []string
}

func lineEdits(base, now []string) (out []lineEdit) {
	for _, p := range ui.Places(base, now) {
		from, is := p.Was, p.Is
		if p.WasCount > 0 { // else it is the line before
			from--
		}
		if p.IsCount > 0 {
			is--
		}
		out = append(out, lineEdit{from, from + p.WasCount, now[is : is+p.IsCount]})
	}
	return out
}

// withoutEdit takes the change from before to written out of now, which others have made of
// written. ok is false when they have changed the same lines or those next to them: then nobody
// knows whose they are.
func withoutEdit(before, written, now []string) (out []string, ok bool) {
	edits := lineEdits(written, now)
	for _, back := range lineEdits(written, before) {
		near := func(e lineEdit) bool { return back.from <= e.to && e.from <= back.to }
		if slices.ContainsFunc(edits, near) {
			return nil, false
		}
		edits = append(edits, back)
	}
	slices.SortFunc(edits, func(a, b lineEdit) int { return cmp.Compare(a.from, b.from) })
	at := 0
	for _, e := range edits {
		out = append(append(out, written[at:e.from]...), e.lines...)
		at = e.to
	}
	return append(out, written[at:]...), true
}
