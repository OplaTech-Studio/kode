package artifact

import (
	"errors"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestSourceReadsInfoContentAndComments(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	m, err := s.Write(KindPlan, "plan.md", "alpha\nbeta\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus(m.ID, StatusRejected, "missing step"); err != nil {
		t.Fatal(err)
	}
	c, err := s.Comment(m.ID, Comment{LineStart: 2, LineEnd: 2, Quote: "beta", Body: "rename it", Author: AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	src := s.Source(m.ID)
	info, err := src.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	current, err := s.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "plan.md" || info.Kind != "plan" || info.Status != string(StatusRejected) || info.Reason != "missing step" || info.Revision != 1 || !info.UpdatedAt.Equal(current.UpdatedAt) {
		t.Fatalf("Info = %+v", info)
	}
	if text, err := src.Content(1); err != nil || text != "alpha\nbeta\n" {
		t.Fatalf("Content(1) = %q, %v", text, err)
	}
	if _, err := src.Content(2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Content(2) = %v, want ErrNotFound", err)
	}
	comments, err := src.Comments()
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(comments) != 1 {
		t.Fatalf("Comments = %+v, want one", comments)
	}
	got := comments[0]
	if got.ID != c.ID || got.Revision != 1 || got.LineStart != 2 || got.LineEnd != 2 || got.Quote != "beta" || got.Body != "rename it" || got.Author != AuthorAgent || got.Resolved || got.Delivered {
		t.Fatalf("comment = %+v, want %+v", got, c)
	}
}

func TestSourceChangesAndDeletesComments(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	m, err := s.Write(KindDoc, "doc.md", "one\ntwo\n")
	if err != nil {
		t.Fatal(err)
	}
	src := s.Source(m.ID)
	if err := src.AddComment(ui.ArtifactComment{Revision: 1, LineStart: 1, LineEnd: 1, Quote: "one", Body: "first", Author: AuthorUser}); err != nil {
		t.Fatalf("AddComment: %v", err)
	}
	comments, err := src.Comments()
	if err != nil || len(comments) != 1 {
		t.Fatalf("Comments = %+v, %v", comments, err)
	}
	id := comments[0].ID
	if err := src.AddComment(ui.ArtifactComment{LineStart: 9, LineEnd: 9, Body: "outside"}); err == nil {
		t.Error("AddComment accepted a line past the end")
	}
	if err := src.EditComment(id, "rewritten"); err != nil {
		t.Fatalf("EditComment: %v", err)
	}
	if err := src.ResolveComment(id, true); err != nil {
		t.Fatalf("ResolveComment: %v", err)
	}
	comments, err = src.Comments()
	if err != nil || len(comments) != 1 || comments[0].Body != "rewritten" || !comments[0].Resolved {
		t.Fatalf("after edit and resolve: %+v, %v", comments, err)
	}
	if err := src.ResolveComment(id, false); err != nil {
		t.Fatalf("unresolve: %v", err)
	}
	if comments, _ = src.Comments(); len(comments) != 1 || comments[0].Resolved {
		t.Fatalf("after unresolve: %+v", comments)
	}
	if err := src.DeleteComment(id); err != nil {
		t.Fatalf("DeleteComment: %v", err)
	}
	if err := src.DeleteComment(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteComment = %v, want ErrNotFound", err)
	}
	if comments, _ = src.Comments(); len(comments) != 0 {
		t.Fatalf("comments remain after delete: %+v", comments)
	}
	if err := src.EditComment("missing", "body"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("EditComment of a missing comment = %v, want ErrNotFound", err)
	}
}

func TestSourceOfAMissingArtifactReportsIt(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	src := s.Source("0000000000000000000a")
	if _, err := src.Info(); !errors.Is(err, ErrNotFound) {
		t.Errorf("Info = %v, want ErrNotFound", err)
	}
	if comments, err := src.Comments(); err != nil || len(comments) != 0 {
		t.Errorf("Comments = %+v, %v, want none", comments, err)
	}
	if err := src.AddComment(ui.ArtifactComment{LineStart: 1, LineEnd: 1, Body: "x"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("AddComment = %v, want ErrNotFound", err)
	}
	if err := src.DeleteComment("anything"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteComment = %v, want ErrNotFound", err)
	}
}
