package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// writeMedia saves a small PNG as a media artifact, the way artifact_write
// imports an image from the workspace.
func writeMedia(t *testing.T, u *artifactUI, name string, data []byte) artifact.Meta {
	t.Helper()
	m, err := u.store.ImportMedia(name, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// pngBytes is a real 2x2 PNG: an image the terminal can draw.
func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArtifactsCommandListsOneLineEachAndFindsByName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)

	if got, err := u.command(ctx, ""); err != nil || !strings.Contains(got, "no artifacts yet") {
		t.Fatalf("empty /artifacts = %q, %v", got, err)
	}

	if _, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\nbeta\n"); err != nil {
		t.Fatal(err)
	}
	// Without a terminal the list is one plain line per artifact and says how
	// to print one.
	list, err := u.command(ctx, "")
	if err != nil || list != "artifacts:\n  notes.md  doc · rev 1 · 2 lines · just now\n/artifacts <name> prints one" {
		t.Fatalf("plain list = %q, %v", list, err)
	}

	// An exact name, and a prefix that only one artifact starts with, both
	// print the document.
	for _, name := range []string{"notes.md", "NOTES"} {
		if got, err := u.command(ctx, name); err != nil || got != "alpha\nbeta\n" {
			t.Fatalf("/artifacts %q = %q, %v", name, got, err)
		}
	}

	if _, err := u.store.Write(artifact.KindDoc, "notes-two.md", "other\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.command(ctx, "notes"); err == nil || !strings.Contains(err.Error(), `2 artifacts start with "notes"; /artifacts lists them`) {
		t.Fatalf("ambiguous prefix error = %v", err)
	}
	if _, err := u.command(ctx, "nope"); err == nil || !strings.Contains(err.Error(), `no artifact named "nope" (/artifacts lists them)`) {
		t.Fatalf("missing artifact error = %v", err)
	}

	// A turn that was cancelled reads no artifacts, by name or as a list.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := u.command(cancelled, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled list error = %v", err)
	}
	if _, err := u.command(cancelled, "notes"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup error = %v", err)
	}

	// A document whose stored revision is gone cannot be printed.
	if err := os.Remove(filepath.Join(u.store.Dir(), mustArtifactID(t, u, "notes.md"), "revisions", "1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := u.command(ctx, "notes.md"); err == nil || !strings.Contains(err.Error(), "artifact not found") {
		t.Fatalf("missing revision error = %v", err)
	}
}

func TestArtifactsListShowsKindStatusCommentsAndAge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)

	// Each artifact is stamped at its own time and the list is read at three
	// hours past base, so every way the age of one is said shows up beside
	// the others.
	base := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	writeAt := func(at time.Time, write func() artifact.Meta) artifact.Meta {
		u.now = func() time.Time { return at }
		u.store.SetClock(u.now)
		return write()
	}
	ledger := writeAt(base.Add(-48*time.Hour), func() artifact.Meta {
		m, err := u.store.Write(artifact.KindDoc, "ledger.md", "one line\n")
		if err != nil {
			t.Fatal(err)
		}
		return m
	})
	writeAt(base, func() artifact.Meta {
		m, err := u.store.Write(artifact.KindPlan, "plan.md", "1. a\n2. b\n")
		if err != nil {
			t.Fatal(err)
		}
		for i, body := range []string{"first", "second"} {
			if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: i + 1, LineEnd: i + 1, Body: body}); err != nil {
				t.Fatal(err)
			}
		}
		return m
	})
	writeAt(base.Add(2*time.Hour+50*time.Minute), func() artifact.Meta {
		m, err := u.store.Write(artifact.KindPlan, "second-plan.md", "only one\n")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 1, LineEnd: 1, Body: "the one"}); err != nil {
			t.Fatal(err)
		}
		return m
	})
	writeAt(base.Add(3*time.Hour-time.Second), func() artifact.Meta {
		return writeMedia(t, u, "shot.png", bytes.Repeat([]byte("x"), 3*1024))
	})

	u.now = func() time.Time { return base.Add(3 * time.Hour) }
	got, err := u.command(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	want := "artifacts:\n" +
		"  second-plan.md  plan · rev 1 · 1 lines · draft · 1 new comment · 10m ago\n" +
		"  plan.md  plan · rev 1 · 2 lines · draft · 2 new comments · 3h ago\n" +
		"  ledger.md  doc · rev 1 · 1 lines · " + ledger.UpdatedAt.Local().Format(time.DateOnly) + "\n" +
		"  shot.png  media · 3 KB · just now\n" +
		"/artifacts <name> prints one"
	if got != want {
		t.Fatalf("plain list =\n%s\nwant\n%s", got, want)
	}
}

// TestArtifactsListAtATerminalPreviewsAndEdits walks the list the way a person
// does: preview the document, expand the Media group, preview the image, then
// open the document in $EDITOR and see the list pick the new revision up.
func TestArtifactsListAtATerminalPreviewsAndEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	if _, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\nbeta\n"); err != nil {
		t.Fatal(err)
	}
	writeMedia(t, u, "shot.png", []byte("not an image"))
	u.runTerminal = func(_ context.Context, spec procgroup.Spec) (int, error) {
		path := spec.Args[len(spec.Args)-1]
		text, err := os.ReadFile(path)
		if err != nil {
			return 1, err
		}
		return 0, os.WriteFile(path, append(text, "gamma\n"...), 0o600)
	}

	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	var (
		note string
		err  error
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		note, err = u.command(ctx, "")
	}()

	feed.see(t, "› notes.md  [open]")
	feed.press(t, "p")
	feed.see(t, "alpha\r\n    beta")
	// Down to the Media group: its preview names the items behind enter.
	feed.press(t, "\x1b[B")
	feed.see(t, "enter shows the media items")
	feed.press(t, "\r")
	feed.see(t, "› Media · 1 item (enter to collapse)")
	feed.press(t, "\x1b[B")
	feed.see(t, "shot.png · media ·")
	// Back up to the document and open it in the editor.
	feed.press(t, "\x1b[A\x1b[A")
	feed.see(t, "› notes.md")
	feed.press(t, "\x07")
	feed.see(t, "saved your edit as revision 2 of notes.md")
	feed.press(t, "\x04")
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if note != "" {
		t.Fatalf("the editor's note also came back as a note: %q", note)
	}
	if text, _ := u.store.Content(mustArtifactID(t, u, "notes.md")); text != "alpha\nbeta\ngamma\n" {
		t.Fatalf("content after the edit = %q", text)
	}
	// The list shows the new revision, and the agent is told about the edit.
	if !strings.Contains(feed.out.String(), "rev 2") {
		t.Fatalf("the list never showed the new revision: %q", feed.out.String())
	}
	if msg := lastUserMessage(u.session); !strings.Contains(msg, `The user edited doc "notes.md" in their editor; it is now revision 2`) {
		t.Fatalf("the note to the agent = %q", msg)
	}
}

func mustArtifactID(t *testing.T, u *artifactUI, name string) string {
	t.Helper()
	m, err := u.store.Find(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// TestArtifactsListApprovesAndRejectsPlansAtATerminal checks the approve and
// reject actions, the mode an approval switches to, and that cancelling either
// dialog changes nothing.
func TestArtifactsListApprovesAndRejectsPlansAtATerminal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inst, u := newArtifactRig(t)
	if err := inst.Authorizer.SetMode(agent.ModePlan); err != nil {
		t.Fatal(err)
	}
	older, err := u.store.Write(artifact.KindPlan, "older.md", "1. old\n")
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	u.now = func() time.Time { return later }
	u.store.SetClock(u.now)
	newer, err := u.store.Write(artifact.KindPlan, "newer.md", "1. new\n")
	if err != nil {
		t.Fatal(err)
	}

	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	var (
		note string
		err2 error
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		note, err2 = u.command(ctx, "")
	}()

	// → picks approve, then the plan-mode dialog, which starts on the first
	// choice while the session is in plan mode. Esc cancels it.
	feed.see(t, "› newer.md  [open]  approve  reject")
	feed.press(t, "\x1b[C")
	feed.see(t, "[approve]")
	feed.press(t, "\r")
	feed.see(t, "Approve plan · newer.md")
	feed.press(t, "\x1b")
	feed.see(t, "› newer.md  [open]  approve  reject")
	if mode := inst.Authorizer.Mode(); mode != agent.ModePlan {
		t.Fatalf("cancelled approval left the mode at %s", mode)
	}

	// Approving with enter takes the first mode offered.
	feed.press(t, "\x1b[C")
	feed.press(t, "\r")
	feed.see(t, "Yes, auto-accept edits")
	feed.press(t, "\r")
	feed.see(t, "› newer.md")
	feed.see(t, "approved · just now")

	// Down to the older plan, whose rejection names its reason. Esc at the
	// reason leaves the plan as it was.
	feed.press(t, "\x1b[B")
	feed.see(t, "› older.md")
	feed.press(t, "\x1b[C\x1b[C")
	feed.see(t, "[reject]")
	feed.press(t, "\r")
	feed.see(t, "Why reject older.md? (sent to kode)")
	feed.press(t, "\x1b")
	feed.see(t, "› older.md  [open]  approve  reject")
	if got, _ := u.store.Get(older.ID); got.Status == artifact.StatusRejected {
		t.Fatal("a cancelled rejection was saved")
	}
	feed.press(t, "\x1b[C\x1b[C\r")
	feed.see(t, "Why reject older.md? (sent to kode)")
	feed.press(t, "not yet")
	feed.press(t, "\r")
	feed.see(t, "rejected · just now")
	feed.press(t, "\x04")
	<-done
	if err2 != nil {
		t.Fatal(err2)
	}
	if note != "✓ approved newer.md · mode accept edits (kode reads it with your next message)\n"+
		"✗ rejected older.md (kode reads it with your next message)" {
		t.Fatalf("notes = %q", note)
	}
	if inst.Authorizer.Mode() != agent.ModeAcceptEdits {
		t.Fatalf("mode after the approval = %s", inst.Authorizer.Mode())
	}
	if got, _ := u.store.Get(newer.ID); got.Status != artifact.StatusApproved {
		t.Fatalf("newer status = %s", got.Status)
	}
	if got, _ := u.store.Get(older.ID); got.Status != artifact.StatusRejected || got.Reason != "not yet" {
		t.Fatalf("older = %s, reason %q", got.Status, got.Reason)
	}
	if msg := lastUserMessage(u.session); !strings.Contains(msg, `rejected plan "older.md" (revision 1) in /artifacts. Reason: not yet`) {
		t.Fatalf("the last note to the agent = %q", msg)
	}
}

// TestArtifactsListOpensAnArtifactFromTheRow presses enter on a row: the
// document is printed and read, and closing its dialog records nothing.
func TestArtifactsListOpensAnArtifactFromTheRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	doc, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\nbeta\n")
	if err != nil {
		t.Fatal(err)
	}
	before := len(u.session.History())

	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	var (
		note string
		err2 error
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		note, err2 = u.command(ctx, "")
	}()
	feed.see(t, "› notes.md  [open]")
	feed.press(t, "\r")
	feed.see(t, "Artifact · notes.md · doc · revision 1 · draft")
	// A document's dialog offers a comment and then Done.
	feed.see(t, "1. Add a comment (by line number)")
	feed.press(t, "\x1b[B")
	feed.press(t, "\r")
	feed.see(t, "› notes.md  [open]")
	feed.press(t, "\x04")
	<-done
	if err2 != nil {
		t.Fatal(err2)
	}
	if note != "" {
		t.Fatalf("closing the viewer returned a note: %q", note)
	}
	if got, _ := u.store.Get(doc.ID); got.Status != artifact.StatusDraft {
		t.Fatalf("status after closing the viewer = %s", got.Status)
	}
	if len(u.session.History()) != before {
		t.Fatal("closing the viewer told the agent something")
	}
}

// TestArtifactsOpenMediaWhereverTheTerminalCanShowIt covers the three ways a
// media artifact is shown: the path alone without a terminal, the image drawn
// inline where the terminal draws images, and the system viewer after a yes.
func TestArtifactsOpenMediaWhereverTheTerminalCanShowIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	m := writeMedia(t, u, "shot.png", pngBytes(t))
	path, err := u.store.MediaPath(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	u.openFile = func(_ context.Context, p string) error {
		opened = append(opened, p)
		return nil
	}

	// Headless: nothing is drawn and nothing is asked; the path is printed.
	u.renderer = ui.NewRenderer(&bytes.Buffer{}, ui.NewStyles(true))
	if got, err := u.command(ctx, "shot.png"); err != nil || got != "media file: "+path {
		t.Fatalf("headless media = %q, %v", got, err)
	}

	// A terminal that draws images shows the image itself.
	var drawn bytes.Buffer
	r := ui.NewRenderer(&drawn, ui.NewStyles(true))
	r.SetLinks(ui.LinkOptions{Enabled: true, Images: ui.ImageKitty, ResolvePath: func(ref string) (string, bool) { return ref, true }})
	u.renderer = r
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	if got, err := u.command(ctx, "shot.png"); err != nil || got != "" {
		t.Fatalf("inline media = %q, %v", got, err)
	}
	if !strings.Contains(drawn.String(), "\x1b_G") || !strings.Contains(drawn.String(), "shot.png") {
		t.Fatalf("the image was not drawn: %q", drawn.String())
	}

	// A terminal that cannot: the user is asked, and no is no.
	u.renderer = ui.NewRenderer(&bytes.Buffer{}, ui.NewStyles(true))
	run := func(keys func(feed *keyFeed)) (string, error) {
		done := make(chan struct{})
		var got string
		var err error
		go func() {
			defer close(done)
			got, err = u.command(ctx, "shot.png")
		}()
		keys(feed)
		<-done
		return got, err
	}
	if got, err := run(func(f *keyFeed) {
		f.see(t, "Open shot.png in the system viewer?")
		f.press(t, "n")
	}); err != nil || got != "" {
		t.Fatalf("refused media = %q, %v", got, err)
	}
	if len(opened) != 0 {
		t.Fatalf("the viewer was started after a no: %v", opened)
	}
	got, err := run(func(f *keyFeed) {
		f.see(t, "Open shot.png in the system viewer?")
		f.press(t, "y")
	})
	if err != nil || got != "opened shot.png in the system viewer" {
		t.Fatalf("accepted media = %q, %v", got, err)
	}
	if len(opened) != 1 || opened[0] != path {
		t.Fatalf("the viewer was started with %v, want %s", opened, path)
	}
	// A viewer that cannot start is reported.
	u.openFile = func(context.Context, string) error { return errors.New("no viewer here") }
	if got, err := run(func(f *keyFeed) {
		f.see(t, "Open shot.png in the system viewer?")
		f.press(t, "y")
	}); err == nil || !strings.Contains(err.Error(), "no viewer here") || got != "" {
		t.Fatalf("failed viewer = %q, %v", got, err)
	}

	// An artifact whose meta.json is gone can no longer be found on disk.
	if err := os.Remove(filepath.Join(u.store.Dir(), m.ID, "meta.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := u.open(ctx, m); err == nil {
		t.Fatal("a media artifact without its meta.json was opened")
	}
	if _, err := u.edit(ctx, m); err == nil {
		t.Fatal("a media artifact without its meta.json was edited")
	}
}

// TestArtifactsPlanViewerAsksForChangesAndAppliesThem opens a plan from its
// name: the viewer prints it, the dialog offers the three modes and requesting
// changes with the comments, and the answer is recorded for the agent.
func TestArtifactsPlanViewerAsksForChangesAndAppliesThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindPlan, "plan.md", "1. do it\n2. check it\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 2, LineEnd: 2, Body: "how?"}); err != nil {
		t.Fatal(err)
	}
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	done := make(chan struct{})
	var note string
	var err2 error
	go func() {
		defer close(done)
		note, err2 = u.command(ctx, "plan.md")
	}()
	feed.see(t, "Artifact · plan.md · plan · revision 1 · draft")
	feed.see(t, "Approve this plan?")
	// The dialog offers the modes, a comment, and the open comments to send
	// back: four downs reach "Request changes (1 comment)".
	feed.see(t, "Request changes (1 comment)")
	for range 4 {
		feed.press(t, "\x1b[B")
	}
	feed.press(t, "\r")
	<-done
	if err2 != nil {
		t.Fatal(err2)
	}
	if note != "changes requested on plan.md" || *u.next != `Revise the plan "plan.md" as I asked and submit it again.` {
		t.Fatalf("note = %q, and %q is sent", note, *u.next)
	}
	if got, _ := u.store.Get(m.ID); got.Status != artifact.StatusChangesRequested {
		t.Fatalf("status = %s", got.Status)
	}
	if msg := lastUserMessage(u.session); !strings.Contains(msg, `requested changes to plan "plan.md" (revision 1): revise it with artifact_write and call plan_submit again`) {
		t.Fatalf("the note to the agent = %q", msg)
	}
}

// TestArtifactsEditorComesFromTheEnvironmentAndReportsFailures covers the
// editor the list runs: the one $VISUAL names, the copy it gets, and what the
// user is told when it cannot run or saves nothing usable.
func TestArtifactsEditorComesFromTheEnvironmentAndReportsFailures(t *testing.T) {
	ctx := context.Background()
	_, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindDoc, "notes.md", "first\n")
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// $VISUAL, with its arguments, is the editor; an editor that changes
	// nothing saves nothing.
	t.Setenv("VISUAL", self+" --wait")
	t.Setenv("EDITOR", self)
	var got procgroup.Spec
	u.runTerminal = func(_ context.Context, spec procgroup.Spec) (int, error) {
		got = spec
		return 0, nil
	}
	if note, err := u.edit(ctx, m); err != nil || note != "no changes" {
		t.Fatalf("unchanged edit = %q, %v", note, err)
	}
	if got.Path != self || len(got.Args) != 2 || got.Args[0] != "--wait" || filepath.Base(filepath.Dir(got.Args[1])) != m.ID {
		t.Fatalf("editor spec = %+v", got)
	}
	if meta, _ := u.store.Get(m.ID); meta.Revision != 1 {
		t.Fatalf("revision after an unchanged edit = %d", meta.Revision)
	}

	// An editor that is not installed is named, with what to do about it.
	t.Setenv("VISUAL", "kode-no-such-editor")
	if _, err := u.edit(ctx, m); err == nil || !strings.Contains(err.Error(), `editor "kode-no-such-editor" not found: set $VISUAL or $EDITOR`) {
		t.Fatalf("missing editor error = %v", err)
	}

	// A terminal that could not give the editor the screen: nothing is saved.
	t.Setenv("VISUAL", self)
	u.runTerminal = func(context.Context, procgroup.Spec) (int, error) { return 0, errors.New("terminal gone") }
	if _, err := u.edit(ctx, m); err == nil || !strings.Contains(err.Error(), "terminal gone") {
		t.Fatalf("failed editor run error = %v", err)
	}

	// An editor that took the copy away leaves nothing to read back.
	u.runTerminal = func(_ context.Context, spec procgroup.Spec) (int, error) {
		return 0, os.Remove(spec.Args[len(spec.Args)-1])
	}
	if _, err := u.edit(ctx, m); err == nil {
		t.Fatal("an edit whose copy disappeared was saved")
	}

	// An edit larger than an artifact may be is refused, and the revision
	// stays as it was.
	u.runTerminal = func(_ context.Context, spec procgroup.Spec) (int, error) {
		return 0, os.WriteFile(spec.Args[len(spec.Args)-1], bytes.Repeat([]byte("x"), artifact.MaxContentBytes+1), 0o600)
	}
	if _, err := u.edit(ctx, m); err == nil || !strings.Contains(err.Error(), "valid UTF-8 of at most") {
		t.Fatalf("oversized edit error = %v", err)
	}
	if meta, _ := u.store.Get(m.ID); meta.Revision != 1 {
		t.Fatalf("revision after a refused edit = %d", meta.Revision)
	}

	u.runTerminal = func(context.Context, procgroup.Spec) (int, error) { return 0, nil }
	// A directory kode cannot write in leaves no copy to edit. Root ignores
	// the mode, and then there is nothing to see here.
	dir := filepath.Join(u.store.Dir(), m.ID)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if os.Geteuid() != 0 {
		if _, err := u.edit(ctx, m); err == nil {
			t.Fatal("an edit copy was made in a directory that cannot be written")
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// The revision the copy would come from is gone.
	if err := os.Remove(filepath.Join(dir, "revisions", "1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := u.edit(ctx, m); err == nil || !strings.Contains(err.Error(), "artifact not found") {
		t.Fatalf("edit of an artifact without its revision error = %v", err)
	}
}

// TestArtifactsEditMediaOpensTheSystemViewer: ctrl+g on an image cannot edit
// it, so it opens the file in the viewer and says so.
func TestArtifactsEditMediaOpensTheSystemViewer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	m := writeMedia(t, u, "shot.png", []byte("image bytes"))
	path, err := u.store.MediaPath(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	u.openFile = func(_ context.Context, p string) error {
		opened = append(opened, p)
		return nil
	}
	note, err := u.edit(ctx, m)
	if err != nil || note != "opened shot.png in the system viewer" {
		t.Fatalf("media edit = %q, %v", note, err)
	}
	if len(opened) != 1 || opened[0] != path {
		t.Fatalf("the viewer was started with %v, want %s", opened, path)
	}
	u.openFile = func(context.Context, string) error { return errors.New("no viewer here") }
	if _, err := u.edit(ctx, m); err == nil || !strings.Contains(err.Error(), "no viewer here") {
		t.Fatalf("failed viewer error = %v", err)
	}
}

// TestArtifactsEditorRunsOnTheTerminal uses the real runner: the editor named
// in u.editor is started on the terminal, and what it writes to its copy
// becomes the next revision.
func TestArtifactsEditorRunsOnTheTerminal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindDoc, "notes.md", "first\n")
	if err != nil {
		t.Fatal(err)
	}
	editor := filepath.Join(t.TempDir(), "editor.sh")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'second\\n' >> \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	u.editor = []string{editor}
	u.runTerminal = runOnTerminal // the editor is a child process on the terminal
	note, err := u.edit(ctx, m)
	if err != nil || note != "saved your edit as revision 2 of notes.md" {
		t.Fatalf("edit on the terminal = %q, %v", note, err)
	}
	if text, _ := u.store.Content(m.ID); text != "first\nsecond\n" {
		t.Fatalf("content after the editor ran = %q", text)
	}
}

// TestArtifactsCommentsThatCannotBeReadAreReported: a cancelled turn leaves
// the comments waiting, and the user is told why they were not sent.
func TestArtifactsCommentsThatCannotBeReadAreReported(t *testing.T) {
	t.Parallel()
	inst, u := newArtifactRig(t)
	var shown bytes.Buffer
	inst.activity = ui.NewActivity(ui.NewRenderer(&shown, ui.NewStyles(true)), false, nil)
	m, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 1, LineEnd: 1, Body: "cite it"}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if n := u.deliverComments(cancelled); n != 0 {
		t.Fatalf("delivered %d comments from a cancelled turn", n)
	}
	if !strings.Contains(shown.String(), "artifact comments not sent:") {
		t.Fatalf("the user was not told: %q", shown.String())
	}
	// Nothing was marked delivered, so the next quiet moment still carries them.
	if n := u.deliverComments(context.Background()); n != 1 || !strings.Contains(lastUserMessage(u.session), "cite it") {
		t.Fatalf("delivered %d comments afterwards", n)
	}
}

// TestOpenWithSystemStartsTheViewerAndReportsItInTheLog: the platform's opener
// is started in the background and never waited for, so a viewer that fails
// only reaches the log; without an opener the caller is told.
func TestOpenWithSystemStartsTheViewerAndReportsItInTheLog(t *testing.T) {
	base := t.TempDir()
	bin, marker := filepath.Join(base, "bin"), filepath.Join(base, "opened")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	script := "#!/bin/sh\nprintf '%s' \"$1\" > '" + marker + "'\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, opener), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	inst, _ := newArtifactRig(t)
	core, logged := observer.New(zap.WarnLevel)
	inst.Logger = zap.New(core)
	image := filepath.Join(base, "shot.png")
	if err := os.WriteFile(image, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := inst.openWithSystem(context.Background(), image); err != nil {
		t.Fatalf("openWithSystem = %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := os.ReadFile(marker)
		if err == nil && len(got) > 0 { // the shell makes the file before it writes
			if string(got) != image {
				t.Fatalf("the opener was given %q, want %q", got, image)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the opener never ran")
		}
		time.Sleep(2 * time.Millisecond)
	}
	// The viewer came back with status 7, and kode went on regardless: the
	// failure is in the log, named by the opener it started.
	deadline = time.Now().Add(30 * time.Second)
	for logged.Len() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the failed viewer was not logged")
		}
		time.Sleep(2 * time.Millisecond)
	}
	entry := logged.All()[0]
	fields := entry.ContextMap()
	if entry.Message != "system viewer failed" || fields["opener"] != opener || fields["exit"] != int64(7) {
		t.Fatalf("logged %q with %v", entry.Message, fields)
	}

	// With no opener on PATH the user is told which one is missing.
	t.Setenv("PATH", base)
	if err := inst.openWithSystem(context.Background(), image); err == nil || err.Error() != opener+" not found" {
		t.Fatalf("openWithSystem without an opener = %v", err)
	}
}

// TestArtifactsListLeavesOnCtrlCAndOnEscape: the list closes on both, and
// neither is an error; a turn cancelled while it is open ends the command
// with the cancellation.
func TestArtifactsListLeavesOnCtrlCAndOnEscape(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	if _, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\n"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, key string }{
		{"ctrl+c", "\x03"},
		{"escape", "\x1b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			feed := newKeyFeed(t)
			u.prompter = feed.prompter()
			done := make(chan struct{})
			var note string
			var err2 error
			go func() {
				defer close(done)
				note, err2 = u.command(ctx, "")
			}()
			feed.see(t, "› notes.md  [open]")
			feed.press(t, tc.key)
			<-done
			if err2 != nil || note != "" {
				t.Fatalf("leaving the list = %q, %v", note, err2)
			}
		})
	}

	// The turn is cancelled while the list waits for a key.
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	cancelled, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var err3 error
	go func() {
		defer close(done)
		_, err3 = u.command(cancelled, "")
	}()
	feed.see(t, "› notes.md  [open]")
	cancel()
	// A list that has already left reads no key: nobody may wait for that.
	go func() { _, _ = io.WriteString(feed.in, "\x1b[B") }()
	<-done
	if !errors.Is(err3, context.Canceled) {
		t.Fatalf("a cancelled turn ended with %v", err3)
	}
}

// TestArtifactsListReportsArtifactsItCannotRead: a plan whose meta.json is
// gone cannot be approved, and a document whose revision is gone cannot be
// opened; the list says so and the command fails.
func TestArtifactsListReportsArtifactsItCannotRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, u := newArtifactRig(t)
	u.now = func() time.Time { return time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC) }
	u.store.SetClock(u.now)
	doc, err := u.store.Write(artifact.KindDoc, "notes.md", "alpha\n")
	if err != nil {
		t.Fatal(err)
	}
	u.now = func() time.Time { return time.Date(2026, 3, 2, 9, 1, 0, 0, time.UTC) }
	u.store.SetClock(u.now)
	plan, err := u.store.Write(artifact.KindPlan, "plan.md", "1. do it\n")
	if err != nil {
		t.Fatal(err)
	}

	// The document is listed, and its revision disappears before enter opens it.
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	done := make(chan error, 1)
	go func() {
		_, err := u.command(ctx, "")
		done <- err
	}()
	feed.see(t, "› plan.md")
	if err := os.Remove(filepath.Join(u.store.Dir(), doc.ID, "revisions", "1.md")); err != nil {
		t.Fatal(err)
	}
	feed.press(t, "\x1b[B\r")
	if err := <-done; err == nil || !strings.Contains(err.Error(), "artifact not found") {
		t.Fatalf("opening a document without its revision = %v", err)
	}

	// The plan loses its meta.json: approving it cannot record the decision.
	feed = newKeyFeed(t)
	u.prompter = feed.prompter()
	go func() {
		_, err := u.command(ctx, "")
		done <- err
	}()
	feed.see(t, "› plan.md")
	if err := os.Remove(filepath.Join(u.store.Dir(), plan.ID, "meta.json")); err != nil {
		t.Fatal(err)
	}
	feed.press(t, "\x1b[C\r")
	feed.see(t, "Yes, auto-accept edits")
	feed.press(t, "\r")
	if err := <-done; err == nil || !strings.Contains(err.Error(), "artifact not found") {
		t.Fatalf("approving a plan without its meta.json = %v", err)
	}
	if mode := u.app.Authorizer.Mode(); mode != agent.ModeDefault {
		t.Errorf("nothing was approved, and the session is in %s mode", mode)
	}
}
