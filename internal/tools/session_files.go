package tools

import (
	"bytes"
	"cmp"
	"maps"
	"path/filepath"
	"slices"
)

// SessionFile is a file that the file tools changed in a session: what it held
// before the first change, and what it holds now.
type SessionFile struct {
	Path             string
	Before, After    string
	Created, Deleted bool
	// Unknown is why the two cannot be compared, or "".
	Unknown string
	// OthersToo means that something else changed the file as well.
	OthersToo bool
}

// SessionFiles lists the files that the file tools changed in a session and
// that are not as they were, by path. What a shell command changed is in it
// only for a file that they changed too.
func (r *Registry) SessionFiles(sessionID string) ([]SessionFile, error) {
	if r == nil || r.fsState == nil || r.fsState.checkpoints == nil {
		return nil, nil
	}
	chains, err := r.fsState.checkpoints.loadChainsFrom(sessionID, 1, maxReadableFileBytes)
	if err != nil {
		return nil, err
	}
	var files []SessionFile
	for _, path := range slices.Sorted(maps.Keys(chains)) {
		if f, changed := r.fsState.sessionFile(path, chains[path]); changed {
			files = append(files, f)
		}
	}
	return files, nil
}

func (s *sharedFSState) sessionFile(path string, chain []loadedChainEntry) (f SessionFile, changed bool) {
	first, last := chain[0], chain[len(chain)-1]
	cleanRel := filepath.FromSlash(path)
	defer s.pathLocks.Lock(s.trackerKeyForRel(cleanRel))()
	f = SessionFile{Path: path, Unknown: cmp.Or(s.checkRestoreTargetSafety(cleanRel), first.missing())}
	if f.Unknown != "" {
		return f, true
	}
	now, _, exists, failed := s.readForWrite(cleanRel)
	if failed != nil {
		f.Unknown = failed.Content
		return f, true
	}
	existed := first.entry.PreState == CheckpointPrePresent
	if existed == exists && bytes.Equal(first.preBytes, now) {
		return f, false
	}
	f.Created, f.Deleted = !existed, !exists
	f.OthersToo = chainBroken(chain) || fileState(now, exists) != last.entry.PostSHA256
	if bytes.IndexByte(first.preBytes, 0) >= 0 || bytes.IndexByte(now, 0) >= 0 {
		f.Unknown = "binary"
		return f, true
	}
	f.Before, f.After = string(first.preBytes), string(now)
	return f, true
}
