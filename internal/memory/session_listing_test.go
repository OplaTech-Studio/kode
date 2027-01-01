package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func newInternalSessionStore(t *testing.T) *SessionStore {
	t.Helper()
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), Migrations())
	t.Cleanup(func() { _ = db.Close() })
	return NewSessionStore(db)
}

func saveOneMessage(t *testing.T, s *SessionStore, id string) {
	t.Helper()
	if _, err := s.Save(context.Background(), SaveSessionInput{
		ID: id, CWD: "/w", WorktreeRoot: "/w",
		History: []llm.Message{{Role: llm.RoleUser, Content: id}},
	}); err != nil {
		t.Fatal(err)
	}
}

// The short id /resume lists must restore the session it stands for.
func TestShortSessionIDResumesItsSession(t *testing.T) {
	s := newInternalSessionStore(t)
	// Two ids kode makes 8.2 seconds apart.
	a, b := "01a29c98-0b56-7000-86be-d5c02f1f635e", "01a29c98-2b56-7000-8e90-6a22a25224e9"
	saveOneMessage(t, s, a)
	saveOneMessage(t, s, b)
	if ShortSessionID(a) == ShortSessionID(b) {
		t.Errorf("sessions %s and %s are both listed as %q", a, b, ShortSessionID(a))
	}
	for _, id := range []string{a, b} {
		res, err := s.Resume(context.Background(), "/w", ShortSessionID(id), agent.PrefixOptions{})
		if err != nil {
			t.Errorf("/resume %s: %v (ambiguous: %v)", ShortSessionID(id), err, errors.Is(err, ErrAmbiguousSessionPrefix))
			continue
		}
		if res.Session.Summary.ID != id {
			t.Errorf("/resume %s restored %s, want %s", ShortSessionID(id), res.Session.Summary.ID, id)
		}
	}
}

// "latest" is the session saved last, whatever its fraction of a second.
func TestLatestSessionIsTheLastSaved(t *testing.T) {
	s := newInternalSessionStore(t)
	base := time.Date(2026, 12, 22, 3, 0, 5, 0, time.UTC)
	at := base
	s.nowFn = func() time.Time { return at }
	saveOneMessage(t, s, "older")
	at = base.Add(500 * time.Millisecond)
	saveOneMessage(t, s, "newer")
	list, err := s.ListByCWD(context.Background(), "/w", 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range list {
		ids = append(ids, x.ID)
	}
	if !slices.Equal(ids, []string{"newer", "older"}) {
		t.Errorf("sessions newest first = %v, want [newer older]", ids)
	}
}

// A script with kode -p saves hundreds of sessions, and the one that the user wants to go
// on with still is in the list.
func TestListHasAllSessionsThatItIsAskedFor(t *testing.T) {
	s := newInternalSessionStore(t)
	base := time.Date(2026, 12, 22, 3, 0, 5, 0, time.UTC)
	at := base
	s.nowFn = func() time.Time { return at }
	const all = 510
	for i := range all {
		at = base.Add(time.Duration(i) * time.Second)
		saveOneMessage(t, s, fmt.Sprintf("s%03d", i))
	}
	list, err := s.ListByCWD(t.Context(), "/w", math.MaxInt)
	if err != nil || len(list) != all || list[all-1].ID != "s000" {
		t.Errorf("%d of %d sessions are listed, %v", len(list), all, err)
	}
	for sel, want := range map[string]string{"1": "s509", "510": "s000"} {
		if got, err := s.Find(t.Context(), "/w", sel); err != nil || got.ID != want {
			t.Errorf("/resume %s = %q, %v, want %s", sel, got.ID, err, want)
		}
	}
	if _, err := s.Find(t.Context(), "/w", "511"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("/resume 511: %v", err)
	}
}
