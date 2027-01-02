package memory

import (
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestSessionStoreRevisionHistoryMoveAndLoad(t *testing.T) {
	t.Parallel()
	s := newInternalSessionStore(t)
	ctx := t.Context()
	saveMessages(t, s, SaveSessionInput{ID: "sess-1", Name: "initial"},
		llm.Message{Role: llm.RoleUser, Content: "one"},
		llm.Message{Role: llm.RoleAssistant, Content: "two"})

	if rev, err := s.Revision(ctx, "sess-1"); err != nil || rev != 1 {
		t.Fatalf("Revision = %d, %v", rev, err)
	}
	if _, err := s.Revision(ctx, "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("Revision missing = %v", err)
	}
	history, err := s.History(ctx, "/w", "sess-1")
	if err != nil || len(history) != 2 || history[0].Content != "one" || history[1].Content != "two" {
		t.Errorf("History = %+v, %v", history, err)
	}
	if _, err := s.History(ctx, "/w", "missing"); err == nil {
		t.Error("History of missing session succeeded")
	}
	if err := s.Move(ctx, "sess-1", "/new/cwd", "/new/root"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if err := s.Move(ctx, "missing", "/new/cwd", "/new/root"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("Move missing = %v", err)
	}
	loaded, err := s.Load(ctx, "/new/cwd", "sess-1")
	if err != nil {
		t.Fatalf("Load moved session: %v", err)
	}
	if loaded.WorktreeRoot != "/new/root" || len(loaded.History) != 2 || loaded.Summary.Name != "initial" {
		t.Errorf("loaded = %+v", loaded)
	}
	if _, err := s.Load(ctx, "/w", "sess-1"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("Load from old cwd = %v, want ErrSessionNotFound", err)
	}
	if _, err := s.Load(ctx, "/new/cwd", "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("Load missing = %v, want ErrSessionNotFound", err)
	}
}

func TestHasWordsFoldsAccentsAndRequiresEveryWord(t *testing.T) {
	t.Parallel()
	cases := []struct {
		text, query string
		want        bool
	}{
		{"Đà Nẵng trip", "da nang", true},
		{"Đà Nẵng trip", "ĐÀ NẴNG", true},
		{"Báo cáo quý", "bao cao", true},
		{"Báo cáo quý", "bao gia", false},
		{"anything", "", false},
		{"anything", "   ", false},
	}
	for _, tc := range cases {
		if got := HasWords(tc.text, tc.query); got != tc.want {
			t.Errorf("HasWords(%q, %q) = %v, want %v", tc.text, tc.query, got, tc.want)
		}
	}
}

func TestNewSessionNameRefusesSelectors(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "   ", "42", "latest", "Latest", "search x", "delete old"} {
		if got, err := NewSessionName(bad); err == nil {
			t.Errorf("NewSessionName(%q) = %q, want an error", bad, got)
		}
	}
	for in, want := range map[string]string{"  The Login\n bug ": "The Login bug", "99 problems": "99 problems"} {
		if got, err := NewSessionName(in); err != nil || got != want {
			t.Errorf("NewSessionName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// Whoever mistypes a name must not read that nothing is saved.
func TestAnUnknownSessionIsNamed(t *testing.T) {
	err := error(unknownSession{selector: "banana"})
	if !errors.Is(err, ErrSessionNotFound) || err.Error() != `no session of this directory is called "banana"; /resume lists them` {
		t.Errorf("the person reads %v", err)
	}
}

// A title typed with decomposed letters is as long as the same one typed otherwise.
func TestAMarkedLetterCountsOnceInASessionName(t *testing.T) {
	t.Parallel()
	want := strings.TrimSpace(strings.Repeat("\u1ec7n ", 30))
	if got := SessionName(strings.Repeat("e\u0323\u0302n ", 30)); got != want {
		t.Errorf("SessionName = %q, want %q", got, want)
	}
}
