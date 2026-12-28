package ui

import (
	"bytes"
	"strings"
	"testing"
)

// commented is an artifact with two comments that kode has not seen among some that
// need no answer.
func commented(kind, status string) *fakeArtifact {
	src := newFakeArtifact(kind, samplePlan)
	src.info.Status = status
	src.comments = []ArtifactComment{
		{ID: "a", Revision: 1, LineStart: 1, LineEnd: 1, Body: "one", Author: "user"},
		{ID: "b", Revision: 1, LineStart: 3, LineEnd: 3, Body: "two", Author: "user"},
		{ID: "c", Revision: 1, LineStart: 3, LineEnd: 3, Body: "done", Author: "user", Resolved: true},
		{ID: "d", Revision: 1, LineStart: 3, LineEnd: 3, Body: "seen", Author: "user", Delivered: true},
		{ID: "e", Revision: 1, LineStart: 3, LineEnd: 3, Body: "of kode", Author: "agent"},
	}
	return src
}

func TestSSendsTheCommentsOfTheViewer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind, status string
		review       bool
		bar          string // what s does, as the last row says
		want         ArtifactAction
	}{
		"a document":                 {"doc", "draft", false, "s send 2 comments · c comment · v revisions · q close", ArtifactSendComments},
		"a diff":                     {ArtifactDiff, "+1 -1", false, "s send 2 comments · c comment · q close", ArtifactSendComments},
		"a plan that was approved":   {"plan", "approved", false, "r reject · s send 2 comments · c comment", ArtifactSendComments},
		"a plan that is a draft":     {"plan", "draft", false, "s request changes (2 comments)", ArtifactRequestChanges},
		"a plan that was submitted":  {"plan", "submitted", false, "s request changes (2 comments)", ArtifactRequestChanges},
		"a plan that needs changes":  {"plan", "changes_requested", false, "s request changes (2 comments)", ArtifactRequestChanges},
		"a plan that kode waits for": {"plan", "approved", true, "s request changes (2 comments)", ArtifactRequestChanges},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newTestView(t, commented(tc.kind, tc.status), tc.review, 100, 30)
			if rows := strings.Split(rendered(v), "\n"); !strings.Contains(rows[len(rows)-1], tc.bar) {
				t.Errorf("the last row is %q, want %q in it", rows[len(rows)-1], tc.bar)
			}
			if done, err := keys(v, text("s")); !done || err != nil || v.decision != (ArtifactDecision{Action: tc.want}) {
				t.Errorf("s: done %v, %v, %+v", done, err, v.decision)
			}
		})
	}
}

func TestSNeedsACommentToSend(t *testing.T) {
	t.Parallel()
	src := commented("doc", "draft")
	src.comments = src.comments[2:]
	v := newTestView(t, src, false, 100, 30)
	if done, _ := keys(v, text("s")); done || !strings.Contains(v.notice, "no open comments to send") {
		t.Errorf("s without a comment: done %v, %q", done, v.notice)
	}
	if bar := rendered(v); strings.Contains(bar, "s send") {
		t.Errorf("nothing is there to send:\n%s", bar)
	}
	_, _ = keys(v, text("c"), text("a new one"), key(keyEnter))
	if bar := rendered(v); !strings.Contains(bar, "s send 1 comment ·") {
		t.Errorf("the comment cannot be sent:\n%s", bar)
	}
}

func TestTheClassicDialogSendsTheCommentsToo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind, status string
		typed        []string
		label        string
		want         ArtifactAction
	}{
		"a document":                 {"doc", "draft", []string{"2"}, "2. Send 2 comments to kode", ArtifactSendComments},
		"after one more":             {"doc", "draft", []string{"1", "5\r", "three\r", "2"}, "2. Send 3 comments to kode", ArtifactSendComments},
		"left without sending":       {"doc", "draft", []string{"3"}, "3. Done", ArtifactClosed},
		"a plan that was approved":   {"plan", "approved", []string{"5"}, "5. Send 2 comments to kode", ArtifactSendComments},
		"a plan that waits for that": {"plan", "submitted", []string{"5"}, "5. Request changes (2 comments)", ArtifactRequestChanges},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			ed := NewEditor(EditorOptions{In: &chunks{parts: tc.typed}, Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 80, rows: 40}})
			p := NewPrompter(PrompterOptions{Editor: ed, Out: &out, Styles: NewStyles(true)})
			dec, err := p.ViewArtifact(t.Context(), commented(tc.kind, tc.status), false)
			if err != nil || dec != (ArtifactDecision{Action: tc.want}) || !strings.Contains(out.String(), tc.label) {
				t.Errorf("ViewArtifact = %+v, %v, want %d and %q in\n%s", dec, err, tc.want, tc.label, out.String())
			}
		})
	}
}
