package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeArtifact is an in-memory ArtifactSource.
type fakeArtifact struct {
	mu       sync.Mutex
	info     ArtifactInfo
	revs     []string
	comments []ArtifactComment
	next     int
	broken   error // of reading the comments
}

func newFakeArtifact(kind string, revs ...string) *fakeArtifact {
	return &fakeArtifact{info: ArtifactInfo{Name: "cache-plan.md", Kind: kind, Status: "submitted", Revision: len(revs)}, revs: revs}
}

func (f *fakeArtifact) Info() (ArtifactInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info, nil
}

func (f *fakeArtifact) Content(rev int) (string, error) {
	if rev < 1 || rev > len(f.revs) {
		return "", errors.New("no such revision")
	}
	return f.revs[rev-1], nil
}

func (f *fakeArtifact) Comments() ([]ArtifactComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.comments), f.broken
}

func (f *fakeArtifact) AddComment(c ArtifactComment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	c.ID = fmt.Sprintf("c%d", f.next)
	f.comments = append(f.comments, c)
	return nil
}

func (f *fakeArtifact) find(id string) int {
	return slices.IndexFunc(f.comments, func(c ArtifactComment) bool { return c.ID == id })
}

func (f *fakeArtifact) EditComment(id, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[f.find(id)].Body = body
	return nil
}

func (f *fakeArtifact) ResolveComment(id string, resolved bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments[f.find(id)].Resolved = resolved
	return nil
}

func (f *fakeArtifact) DeleteComment(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = slices.Delete(f.comments, f.find(id), f.find(id)+1)
	return nil
}

func (f *fakeArtifact) snapshot() []ArtifactComment {
	c, _ := f.Comments()
	return c
}

const samplePlan = "# Plan\n\nIntro line.\n\n- step one\n- step two\n\n```go\nx := 1\ny := 2\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\nLast line.\n"

func newTestView(t *testing.T, src *fakeArtifact, review bool, cols, rows int) *artifactView {
	t.Helper()
	v, err := newArtifactView(NewStyles(true), src, review)
	if err != nil {
		t.Fatal(err)
	}
	v.resize(cols, rows)
	return v
}

func keys(v *artifactView, evs ...inputEvent) (bool, error) {
	for _, ev := range evs {
		done, err := v.handle(ev)
		if done || err != nil {
			return done, err
		}
	}
	return false, nil
}

func text(s string) inputEvent { return inputEvent{kind: keyText, text: s} }
func key(k keyKind) inputEvent { return inputEvent{kind: k} }

func TestLayoutArtifactMapsRowsToSourceLines(t *testing.T) {
	t.Parallel()
	rows, rowUnit, units := layoutArtifact(NewStyles(true), samplePlan, 60)
	if len(rows) != len(rowUnit) {
		t.Fatalf("%d rows, %d row units", len(rows), len(rowUnit))
	}
	at := func(line int) artifactUnit {
		for _, u := range units {
			if line >= u.start && line <= u.end {
				return u
			}
		}
		t.Fatalf("no unit holds line %d", line)
		return artifactUnit{}
	}
	if u := at(1); rows[u.row0] != "Plan" {
		t.Errorf("heading row = %q", rows[u.row0])
	}
	if u := at(5); !strings.Contains(rows[u.row0], "step one") || u.start != 5 || u.end != 5 {
		t.Errorf("list item unit %+v row %q", u, rows[u.row0])
	}
	// Code keeps one unit per line, so a comment can name line 10.
	if u := at(10); u.start != 10 || u.end != 10 || !strings.Contains(rows[u.row0], "y := 2") {
		t.Errorf("code line unit %+v row %q", u, rows[u.row0])
	}
	// A table is one unit over its lines.
	if u := at(14); u.start != 13 || u.end != 15 || u.row1-u.row0 < 5 {
		t.Errorf("table unit %+v", u)
	}
	if u := at(2); !u.blank {
		t.Errorf("blank line unit %+v", u)
	}
}

func TestArtifactViewRendersHostileTextSafely(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("doc", "# Title \x1b]52;c;ZXZpbA==\x07 here\n\nclick \x1b[31mred\x1b[0m and \u202eevil\n")
	src.info.Name = "evil\x1b[2Jname\u202e.md"
	v := newTestView(t, src, false, 80, 20)
	screen := strings.Join(v.render(), "\n")
	if strings.ContainsAny(screen, "\x1b\x07\u202e") {
		t.Fatalf("raw control characters reached the screen:\n%q", screen)
	}
	for _, want := range []string{`\x1b]52`, `\x1b[31m`, `\u202e`, `evil\x1b[2Jname`} {
		if !strings.Contains(screen, want) {
			t.Errorf("escaped form %q not shown:\n%s", want, screen)
		}
	}
}

func TestArtifactViewScrollsAndMovesTheCursor(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	v := newTestView(t, newFakeArtifact("doc", b.String()), false, 60, 20)
	if got := v.render()[2]; !strings.Contains(got, "line 1") || !strings.HasPrefix(got, "❯ ") {
		t.Fatalf("first body row = %q", got)
	}
	_, _ = keys(v, key(keyPageDown))
	if v.top == 0 || v.units[v.cursor].start <= 10 {
		t.Fatalf("pgdn: top %d cursor line %d", v.top, v.units[v.cursor].start)
	}
	_, _ = keys(v, text("G"))
	if v.units[v.cursor].start != 80 || !strings.Contains(strings.Join(v.render(), "\n"), "line 80") {
		t.Fatalf("G: cursor line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, text("g"), text("j"), text("j"), key(keyDown), text("k"))
	if v.units[v.cursor].start != 3 {
		t.Fatalf("j j down k: cursor line %d, want 3", v.units[v.cursor].start)
	}
	top := v.top
	_, _ = v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{wheel: 1}})
	if v.top != top+artifactWheelRows {
		t.Fatalf("wheel: top %d, want %d", v.top, top+artifactWheelRows)
	}
}

func TestArtifactViewCommentsOnASelectionWithKeys(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("plan", samplePlan)
	v := newTestView(t, src, false, 80, 30)
	// Lines 1, 3, 5: two steps down, then select through line 6.
	_, _ = keys(v, key(keyDown), key(keyDown), key(keyShiftDown))
	if s, e := v.selectedLines(); s != 5 || e != 6 {
		t.Fatalf("selection = %d-%d, want 5-6", s, e)
	}
	// "c" and the text arrive as one event, then a line break.
	_, _ = keys(v, text("cfirst line"), key(keyNewline), text("second"))
	if v.panel != panelComment || !strings.Contains(strings.Join(v.render(), "\n"), "Comment on lines 5-6") {
		t.Fatalf("comment input not open:\n%s", strings.Join(v.render(), "\n"))
	}
	_, _ = keys(v, key(keyEnter))
	got := src.snapshot()
	if len(got) != 1 || got[0].LineStart != 5 || got[0].LineEnd != 6 || got[0].Body != "first line\nsecond" || got[0].Revision != 1 {
		t.Fatalf("comments = %+v", got)
	}
	screen := strings.Join(v.render(), "\n")
	if !strings.Contains(screen, "[1]   5 ") || !strings.Contains(screen, "request changes (1 comment)") {
		t.Fatalf("marker or count missing:\n%s", screen)
	}
	src.broken = errors.New("disk error")
	_, _ = keys(v, text("cone more"), key(keyEnter))
	if !strings.Contains(v.notice, "disk error") {
		t.Errorf("the comments cannot be read again, and the view says %q", v.notice)
	}
	src.broken = nil
	src.comments = src.comments[:1]
	// Esc in the input cancels without saving.
	_, _ = keys(v, text("c"), text("draft"), key(keyEscape))
	if len(src.snapshot()) != 1 || v.panel != panelNone {
		t.Fatal("esc saved the comment")
	}
}

func TestArtifactViewSelectsWithAMouseDrag(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("doc", samplePlan)
	v := newTestView(t, src, false, 80, 30)
	rowOf := func(line int) int { // 1-based terminal row of a line's first row
		for _, u := range v.units {
			if u.start == line {
				return u.row0 - v.top + 3
			}
		}
		t.Fatalf("line %d has no unit", line)
		return 0
	}
	mouse := func(m mouseEvent) { _, _ = v.handle(inputEvent{kind: keyMouse, mouse: m}) }
	mouse(mouseEvent{press: true, x: 12, y: rowOf(3)})
	mouse(mouseEvent{drag: true, x: 12, y: rowOf(6)})
	mouse(mouseEvent{release: true, x: 12, y: rowOf(6)})
	if s, e := v.selectedLines(); s != 3 || e != 6 {
		t.Fatalf("drag selected %d-%d, want 3-6", s, e)
	}
	_, _ = keys(v, text("c"), text("tighten this"), key(keyEnter))
	if got := src.snapshot(); len(got) != 1 || got[0].LineStart != 3 || got[0].LineEnd != 6 {
		t.Fatalf("comments = %+v", got)
	}
	// A click without a drag moves the cursor only.
	mouse(mouseEvent{press: true, x: 12, y: rowOf(17)})
	mouse(mouseEvent{release: true, x: 12, y: rowOf(17)})
	if s, e := v.selectedLines(); s != 17 || e != 17 || v.anchor != -1 {
		t.Fatalf("click: %d-%d anchor %d", s, e, v.anchor)
	}
}

func TestArtifactViewJumpsBetweenThreadsAndEditsThem(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("doc", samplePlan)
	src.comments = []ArtifactComment{
		{ID: "a", Revision: 1, LineStart: 5, LineEnd: 5, Body: "first", Author: "user"},
		{ID: "b", Revision: 1, LineStart: 17, LineEnd: 17, Body: "second", Author: "user"},
	}
	src.next = 2
	v := newTestView(t, src, false, 80, 30)
	_, _ = keys(v, text("]"))
	if v.units[v.cursor].start != 5 {
		t.Fatalf("] went to line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, text("]"))
	if v.units[v.cursor].start != 17 {
		t.Fatalf("second ] went to line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, text("["))
	if v.units[v.cursor].start != 5 {
		t.Fatalf("[ went to line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, key(keyEnter))
	if v.panel != panelThread || !strings.Contains(strings.Join(v.render(), "\n"), "Thread · 1 comment") {
		t.Fatalf("thread not shown:\n%s", strings.Join(v.render(), "\n"))
	}
	_, _ = keys(v, text("r"))
	if !src.snapshot()[0].Resolved || !strings.Contains(strings.Join(v.render(), "\n"), "resolved") {
		t.Fatal("r did not resolve")
	}
	_, _ = keys(v, text("e"), key(keyCtrlU), text("rewritten"), key(keyEnter))
	if src.snapshot()[0].Body != "rewritten" {
		t.Fatalf("edit: %+v", src.snapshot()[0])
	}
	_, _ = keys(v, key(keyEnter), text("d"))
	if len(src.snapshot()) != 2 {
		t.Fatal("one d deleted the comment")
	}
	_, _ = keys(v, text("d"))
	if got := src.snapshot(); len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("d d: %+v", got)
	}
}

// The second d of an input method for Vietnamese is a blank, backspaces and "đ".
func TestDeletingACommentWithAnInputMethodOn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		second []inputEvent
		left   int
	}{
		"telex":             {[]inputEvent{text(" "), key(keyBackspace), key(keyBackspace), text("đ")}, 0},
		"without the blank": {[]inputEvent{key(keyBackspace), text("đ")}, 0},
		"another key":       {[]inputEvent{key(keyUp), text("đ")}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := newFakeArtifact("doc", samplePlan)
			src.comments = []ArtifactComment{{ID: "a", Revision: 1, LineStart: 3, LineEnd: 3, Body: "why", Author: "user"}}
			v := newTestView(t, src, false, 80, 30)
			_, _ = keys(v, text("]"), key(keyEnter), text("d"))
			_, _ = keys(v, tc.second...)
			if got := len(src.snapshot()); got != tc.left {
				t.Errorf("%d comments are left, want %d", got, tc.left)
			}
		})
	}
}

func TestArtifactViewPlanDecisions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		evs  []inputEvent
		want ArtifactDecision
	}{
		{"approve with the first choice", []inputEvent{text("a"), key(keyEnter)}, ArtifactDecision{Action: ArtifactApprove, Mode: "acceptEdits"}},
		{"approve in auto mode by number", []inputEvent{text("a"), text("2")}, ArtifactDecision{Action: ArtifactApprove, Mode: "auto"}},
		{"approve each edit with the arrows", []inputEvent{text("a"), key(keyDown), key(keyDown), key(keyEnter)}, ArtifactDecision{Action: ArtifactApprove, Mode: "default"}},
		{"reject with a reason", []inputEvent{text("r"), text("too risky"), key(keyEnter)}, ArtifactDecision{Action: ArtifactReject, Reason: "too risky"}},
		{"request changes", []inputEvent{text("s")}, ArtifactDecision{Action: ArtifactRequestChanges}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeArtifact("plan", samplePlan)
			src.comments = []ArtifactComment{{ID: "a", Revision: 1, LineStart: 3, LineEnd: 3, Body: "why", Author: "user"}}
			v := newTestView(t, src, true, 80, 30)
			done, err := keys(v, tc.evs...)
			if err != nil || !done || v.decision != tc.want {
				t.Fatalf("done %v err %v decision %+v, want %+v", done, err, v.decision, tc.want)
			}
		})
	}

	t.Run("review needs a decision to close and s needs a comment", func(t *testing.T) {
		t.Parallel()
		v := newTestView(t, newFakeArtifact("plan", samplePlan), true, 80, 30)
		if done, _ := keys(v, text("q")); done || !strings.Contains(v.notice, "waits for your decision") {
			t.Fatalf("q closed a review: %q", v.notice)
		}
		if done, _ := keys(v, text("s")); done || !strings.Contains(v.notice, "no open comments") {
			t.Fatalf("s without comments: %q", v.notice)
		}
		if _, err := keys(v, key(keyCtrlC)); !errors.Is(err, ErrInputInterrupted) {
			t.Fatalf("ctrl+c = %v", err)
		}
	})
	t.Run("documents have no plan actions", func(t *testing.T) {
		t.Parallel()
		v := newTestView(t, newFakeArtifact("doc", samplePlan), false, 80, 30)
		bar := v.render()[len(v.render())-1]
		if strings.Contains(bar, "approve") || !strings.Contains(bar, "c comment · v revisions · q close") {
			t.Fatalf("doc action bar = %q", bar)
		}
		if done, _ := keys(v, text("a")); done || v.panel != panelNone {
			t.Fatal("a acted on a document")
		}
		if done, _ := keys(v, text("q")); !done || v.decision.Action != ArtifactClosed {
			t.Fatal("q did not close")
		}
	})
	t.Run("only ctrl+c leaves a document as interrupted", func(t *testing.T) {
		t.Parallel()
		for _, ev := range []inputEvent{text("q"), key(keyEscape), key(keyCtrlC)} {
			v := newTestView(t, newFakeArtifact("doc", samplePlan), false, 80, 30)
			want := ArtifactDecision{Action: ArtifactClosed, Interrupted: ev.kind == keyCtrlC}
			if done, err := keys(v, ev); !done || err != nil || v.decision != want {
				t.Errorf("%+v: done %v, err %v, decision %+v, want %+v", ev, done, err, v.decision, want)
			}
		}
	})
}

// kode goes by the latest revision, so an older one on the screen is not what would be approved.
func TestAnOlderRevisionIsNotApproved(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("plan", "old text\n", "new text\n"), false, 80, 20)
	_, _ = keys(v, text("v"), key(keyDown), key(keyEnter), text("a"))
	if v.rev != 1 || v.panel == panelApprove || !strings.Contains(v.notice, "this is revision 1, and kode goes by revision 2: v shows it") {
		t.Errorf("revision %d, panel %v, notice %q", v.rev, v.panel, v.notice)
	}
	_, _ = keys(v, text("v"), key(keyEnter), text("a"))
	if v.rev != 2 || v.panel != panelApprove {
		t.Errorf("revision %d, panel %v, notice %q", v.rev, v.panel, v.notice)
	}
}

func TestArtifactViewSwitchesRevisions(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("plan", "old text\n", "new text\n")
	src.comments = []ArtifactComment{{ID: "a", Revision: 1, LineStart: 1, LineEnd: 1, Body: "on the old one", Author: "user"}}
	v := newTestView(t, src, false, 80, 20)
	screen := strings.Join(v.render(), "\n")
	if !strings.Contains(screen, "new text") || !strings.Contains(screen, "revision 2") || strings.Contains(screen, "[1]") {
		t.Fatalf("latest revision:\n%s", screen)
	}
	_, _ = keys(v, text("v"), key(keyDown), key(keyEnter))
	screen = strings.Join(v.render(), "\n")
	if !strings.Contains(screen, "old text") || !strings.Contains(screen, "revision 1 of 2") || !strings.Contains(screen, "[1]") {
		t.Fatalf("revision 1:\n%s", screen)
	}
	_, _ = keys(v, text("c"), text("x"), key(keyEnter))
	if got := src.snapshot(); got[len(got)-1].Revision != 1 {
		t.Fatalf("comment on the shown revision went to %d", got[len(got)-1].Revision)
	}
}

func TestPlanSubmitOpensTheViewerInFullscreen(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 30)
	_, _ = r.scr.Write([]byte("conversation so far\r\n"))
	src := newFakeArtifact("plan", samplePlan)
	src.info.Approving = "It starts a run."
	type result struct {
		dec ArtifactDecision
		err error
	}
	done := make(chan result, 1)
	go func() {
		dec, err := r.p.ViewArtifact(r.ctx, src, true)
		done <- result{dec, err}
	}()
	r.waitScreen(t, "the viewer", func(rows []string) bool {
		s := strings.Join(rows, "\n")
		return strings.Contains(s, "Artifact · cache-plan.md") && strings.Contains(s, "waiting for your decision") &&
			strings.Contains(s, "a approve · r reject · c comment · s request changes · v revisions") && !strings.Contains(s, "conversation so far")
	})
	r.typeKeys(t, "j")
	r.typeKeys(t, "cneeds numbers\r")
	r.waitScreen(t, "the marker", shows("[1]   3 "))
	r.typeKeys(t, "a")
	r.waitScreen(t, "the mode choice", shows("Yes, and run in auto mode"))
	r.waitScreen(t, "what approving does", shows("It starts a run."))
	r.typeKeys(t, "3")
	select {
	case res := <-done:
		if res.err != nil || res.dec != (ArtifactDecision{Action: ArtifactApprove, Mode: "default"}) {
			t.Fatalf("ViewArtifact = %+v, %v", res.dec, res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the viewer did not close")
	}
	r.waitScreen(t, "the conversation", shows("conversation so far"))
}

func TestEnterApprovesAPlanInTheModeOfTheSession(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]string{"auto": "auto", "default": "default", "acceptEdits": "acceptEdits", "plan": "acceptEdits"} {
		r := newFullscreenRig(t, 90, 30)
		r.p.mode = func() string { return mode }
		done := make(chan ArtifactDecision, 1)
		go func() {
			dec, _ := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true)
			done <- dec
		}()
		r.waitScreen(t, "the viewer", shows("a approve"))
		r.typeKeys(t, "a")
		r.waitScreen(t, "the mode choice", shows("2. Yes, and run in auto mode")) // the numbers never change
		r.typeKeys(t, "\r")
		select {
		case dec := <-done:
			if dec.Mode != want {
				t.Errorf("in %s mode enter goes on in %s, want %s", mode, dec.Mode, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the viewer did not close")
		}
	}
}

func TestViewArtifactClassicPrintsLineNumbersAndAsks(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("plan", samplePlan)
	src.info.Approving = "It starts a run."
	// 4: add a comment on lines 5-6, then 2: approve in auto mode.
	var out bytes.Buffer
	ed := NewEditor(EditorOptions{In: &chunks{parts: []string{"4", "5-6\r", "keep it short\r", "2"}}, Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 80, rows: 40}})
	p := NewPrompter(PrompterOptions{Editor: ed, Out: &out, Styles: NewStyles(true)})
	dec, err := p.ViewArtifact(context.Background(), src, true)
	if err != nil || dec != (ArtifactDecision{Action: ArtifactApprove, Mode: "auto"}) {
		t.Fatalf("ViewArtifact = %+v, %v\n%s", dec, err, out.String())
	}
	got := src.snapshot()
	if len(got) != 1 || got[0].LineStart != 5 || got[0].LineEnd != 6 || got[0].Body != "keep it short" {
		t.Fatalf("comments = %+v", got)
	}
	printed := out.String()
	for _, want := range []string{"      5 • step one", "Approve this plan? It starts a run.", "4. Add a comment (by line number)", "comment saved on lines 5-6", "Request changes (1 comment)"} {
		if !strings.Contains(printed, want) {
			t.Errorf("classic output lacks %q:\n%s", want, printed)
		}
	}
}

func TestViewArtifactClassicRejectsWithFeedback(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ed := NewEditor(EditorOptions{In: &chunks{parts: []string{"6not now\r"}}, Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 80, rows: 40}})
	p := NewPrompter(PrompterOptions{Editor: ed, Out: &out, Styles: NewStyles(true)})
	dec, err := p.ViewArtifact(context.Background(), newFakeArtifact("plan", samplePlan), true)
	if err != nil || dec != (ArtifactDecision{Action: ArtifactReject, Reason: "not now"}) {
		t.Fatalf("ViewArtifact = %+v, %v", dec, err)
	}
}

func TestViewArtifactClassicSaysThatCtrlCClosedIt(t *testing.T) {
	t.Parallel()
	for key, interrupted := range map[string]bool{"2": false, "\x03": true} {
		var out bytes.Buffer
		ed := NewEditor(EditorOptions{In: &chunks{parts: []string{key}}, Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 80, rows: 40}})
		p := NewPrompter(PrompterOptions{Editor: ed, Out: &out, Styles: NewStyles(true)})
		dec, err := p.ViewArtifact(context.Background(), newFakeArtifact("doc", samplePlan), false)
		if want := (ArtifactDecision{Action: ArtifactClosed, Interrupted: interrupted}); err != nil || dec != want {
			t.Errorf("%q: ViewArtifact = %+v, %v, want %+v", key, dec, err, want)
		}
	}
}

// chunks yields one part per Read, as keys typed one prompt at a time
// arrive, so a dialog does not drop the answers to the prompts after it.
type chunks struct{ parts []string }

func (c *chunks) Read(p []byte) (int, error) {
	if len(c.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.parts[0])
	c.parts[0] = c.parts[0][n:]
	if c.parts[0] == "" {
		c.parts = c.parts[1:]
	}
	return n, nil
}

// rawTTY records raw mode changes around a resizable terminal.
type rawTTY struct {
	*resizableTTY
}

func (t rawTTY) MakeRaw() (func(), error) {
	t.record("raw")
	return func() { t.record("unraw") }, nil
}

func TestArtifactListHandsTheTerminalToTheEditorAndTakesItBack(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	buf := &syncBuf{}
	tty := rawTTY{newResizableTTY(80, 24)}
	listens := make(chan struct{}, 10) // the list drops what was typed before it showed
	tty.flush = func() int { listens <- struct{}{}; return 0 }
	scr := NewScreen(buf, tty, NewStyles(true))
	ed := NewEditor(EditorOptions{In: pr, Out: scr, Styles: NewStyles(true), Terminal: tty, Screen: scr})
	ctx, cancel := context.WithCancel(context.Background())
	if err := ed.SetFullscreen(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ed.SetFullscreen(ctx, false); cancel(); _ = pw.Close() })
	p := NewPrompter(PrompterOptions{Editor: ed, Out: scr, Styles: NewStyles(true)})

	var during string
	var outDuring int
	ran := make(chan int, 1)
	opts := ArtifactListOptions{
		Rows:    []ArtifactRow{{Name: "plan.md", Kind: "plan"}, {Name: "notes.md", Kind: "doc"}},
		Preview: func(i int) (string, error) { return "the text of " + []string{"plan.md", "notes.md"}[i], nil },
		Editor: func(_ context.Context, i int) (string, error) {
			during = tty.log()
			outDuring = len(buf.String())
			ran <- i
			return "saved your edit as revision 2", nil
		},
	}
	type result struct {
		idx int
		act ArtifactListAction
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		idx, act, ok, err := p.ArtifactList(ctx, opts)
		done <- result{idx, act, ok, err}
	}()
	waitFor := func(what string, ok func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !ok(strings.Join(frame(scr, buf), "\n")) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s:\n%s", what, strings.Join(frame(scr, buf), "\n"))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("the list", func(s string) bool { return strings.Contains(s, "❯ plan.md  [open]  approve  reject") })
	<-listens
	before := tty.log()
	_, _ = io.WriteString(pw, "p\x1b[B") // with the preview, whose rows are kept
	waitFor("the preview", func(s string) bool {
		return strings.Contains(s, "❯ notes.md") && strings.Contains(s, "the text of notes.md")
	})
	_, _ = io.WriteString(pw, "\x07") // ctrl+g
	select {
	case i := <-ran:
		if i != 1 {
			t.Fatalf("editor opened row %d, want 1", i)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctrl+g did not run the editor")
	}
	waitFor("the note", func(s string) bool { return strings.Contains(s, "saved your edit as revision 2") })
	handed := strings.TrimPrefix(during, before)
	if !strings.Contains(handed, "unraw") || !strings.Contains(handed, "cooked") {
		t.Fatalf("terminal not handed over before the editor ran: %q", handed)
	}
	after := strings.TrimPrefix(tty.log(), during)
	if !strings.Contains(after, "raw") {
		t.Fatalf("raw mode not taken back after the editor: %q", after)
	}
	all := buf.String()
	if i := strings.LastIndex(all[:outDuring], leaveAltScreen); i < 0 {
		t.Fatal("fullscreen was not left for the editor")
	}
	if !strings.Contains(all[outDuring:], enterAltScreen) {
		t.Fatal("fullscreen was not entered again after the editor")
	}
	_, _ = io.WriteString(pw, "\x1b")
	if res := <-done; res.ok || res.err != nil {
		t.Fatalf("esc = %+v", res)
	}
}

func TestArtifactListRowsActionsMediaAndPreview(t *testing.T) {
	t.Parallel()
	rows := []ArtifactRow{
		{Name: "plan.md", Kind: "plan", Detail: "plan · rev 2"},
		{Name: "notes\x1b[31m.md", Kind: "doc", Detail: "doc · rev 1"},
		{Name: "shot-1.png", Kind: "media", Detail: "media · 4 KB"},
		{Name: "shot-2.png", Kind: "media", Detail: "media · 9 KB"},
	}
	preview := func(i int) (string, error) {
		if rows[i].Kind == "media" {
			return "", nil
		}
		return "# Heading " + rows[i].Name + "\n\nbody text\n", nil
	}
	cases := []struct {
		name    string
		input   string
		wantIdx int
		wantAct ArtifactListAction
		wantOK  bool
		screen  []string
	}{
		{"enter opens", "\r", 0, ArtifactOpen, true, []string{"❯ plan.md  [open]  approve  reject  plan · rev 2", "Media · 2 items (enter to expand)", "←/→ to choose what to do · enter to do it"}},
		{"right arrow then enter approves", "\x1b[C\r", 0, ArtifactListApprove, true, []string{"[approve]"}},
		{"left arrow wraps to reject", "\x1b[D\r", 0, ArtifactListReject, true, nil},
		{"a docs row has open only", "\x1b[B\x1b[C\r", 1, ArtifactOpen, true, []string{`notes\x1b[31m.md  [open]`}},
		{"the media group expands", "\x1b[B\x1b[B\r\x1b[B\x1b[B\r", 3, ArtifactOpen, true, []string{"Media · 2 items (enter to collapse)", "shot-2.png  [open]"}},
		{"p previews the row", "p\x1b[B\x1b", 0, 0, false, []string{"Heading notes", "body text"}},
		{"esc dismisses", "\x1b", 0, 0, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			ed := NewEditor(EditorOptions{In: strings.NewReader(tc.input), Out: &out, Styles: NewStyles(true), Terminal: screenTTY{cols: 100, rows: 40}})
			p := NewPrompter(PrompterOptions{Editor: ed, Out: &out, Styles: NewStyles(true)})
			idx, act, ok, err := p.ArtifactList(context.Background(), ArtifactListOptions{Rows: rows, Preview: preview})
			if err != nil || ok != tc.wantOK || (ok && (idx != tc.wantIdx || act != tc.wantAct)) {
				t.Fatalf("ArtifactList = %d, %d, %v, %v", idx, act, ok, err)
			}
			printed := out.String()
			if strings.Contains(printed, "\x1b[31m") {
				t.Fatal("a raw escape from a name reached the terminal")
			}
			for _, want := range tc.screen {
				if !strings.Contains(printed, want) {
					t.Errorf("list lacks %q:\n%s", want, printed)
				}
			}
		})
	}
}

// What the user approves is what kode reads: commands with stars and
// underscores must not turn into Markdown.
func TestFrontmatterIsShownAsItIs(t *testing.T) {
	t.Parallel()
	doc := "--- \ngoal: shop\ncommand: go vet *_test.go && ls __init__.py [a](b)\n\ntext: `x` ```\n---\n\n# Shop\n*so*\n"
	rows, rowUnit, units := layoutArtifact(NewStyles(false), doc, 100)
	for i, row := range rows {
		rows[i] = promptSGR.ReplaceAllString(row, "")
	}
	want := []string{"---", "goal: shop", "command: go vet *_test.go && ls __init__.py [a](b)", "", "text: `x` ```", "---"}
	for i, line := range want {
		if got := strings.TrimSpace(rows[i]); got != line || units[rowUnit[i]].start != i+1 {
			t.Errorf("row %d is %q from line %d, want %q", i, got, units[rowUnit[i]].start, line)
		}
	}
	if last := strings.TrimSpace(rows[len(rows)-1]); last != "so" {
		t.Errorf("the rest is no Markdown: %q", last)
	}
	for _, plain := range []string{"---\n\n*so*\n", "---", ""} {
		if _, _, units := layoutArtifact(NewStyles(false), plain, 100); len(units) != len(strings.Split(strings.TrimSuffix(plain, "\n"), "\n")) {
			t.Errorf("%q has %d units", plain, len(units))
		}
	}
}
