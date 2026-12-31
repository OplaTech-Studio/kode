package remotesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

const (
	// featureNotes is a server that keeps the lines of a user for all projects.
	featureNotes = "notes"
	workNote     = "note"
	// maxNoteBytes bounds a line that is shared: every session on every machine reads it.
	maxNoteBytes = 8 << 10
)

// UserNotes keeps what a user wants in every project the same on all their machines,
// line by line: a line that is added on one comes to the others, and one that is taken
// back goes there too.
type UserNotes struct {
	Store *memory.PinnedStore
	// User tells the user from others who share the server, on every machine alike: the
	// address in their git config. Only a hash of it goes there. "" keeps the lines here.
	User string
	// StatePath is where it stands which lines the server knows.
	StatePath string
	// OnChanged gets the lines that came from another machine, and those that were taken
	// back there.
	OnChanged func(came, gone []string)
}

type notesState struct {
	Source string   `json:"source"`
	Seq    int64    `json:"seq"`
	Known  []string `json:"known"` // the ids of the lines that both sides had last time
}

// noteID is the same for a line as somebody typed it and as another machine keeps it.
func noteID(line string) string {
	sum := sha256.Sum256([]byte(memory.PinnedLine(line)))
	return hex.EncodeToString(sum[:12])
}

// syncNotesLocked is one round of that. s.mu is held.
func (s *Syncer) syncNotesLocked(ctx context.Context) error {
	n := s.notes
	if n == nil || n.Store == nil || strings.TrimSpace(n.User) == "" || !slices.Contains(s.server.Features, featureNotes) {
		return nil
	}
	project := ProjectIDForKey("user:" + strings.ToLower(strings.TrimSpace(n.User)))
	if !s.notesReady {
		if _, err := s.client.EnsureProject(ctx, project, "What you want in every project"); err != nil && statusCode(err) != http.StatusConflict {
			return fmt.Errorf("sync the memory of every project: %w", err)
		}
		s.notesReady = true
	}
	unlock, err := config.LockFile(n.StatePath) // each kode of this machine syncs it
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.exchangeNotes(ctx, project); err != nil {
		return fmt.Errorf("sync the memory of every project: %w", err)
	}
	return nil
}

func (s *Syncer) exchangeNotes(ctx context.Context, project string) error {
	n, source := s.notes, s.remote.URL+" "+s.server.Instance
	st, err := loadNotes(n.StatePath)
	if err != nil {
		return err
	}
	if st.Source != source {
		st = notesState{Source: source}
	}
	there, gone, err := s.readNotes(ctx, project, &st)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, id := range st.Known {
		known[id] = true
	}
	var came, left []string
	lines, err := n.Store.Update(func(lines []string) (merged []string) {
		merged, came, left = mergeNotes(lines, known, gone, there)
		return merged
	})
	if err != nil {
		return fmt.Errorf("%s: %w", n.Store.Path(), err)
	}
	if len(came)+len(left) > 0 && n.OnChanged != nil {
		n.OnChanged(came, left)
	}
	if st.Known, err = s.sendNotes(ctx, project, lines, known, gone, there); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(n.StatePath, raw, 0o600)
}

// mergeNotes takes the lines out that are gone there and adds those that are new, and
// returns both apart too. known are those that both sides had last time.
func mergeNotes(lines []string, known, gone map[string]bool, there map[string]string) (merged, came, left []string) {
	have := map[string]bool{}
	for _, l := range lines {
		if id := noteID(l); gone[id] { // also when it is not known what both sides had
			left = append(left, l)
		} else {
			merged, have[id] = append(merged, l), true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(there)) {
		if !have[id] && !known[id] { // one that was known has been taken back here
			merged, came = append(merged, there[id]), append(came, there[id])
		}
	}
	return merged, came, left
}

// sendNotes adds there what only this machine has and deletes what it has taken back,
// and returns the ids of the lines that both sides have now.
func (s *Syncer) sendNotes(ctx context.Context, project string, lines []string, known, gone map[string]bool, there map[string]string) (both []string, err error) {
	for _, l := range lines {
		id := noteID(l)
		if strings.TrimSpace(l) == "" || len(l) > maxNoteBytes || memory.ScrubSecrets(l) != l {
			continue // a credential stays here
		}
		if there[id] == "" && !known[id] {
			if err := s.client.putWork(ctx, project, memory.WorkItem{Kind: workNote, ID: id, Content: l}); err != nil {
				return nil, err
			}
		}
		both = append(both, id)
		delete(there, id)
		delete(known, id)
	}
	for id := range there {
		known[id] = true
	}
	for id := range known { // both sides had it, and it is not here any more
		if gone[id] {
			continue
		}
		if err := s.client.deleteWork(ctx, project, workNote, id); err != nil {
			return nil, err
		}
	}
	return both, nil
}

// readNotes returns the lines that were added there since st, by id, and those that
// are gone, and moves st on.
func (s *Syncer) readNotes(ctx context.Context, project string, st *notesState) (there map[string]string, gone map[string]bool, err error) {
	there, gone = map[string]string{}, map[string]bool{}
	for range maxPagesPerSync {
		page, err := s.client.listWork(ctx, project, st.Seq)
		if err != nil {
			return nil, nil, err
		}
		if page.NextAfter < st.Seq { // a backup from before: what it lacks is sent again
			*st = notesState{Source: st.Source}
			clear(there)
			clear(gone)
			continue
		}
		for _, raw := range page.Items {
			w, err := readWork(raw)
			if err != nil {
				continue // no line of kode; it is left there
			}
			line := memory.PinnedLine(w.Content)
			delete(there, w.ID)
			delete(gone, w.ID)
			switch {
			case w.Deleted:
				gone[w.ID] = true
			case line != "" && len(line) <= maxNoteBytes && noteID(line) == w.ID:
				there[w.ID] = line
			}
		}
		st.Seq = page.NextAfter
		if !page.HasMore {
			break
		}
	}
	return there, gone, nil
}

func loadNotes(path string) (st notesState, err error) {
	raw, err := config.ReadRegularFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	// Damaged, it is as on a new machine: both sides are looked through again.
	if read := (notesState{}); json.Unmarshal(raw, &read) == nil {
		st = read
	}
	return st, nil
}
