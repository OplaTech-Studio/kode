package artifact

import "github.com/OplaTech-Studio/kode/internal/ui"

// Source is artifact id as the viewer reads and comments on it.
func (s *Store) Source(id string) ui.ArtifactSource { return source{s: s, id: id} }

type source struct {
	s  *Store
	id string
}

func (v source) Info() (ui.ArtifactInfo, error) {
	m, err := v.s.Get(v.id)
	if err != nil {
		return ui.ArtifactInfo{}, err
	}
	return ui.ArtifactInfo{
		Name: m.Name, Kind: string(m.Kind), Status: string(m.Status), Reason: m.Reason,
		Revision: m.Revision, UpdatedAt: m.UpdatedAt,
	}, nil
}

func (v source) Content(rev int) (string, error) { return v.s.Revision(v.id, rev) }

func (v source) Comments() ([]ui.ArtifactComment, error) {
	cs, err := v.s.Comments(v.id)
	if err != nil {
		return nil, err
	}
	out := make([]ui.ArtifactComment, len(cs))
	for i, c := range cs {
		out[i] = ui.ArtifactComment{
			ID: c.ID, Revision: c.Revision, LineStart: c.LineStart, LineEnd: c.LineEnd,
			Quote: c.Quote, Body: c.Body, Author: c.Author, Resolved: c.Resolved, Delivered: c.Delivered,
		}
	}
	return out, nil
}

func (v source) AddComment(c ui.ArtifactComment) error {
	_, err := v.s.Comment(v.id, Comment{
		Revision: c.Revision, LineStart: c.LineStart, LineEnd: c.LineEnd,
		Quote: c.Quote, Body: c.Body, Author: c.Author,
	})
	return err
}

func (v source) EditComment(id, body string) error { return v.s.UpdateComment(v.id, id, &body, nil) }

func (v source) ResolveComment(id string, resolved bool) error {
	return v.s.UpdateComment(v.id, id, nil, &resolved)
}

func (v source) DeleteComment(id string) error { return v.s.DeleteComment(v.id, id) }
