package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// stubArtifact is a fakeArtifact whose operations a test can make fail, or
// hold open.
type stubArtifact struct {
	*fakeArtifact
	infoErr    error
	contentErr error
	addErr     error
	resolveErr error
	onAdd      func()
}

func (s *stubArtifact) Info() (ArtifactInfo, error) {
	if s.infoErr != nil {
		return ArtifactInfo{}, s.infoErr
	}
	return s.fakeArtifact.Info()
}

func (s *stubArtifact) Content(rev int) (string, error) {
	if s.contentErr != nil {
		return "", s.contentErr
	}
	return s.fakeArtifact.Content(rev)
}

func (s *stubArtifact) AddComment(c ArtifactComment) error {
	if s.onAdd != nil {
		s.onAdd()
	}
	if s.addErr != nil {
		return s.addErr
	}
	return s.fakeArtifact.AddComment(c)
}

func (s *stubArtifact) ResolveComment(id string, resolved bool) error {
	if s.resolveErr != nil {
		return s.resolveErr
	}
	return s.fakeArtifact.ResolveComment(id, resolved)
}

func newViewFrom(t *testing.T, src ArtifactSource, review bool, cols, rows int) *artifactView {
	t.Helper()
	v, err := newArtifactView(NewStyles(true), src, review)
	if err != nil {
		t.Fatal(err)
	}
	v.resize(cols, rows)
	return v
}

// rendered is what the viewer paints, as plain rows.
func rendered(v *artifactView) string {
	rows := v.render()
	for i, r := range rows {
		rows[i] = promptSGR.ReplaceAllString(r, "")
	}
	return strings.Join(rows, "\n")
}

// numbered makes a document of n lines, "line 1" to "line n".
func numbered(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

// TestArtifactViewCodeBlockIsOneUnitWhenItWrapsAndItsSelectionIsDroppedOnResize:
// a code block that renders one row per line is a unit per line, so a comment
// names a single source line; when the width makes a line wrap the whole block
// is one unit, and a selection reaching into lines it no longer has is dropped.
func TestArtifactViewCodeBlockIsOneUnitWhenItWrapsAndItsSelectionIsDroppedOnResize(t *testing.T) {
	t.Parallel()
	doc := "intro\n```\n" + strings.Repeat("a", 78) + "\nb\nc\n```\nafter\n"
	v := newTestView(t, newFakeArtifact("doc", doc), false, 91, 20) // 80 columns of text
	if len(v.units) != 5 || v.units[2].start != 4 || v.units[2].end != 4 {
		t.Fatalf("wide units = %+v, want one per code line", v.units)
	}
	// Select from the last line up over two code lines.
	_, _ = keys(v, text("G"), text("K"))
	if s, e := v.selectedLines(); s != 5 || e != 7 {
		t.Fatalf("selection = %d-%d, want 5-7", s, e)
	}
	v.resize(30, 20) // the long line wraps: lines 2-6 become one unit
	if len(v.units) != 3 || v.units[1].start != 2 || v.units[1].end != 6 {
		t.Fatalf("narrow units = %+v, want the block as lines 2-6", v.units)
	}
	if v.anchor != -1 {
		t.Fatalf("selection kept an anchor at unit %d of %d", v.anchor, len(v.units))
	}
	if s, e := v.selectedLines(); s != 7 || e != 7 {
		t.Fatalf("after resize the selection is %d-%d, want just line 7", s, e)
	}
	if plain := rendered(v); !strings.Contains(plain, "› ") || strings.Contains(plain, "▌") {
		t.Fatalf("the dropped range is still drawn as selected:\n%s", plain)
	}
}

// TestArtifactViewCursorSkipsBlankLinesAtTheEdges: G and a click in the blank
// lines after the text stop on the last line of text, and a document of only
// blank lines leaves the cursor on the last one without failing.
func TestArtifactViewCursorSkipsBlankLinesAtTheEdges(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("doc", "one\ntwo\n\n\n"), false, 80, 20)
	_, _ = keys(v, text("G"))
	if v.units[v.cursor].start != 2 {
		t.Fatalf("G went to line %d, want 2", v.units[v.cursor].start)
	}
	// j at the last line of text stays; k at the first line stays.
	_, _ = keys(v, text("j"))
	if v.units[v.cursor].start != 2 {
		t.Fatalf("j past the end went to line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, text("g"), text("k"))
	if v.units[v.cursor].start != 1 {
		t.Fatalf("k above the top went to line %d", v.units[v.cursor].start)
	}
	// A click on the empty rows below the text goes to the line above them.
	y := 3
	for _, u := range v.units {
		if u.start == 4 {
			y = u.row0 - v.top + 3
		}
	}
	_, _ = v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{press: true, x: 6, y: y}})
	_, _ = v.handle(inputEvent{kind: keyMouse, mouse: mouseEvent{release: true, x: 6, y: y}})
	if v.units[v.cursor].start != 2 || v.anchor != -1 {
		t.Fatalf("click on the empty rows left the cursor at line %d, anchor %d", v.units[v.cursor].start, v.anchor)
	}

	blank := newTestView(t, newFakeArtifact("doc", "\n\n\n"), false, 80, 20)
	_, _ = keys(blank, text("G"), text("j"), text("k"))
	if blank.cursor != len(blank.units)-1 {
		t.Fatalf("blank document cursor = %d of %d", blank.cursor, len(blank.units))
	}
	if plain := rendered(blank); !strings.Contains(plain, "line 3 of 3") {
		t.Fatalf("blank document title:\n%s", plain)
	}
}

// TestArtifactViewMovesWithArrowShiftPageHomeEndAndSpace: the line cursor
// moves with every key the hints name, and J/K/shift extend the selection.
func TestArtifactViewMovesWithArrowsShiftPageHomeEndAndSpace(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("doc", numbered(60)), false, 80, 20) // 16 body rows
	at := func(want int) {
		t.Helper()
		if got := v.units[v.cursor].start; got != want {
			t.Fatalf("cursor at line %d, want %d", got, want)
		}
	}
	_, _ = keys(v, key(keyDown), key(keyDown), key(keyUp))
	at(2)
	_, _ = keys(v, key(keyEnd))
	at(60)
	_, _ = keys(v, key(keyPageUp))
	at(44)
	if v.top == 0 {
		t.Fatal("pgup did not scroll")
	}
	_, _ = keys(v, key(keyPageDown))
	at(60)
	_, _ = keys(v, key(keyHome))
	at(1)
	_, _ = keys(v, text(" "))
	at(17)
	_, _ = keys(v, text("g"), text("j"), text("j"), text("j"), text("j"), text("j"))
	at(6)
	_, _ = keys(v, key(keyShiftDown))
	if s, e := v.selectedLines(); s != 6 || e != 7 {
		t.Fatalf("shift+down selected %d-%d, want 6-7", s, e)
	}
	_, _ = keys(v, text("K"))
	if s, e := v.selectedLines(); s != 6 || e != 6 {
		t.Fatalf("K back to the anchor selected %d-%d, want 6-6", s, e)
	}
	_, _ = keys(v, key(keyShiftUp))
	if s, e := v.selectedLines(); s != 5 || e != 6 {
		t.Fatalf("shift+up selected %d-%d, want 5-6", s, e)
	}
}

// TestArtifactViewMouseIgnoresOutsideBodyAndScrollsWhenDraggedPastEdges: a
// press on the title, the rule or below the body does nothing, and a drag past
// either edge scrolls and keeps selecting.
func TestArtifactViewMouseIgnoresOutsideBodyAndScrollsWhenDraggedPastEdges(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("doc", numbered(80)), false, 80, 20)
	mouse := func(m mouseEvent) { _, _ = v.handle(inputEvent{kind: keyMouse, mouse: m}) }
	for _, y := range []int{1, 2, 2 + v.bodyHeight() + 1} {
		mouse(mouseEvent{press: true, x: 6, y: y})
		mouse(mouseEvent{release: true, x: 6, y: y})
		if v.cursor != 0 || v.anchor != -1 || v.dragging {
			t.Fatalf("press at row %d moved the cursor to unit %d (anchor %d, dragging %v)", y, v.cursor, v.anchor, v.dragging)
		}
	}
	mouse(mouseEvent{wheel: 1})
	mouse(mouseEvent{wheel: 1})
	if v.top != 2*artifactWheelRows {
		t.Fatalf("wheel scrolled to %d, want %d", v.top, 2*artifactWheelRows)
	}
	start := 9 - v.top + 3 // the row of line 10
	mouse(mouseEvent{press: true, x: 6, y: start})
	if v.units[v.cursor].start != 10 || v.anchor != v.cursor || !v.dragging {
		t.Fatalf("press on line 10: cursor line %d anchor %d dragging %v", v.units[v.cursor].start, v.anchor, v.dragging)
	}
	// Dragged onto the title row: the document scrolls up one row.
	top := v.top
	mouse(mouseEvent{drag: true, x: 6, y: 1})
	if v.top != top-1 || v.units[v.cursor].start != 6 {
		t.Fatalf("drag above the body: top %d, cursor line %d", v.top, v.units[v.cursor].start)
	}
	// Dragged below the body: it scrolls down one row.
	top = v.top
	mouse(mouseEvent{drag: true, x: 6, y: 3 + v.bodyHeight()})
	if v.top != top+1 || v.units[v.cursor].start != 22 {
		t.Fatalf("drag below the body: top %d, cursor line %d", v.top, v.units[v.cursor].start)
	}
	mouse(mouseEvent{release: true, x: 6, y: 3 + v.bodyHeight()})
	if v.dragging {
		t.Fatal("release did not end the drag")
	}
	if s, e := v.selectedLines(); s != 10 || e != 22 {
		t.Fatalf("drag selected %d-%d, want 10-22", s, e)
	}
}

// TestArtifactViewCommentInputEditsSanitizesAndRefuses: the note being typed
// edits with backspace, refuses empty notes, cleans a paste, caps its size and
// keeps what could not be saved for another try.
func TestArtifactViewCommentInputEditsSanitizesAndRefuses(t *testing.T) {
	t.Parallel()
	stub := &stubArtifact{fakeArtifact: newFakeArtifact("doc", "one\ntwo\nthree\n")}
	v := newViewFrom(t, stub, false, 80, 20)
	_, _ = keys(v, text("c"))
	_, _ = keys(v, key(keyBackspace)) // on an empty note: nothing to delete
	_, _ = keys(v, text("abc"), key(keyBackspace))
	if got := strings.Join(v.input, ""); got != "ab" {
		t.Fatalf("after backspace the input is %q", got)
	}
	if plain := rendered(v); !strings.Contains(plain, "Comment on line 1") || !strings.Contains(plain, "ab") {
		t.Fatalf("comment panel:\n%s", plain)
	}
	_, _ = keys(v, key(keyEnter))
	if got := stub.snapshot(); len(got) != 1 || got[0].Body != "ab" || got[0].LineStart != 1 || got[0].LineEnd != 1 {
		t.Fatalf("comments = %+v", got)
	}
	if v.notice != "comment saved" || v.panel != panelNone {
		t.Fatalf("after saving: notice %q panel %v", v.notice, v.panel)
	}
	// An empty or blank note is not saved and the input stays open.
	_, _ = keys(v, text("c"), key(keyEnter))
	if !strings.Contains(v.notice, "the comment is empty") || v.panel != panelComment {
		t.Fatalf("empty note: notice %q panel %v", v.notice, v.panel)
	}
	_, _ = keys(v, text("   "), key(keyEnter))
	if !strings.Contains(v.notice, "the comment is empty") || len(stub.snapshot()) != 1 {
		t.Fatalf("blank note: notice %q comments %+v", v.notice, stub.snapshot())
	}
	_, _ = keys(v, key(keyEscape))
	if v.panel != panelNone {
		t.Fatal("esc did not close the note")
	}
	// A paste is cleaned: line breaks kept, a tab becomes a space, control
	// characters are dropped.
	_, _ = keys(v, text("c"), inputEvent{kind: keyPaste, text: "one\r\ntwo\tthree\x01\x1b"})
	_, _ = keys(v, key(keyEnter))
	if got := stub.snapshot(); len(got) != 2 || got[1].Body != "one\ntwo three" {
		t.Fatalf("pasted comment = %+v", got)
	}
	// Exactly the limit fits; one byte more is refused and leaves the note as it was.
	_, _ = keys(v, text("c"))
	_, _ = keys(v, inputEvent{kind: keyPaste, text: strings.Repeat("x", maxArtifactInputBytes)})
	if v.notice != "" || len(v.input) != maxArtifactInputBytes {
		t.Fatalf("at the limit: notice %q input %d", v.notice, len(v.input))
	}
	_, _ = keys(v, inputEvent{kind: keyPaste, text: "y"})
	if !strings.Contains(v.notice, "4 KiB") || len(v.input) != maxArtifactInputBytes {
		t.Fatalf("past the limit: notice %q input %d", v.notice, len(v.input))
	}
	_, _ = keys(v, key(keyEscape))
	// A note the store refuses is reported and stays in the input to try again.
	stub.addErr = errors.New("disk full")
	_, _ = keys(v, text("c"), text("keep this"), key(keyEnter))
	if !strings.Contains(v.notice, "comment not saved: disk full") || v.panel != panelComment ||
		strings.Join(v.input, "") != "keep this" {
		t.Fatalf("refused note: notice %q panel %v input %q", v.notice, v.panel, strings.Join(v.input, ""))
	}
	if len(stub.snapshot()) != 2 {
		t.Fatalf("the refused note was stored: %+v", stub.snapshot())
	}
	stub.addErr = nil
	_, _ = keys(v, key(keyEnter))
	if got := stub.snapshot(); len(got) != 3 || got[2].Body != "keep this" || v.notice != "comment saved" {
		t.Fatalf("retried note: notice %q comments %+v", v.notice, got)
	}
}

// TestArtifactViewThreadShowsStatesAndHandlesNavigationAndErrors: Enter on a
// line without comments says how to add one; a thread lists each comment with
// its lines, state and author; the cursor moves through them, q and esc close
// the thread, e opens the edit headed as one, a thread that vanished closes,
// and an error in the store is reported without losing what one did.
func TestArtifactViewThreadShowsStatesAndHandlesNavigationAndErrors(t *testing.T) {
	t.Parallel()
	stub := &stubArtifact{fakeArtifact: newFakeArtifact("doc", samplePlan)}
	stub.comments = []ArtifactComment{
		{ID: "a", Revision: 1, LineStart: 3, LineEnd: 5, Body: "spans lines", Author: "user", Delivered: true},
		{ID: "b", Revision: 1, LineStart: 3, LineEnd: 3, Body: "resolved one", Author: "user", Resolved: true},
		{ID: "c", Revision: 1, LineStart: 3, LineEnd: 3, Body: "open one", Author: "agent"},
	}
	v := newViewFrom(t, stub, false, 100, 30)
	_, _ = keys(v, key(keyEnter))
	if v.panel != panelNone || !strings.Contains(v.notice, "no comments on this line: c adds one") {
		t.Fatalf("enter without comments: panel %v notice %q", v.panel, v.notice)
	}
	_, _ = keys(v, text("]"))
	if v.units[v.cursor].start != 3 {
		t.Fatalf("] went to line %d", v.units[v.cursor].start)
	}
	_, _ = keys(v, key(keyEnter))
	plain := rendered(v)
	for _, want := range []string{
		"Thread · 3 comments",
		"[3-5] user · sent · spans lines",
		"[3] user · resolved · resolved one",
		"[3] agent · open · open one",
		"› [3-5] user · sent · spans lines",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("thread lacks %q:\n%s", want, plain)
		}
	}
	// down, down, down wraps around; up steps back; tab moves down.
	_, _ = keys(v, key(keyDown))
	if !strings.Contains(rendered(v), "› [3] user · resolved · resolved one") {
		t.Fatalf("down did not pick the second comment:\n%s", rendered(v))
	}
	_, _ = keys(v, key(keyDown))
	if !strings.Contains(rendered(v), "› [3] agent · open · open one") {
		t.Fatalf("second down did not pick the third comment:\n%s", rendered(v))
	}
	_, _ = keys(v, key(keyDown))
	if v.pick != 0 {
		t.Fatalf("down at the last comment picked %d, want 0", v.pick)
	}
	_, _ = keys(v, key(keyUp))
	if v.pick != 2 {
		t.Fatalf("up from the first comment picked %d, want 2", v.pick)
	}
	_, _ = keys(v, key(keyTab))
	if v.pick != 0 {
		t.Fatalf("tab from the last comment picked %d, want 0", v.pick)
	}
	// q and esc both close the thread.
	_, _ = keys(v, text("q"))
	if v.panel != panelNone {
		t.Fatal("q did not close the thread")
	}
	_, _ = keys(v, key(keyEnter))
	if v.panel != panelThread {
		t.Fatal("enter did not reopen the thread")
	}
	_, _ = keys(v, key(keyEscape))
	if v.panel != panelNone {
		t.Fatal("esc did not close the thread")
	}
	// e opens the picked comment for editing, headed as an edit.
	_, _ = keys(v, key(keyEnter), text("e"))
	if v.panel != panelComment || v.editID != "a" {
		t.Fatalf("edit: panel %v editID %q", v.panel, v.editID)
	}
	if plain := rendered(v); !strings.Contains(plain, "Edit comment") {
		t.Fatalf("edit panel:\n%s", plain)
	}
	_, _ = keys(v, key(keyEscape))
	// A thread whose comments vanished from the store closes on the next key.
	_, _ = keys(v, key(keyEnter))
	stub.comments = nil
	_, _ = keys(v, key(keyUp))
	if v.panel != panelNone {
		t.Fatalf("a vanished thread stayed open")
	}
	// An error while resolving is reported and changes nothing; a resolve that
	// worked is kept even when the comments cannot be read again.
	stub.comments = []ArtifactComment{{ID: "c", Revision: 1, LineStart: 3, LineEnd: 3, Body: "open one", Author: "user"}}
	v = newViewFrom(t, stub, false, 100, 30)
	_, _ = keys(v, text("]"), key(keyEnter))
	stub.resolveErr = errors.New("locked by another process")
	_, _ = keys(v, text("r"))
	if !strings.Contains(v.notice, "locked by another process") || stub.snapshot()[0].Resolved {
		t.Fatalf("refused resolve: notice %q comments %+v", v.notice, stub.snapshot())
	}
	stub.resolveErr = nil
	stub.broken = errors.New("disk error")
	_, _ = keys(v, text("r"))
	if !strings.Contains(v.notice, "disk error") {
		t.Fatalf("reload after resolving: notice %q", v.notice)
	}
	if !stub.snapshot()[0].Resolved {
		t.Fatal("the resolve was lost when the reload failed")
	}
}

// TestArtifactViewClosesAThreadLeftOnAnotherLineAfterAResize: a comment inside
// a code block that wraps into one unit leaves the thread over a line it is
// not about; the next key closes the thread instead of keeping it on that line.
func TestArtifactViewClosesAThreadLeftOnAnotherLineAfterAResize(t *testing.T) {
	t.Parallel()
	doc := "intro\n```\n" + strings.Repeat("a", 78) + "\nb\nc\n```\nafter\n"
	stub := &stubArtifact{fakeArtifact: newFakeArtifact("doc", doc)}
	stub.comments = []ArtifactComment{{ID: "a", Revision: 1, LineStart: 4, LineEnd: 4, Body: "tighten this", Author: "user"}}
	v := newViewFrom(t, stub, false, 91, 20)
	_, _ = keys(v, text("]"))
	if v.units[v.cursor].start != 4 {
		t.Fatalf("] went to line %d, want 4", v.units[v.cursor].start)
	}
	_, _ = keys(v, key(keyEnter))
	if v.panel != panelThread {
		t.Fatal("enter did not open the thread")
	}
	v.resize(30, 20) // the block is one unit and the cursor is on line 7
	if v.panel != panelThread || v.units[v.cursor].start != 7 {
		t.Fatalf("after resize: panel %v cursor line %d", v.panel, v.units[v.cursor].start)
	}
	_, _ = keys(v, key(keyUp))
	if v.panel != panelNone {
		t.Fatal("a thread with no comment on the cursor's line stayed open")
	}
}

// TestArtifactViewApprovePanelMovesThroughModesAndClosesOnEsc: the approve
// panel wraps with up, esc leaves it without a decision, and a and tab still
// pick a mode.
func TestArtifactViewApprovePanelMovesThroughModesAndClosesOnEsc(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("plan", samplePlan), false, 100, 30)
	_, _ = keys(v, text("a"))
	if v.panel != panelApprove || v.pick != 0 {
		t.Fatalf("a opened panel %v on %d", v.panel, v.pick)
	}
	_, _ = keys(v, key(keyUp)) // wraps to the last choice
	if v.pick != 2 || !strings.Contains(rendered(v), "> 3. Yes, approve each edit") {
		t.Fatalf("up did not wrap to the last choice: pick %d\n%s", v.pick, rendered(v))
	}
	_, _ = keys(v, key(keyEscape))
	if v.panel != panelNone {
		t.Fatal("esc did not close the approve panel")
	}
	if done, err := keys(v, text("a"), key(keyTab), key(keyEnter)); err != nil || !done ||
		v.decision != (ArtifactDecision{Action: ArtifactApprove, Mode: "auto"}) {
		t.Fatalf("a tab enter = %+v, done %v, err %v", v.decision, done, err)
	}
}

// TestArtifactViewRejectPanelSaysTheReasonGoesToKode: the reject note is headed
// with what it is and what happens to it, and enter sends it as the reason.
func TestArtifactViewRejectPanelSaysTheReasonGoesToKode(t *testing.T) {
	t.Parallel()
	v := newTestView(t, newFakeArtifact("plan", samplePlan), false, 100, 30)
	_, _ = keys(v, text("r"))
	if plain := rendered(v); !strings.Contains(plain, "Reject this plan · why? (sent to kode)") {
		t.Fatalf("reject panel:\n%s", plain)
	}
	done, err := keys(v, text("use a cache"), key(keyEnter))
	if err != nil || !done || v.decision != (ArtifactDecision{Action: ArtifactReject, Reason: "use a cache"}) {
		t.Fatalf("reject = %+v, done %v, err %v", v.decision, done, err)
	}
}

// TestArtifactViewRevisionsPanelKeysAndUnreadableRevision: the revision list
// keeps its cursor inside the list, esc leaves it, enter shows the picked
// revision, and a revision that cannot be read is reported while the one shown
// stays.
func TestArtifactViewRevisionsPanelKeysAndUnreadableRevision(t *testing.T) {
	t.Parallel()
	stub := &stubArtifact{fakeArtifact: newFakeArtifact("doc", "first\n", "second\n", "third\n")}
	v := newViewFrom(t, stub, false, 100, 30)
	_, _ = keys(v, text("v"))
	if v.panel != panelRevisions || v.pick != 0 {
		t.Fatalf("v opened panel %v on %d", v.panel, v.pick)
	}
	_, _ = keys(v, key(keyUp)) // up at the top stays at the top
	if v.pick != 0 {
		t.Fatalf("up at the top picked %d", v.pick)
	}
	_, _ = keys(v, key(keyDown))
	if v.pick != 1 {
		t.Fatalf("down picked %d, want 1", v.pick)
	}
	_, _ = keys(v, key(keyUp))
	if v.pick != 0 {
		t.Fatalf("up back picked %d, want 0", v.pick)
	}
	_, _ = keys(v, key(keyEscape))
	if v.panel != panelNone || v.rev != 3 {
		t.Fatalf("esc left panel %v on revision %d", v.panel, v.rev)
	}
	// Two rows down picks the first revision; enter shows it.
	_, _ = keys(v, text("v"), key(keyDown), key(keyDown), key(keyEnter))
	if v.panel != panelNone || v.rev != 1 || !strings.Contains(v.notice, "showing revision 1 of 3") ||
		!strings.Contains(rendered(v), "first") {
		t.Fatalf("revision 1: panel %v rev %d notice %q\n%s", v.panel, v.rev, v.notice, rendered(v))
	}
	// A revision that cannot be read is reported; the one shown stays.
	stub.contentErr = errors.New("revision 2 is missing")
	_, _ = keys(v, text("v"), key(keyDown), key(keyEnter))
	if !strings.Contains(v.notice, "revision 2 is missing") || v.rev != 1 || v.panel != panelRevisions {
		t.Fatalf("unreadable revision: panel %v rev %d notice %q", v.panel, v.rev, v.notice)
	}
	stub.contentErr = nil
	_, _ = keys(v, key(keyEnter))
	if v.rev != 2 || !strings.Contains(rendered(v), "second") {
		t.Fatalf("retrying the revision: rev %d\n%s", v.rev, rendered(v))
	}
}

// TestArtifactViewShowsStatusAndCrowdedCommentMarkers: the title words
// "changes_requested" as "changes requested", and ten open comments on a line
// make its marker "[+]" and count as ten in the action bar.
func TestArtifactViewShowsStatusAndCrowdedCommentMarkers(t *testing.T) {
	t.Parallel()
	src := newFakeArtifact("plan", samplePlan)
	src.info.Status = "changes_requested"
	for i := range 10 {
		src.comments = append(src.comments, ArtifactComment{ID: fmt.Sprintf("c%d", i), Revision: 1, LineStart: 5, LineEnd: 5, Body: fmt.Sprintf("note %d", i), Author: "user"})
	}
	src.comments = append(src.comments, ArtifactComment{ID: "sent", Revision: 1, LineStart: 5, LineEnd: 5, Body: "already sent", Author: "user", Delivered: true})
	v := newTestView(t, src, false, 100, 30)
	plain := rendered(v)
	for _, want := range []string{"changes requested", "[+]", "request changes (10 comments)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("view lacks %q:\n%s", want, plain)
		}
	}
}

// TestArtifactViewShowsWideLineNumbersAsDots: a line number past 9999 does not
// shift the gutter.
func TestArtifactViewShowsWideLineNumbersAsDots(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := 1; i <= 10001; i++ {
		fmt.Fprintf(&b, "+line %d\n", i)
	}
	v := newTestView(t, newFakeArtifact(ArtifactDiff, b.String()), false, 80, 20)
	_, _ = keys(v, text("G"))
	plain := rendered(v)
	if !strings.Contains(plain, "···· +line 10001") {
		t.Fatalf("last line #{10001} not drawn with dots:\n%s", plain)
	}
}

// viewResult is what ViewArtifact returned, from its goroutine.
type viewResult struct {
	dec ArtifactDecision
	err error
}

// startView runs ViewArtifact on its own goroutine, as a caller waiting for a
// prompt does.
func startView(t *testing.T, p *Prompter, ctx context.Context, src ArtifactSource, review bool) <-chan viewResult {
	t.Helper()
	done := make(chan viewResult, 1)
	go func() {
		dec, err := p.ViewArtifact(ctx, src, review)
		done <- viewResult{dec, err}
	}()
	return done
}

// waitView waits up to 30 seconds for ViewArtifact to return.
func waitView(t *testing.T, done <-chan viewResult) viewResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(30 * time.Second):
		t.Fatal("the viewer did not return")
		return viewResult{}
	}
}

// waitFrame waits up to 30 seconds until the screen shows what ok accepts.
func waitFrame(t *testing.T, r *fullscreenRig, what string, ok func(rows []string) bool) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rows := frame(r.scr, r.buf)
		if ok(rows) {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; screen:\n%s", what, strings.Join(rows, "\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// newFullscreenRigOn is newFullscreenRig over an input the test ends or breaks
// itself.
func newFullscreenRigOn(t *testing.T, in io.Reader, cols, rows int) *fullscreenRig {
	t.Helper()
	buf := &syncBuf{}
	tty := newResizableTTY(cols, rows)
	scr := NewScreen(buf, tty, NewStyles(true))
	ed := NewEditor(EditorOptions{In: in, Out: scr, Styles: NewStyles(true), Terminal: tty, Screen: scr})
	ctx, cancel := context.WithCancel(context.Background())
	if err := ed.SetFullscreen(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = ed.SetFullscreen(ctx, false)
	})
	return &fullscreenRig{ed: ed, p: NewPrompter(PrompterOptions{Editor: ed, Out: scr, Styles: NewStyles(true)}), scr: scr, buf: buf, tty: tty, ctx: ctx}
}

// TestViewArtifactFullscreenReportsASourceThatCannotBeRead: a source whose
// info or revision cannot be read fails the call and leaves the conversation
// on screen.
func TestViewArtifactFullscreenReportsASourceThatCannotBeRead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		make func() *stubArtifact
		want string
	}{
		{"info fails", func() *stubArtifact {
			s := &stubArtifact{fakeArtifact: newFakeArtifact("plan", samplePlan)}
			s.infoErr = errors.New("artifact is gone")
			return s
		}, "artifact is gone"},
		{"revision fails", func() *stubArtifact {
			s := &stubArtifact{fakeArtifact: newFakeArtifact("doc", samplePlan)}
			s.contentErr = errors.New("revision 1 unreadable")
			return s
		}, "revision 1 unreadable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 90, 30)
			_, _ = r.scr.Write([]byte("conversation so far\r\n"))
			res := waitView(t, startView(t, r.p, r.ctx, tc.make(), false))
			if res.err == nil || !strings.Contains(res.err.Error(), tc.want) || res.dec != (ArtifactDecision{}) {
				t.Fatalf("ViewArtifact = %+v, want error with %q", res, tc.want)
			}
			rows := waitFrame(t, r, "the conversation", shows("conversation so far"))
			if plain := strings.Join(rows, "\n"); strings.Contains(plain, "Artifact ·") {
				t.Fatalf("a viewer was left on screen:\n%s", plain)
			}
		})
	}
}

// TestViewArtifactFullscreenStopsWhenTheInputEndsOrFails: end of input closes
// a reading viewer quietly and interrupts a review; an input error is returned;
// a cancelled context stops the viewer before it takes the screen.
func TestViewArtifactFullscreenStopsWhenTheInputEndsOrFails(t *testing.T) {
	t.Parallel()
	t.Run("end of input while reading", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		r := newFullscreenRigOn(t, pr, 90, 30)
		_, _ = r.scr.Write([]byte("conversation so far\r\n"))
		done := startView(t, r.p, r.ctx, newFakeArtifact("doc", samplePlan), false)
		waitFrame(t, r, "the viewer", shows("Artifact · cache-plan.md"))
		_ = pw.Close()
		if res := waitView(t, done); res.err != nil || res.dec != (ArtifactDecision{}) {
			t.Fatalf("ViewArtifact = %+v, want nothing and no error", res)
		}
		waitFrame(t, r, "the conversation", shows("conversation so far"))
	})
	t.Run("end of input during a review", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		r := newFullscreenRigOn(t, pr, 90, 30)
		done := startView(t, r.p, r.ctx, newFakeArtifact("plan", samplePlan), true)
		waitFrame(t, r, "the viewer", shows("waiting for your decision"))
		_ = pw.Close()
		if res := waitView(t, done); !errors.Is(res.err, ErrInputInterrupted) {
			t.Fatalf("ViewArtifact = %+v, want ErrInputInterrupted", res)
		}
	})
	t.Run("input fails", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		r := newFullscreenRigOn(t, pr, 90, 30)
		done := startView(t, r.p, r.ctx, newFakeArtifact("doc", samplePlan), false)
		waitFrame(t, r, "the viewer", shows("Artifact · cache-plan.md"))
		_ = pw.CloseWithError(errors.New("terminal went away"))
		if res := waitView(t, done); res.err == nil || !strings.Contains(res.err.Error(), "terminal went away") {
			t.Fatalf("ViewArtifact = %+v, want the input error", res)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		t.Parallel()
		r := newFullscreenRig(t, 90, 30)
		_, _ = r.scr.Write([]byte("conversation so far\r\n"))
		ctx, cancel := context.WithCancel(r.ctx)
		cancel()
		res := waitView(t, startView(t, r.p, ctx, newFakeArtifact("doc", samplePlan), false))
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("ViewArtifact = %+v, want context.Canceled", res)
		}
		rows := waitFrame(t, r, "the conversation", shows("conversation so far"))
		if plain := strings.Join(rows, "\n"); strings.Contains(plain, "Artifact · cache-plan.md") {
			t.Fatalf("a viewer was left on screen:\n%s", plain)
		}
	})
}

// TestViewArtifactFullscreenDropsKeysTypedAfterItClosed: a key that was typed
// ahead of the closing q does not hang the close or reach the prompt.
func TestViewArtifactFullscreenDropsKeysTypedAfterItClosed(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 30)
	_, _ = r.scr.Write([]byte("conversation so far\r\n"))
	done := startView(t, r.p, r.ctx, newFakeArtifact("doc", samplePlan), false)
	waitFrame(t, r, "the viewer", shows("Artifact · cache-plan.md"))
	r.typeKeys(t, "q\r")
	if res := waitView(t, done); res.err != nil || res.dec != (ArtifactDecision{Action: ArtifactClosed}) {
		t.Fatalf("ViewArtifact = %+v", res)
	}
	rows := waitFrame(t, r, "the conversation", shows("conversation so far"))
	if plain := strings.Join(rows, "\n"); strings.Contains(plain, "Artifact · cache-plan.md") {
		t.Fatalf("the viewer is still on screen:\n%s", plain)
	}
}

// TestViewArtifactFullscreenRepaintsAfterResizesDuringASave: while the viewer
// waits for the store to take a comment, a second resize notice joins the one
// already waiting; the save finishes, the viewer shows the note and still
// closes.
func TestViewArtifactFullscreenRepaintsAfterResizesDuringASave(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 30)
	_, _ = r.scr.Write([]byte("conversation so far\r\n"))
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	stub := &stubArtifact{fakeArtifact: newFakeArtifact("plan", samplePlan)}
	stub.onAdd = func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	released := false
	unblock := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer unblock()
	done := startView(t, r.p, r.ctx, stub, false)
	waitFrame(t, r, "the viewer", shows("a approve"))
	r.typeKeys(t, "cneeds numbers\r")
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the viewer never tried to save the comment")
	}
	r.tty.resize(44, 30)
	r.scr.resized()
	r.scr.resized() // the pending notice has not been taken yet
	unblock()
	rows := waitFrame(t, r, "the saved comment", shows("comment saved"))
	if plain := strings.Join(rows, "\n"); !strings.Contains(plain, "Artifact · cache-plan.md") {
		t.Fatalf("the viewer went blank:\n%s", plain)
	}
	if got := stub.snapshot(); len(got) != 1 || got[0].Body != "needs numbers" {
		t.Fatalf("comments = %+v", got)
	}
	r.typeKeys(t, "q")
	if res := waitView(t, done); res.err != nil || res.dec != (ArtifactDecision{Action: ArtifactClosed}) {
		t.Fatalf("ViewArtifact = %+v", res)
	}
}
