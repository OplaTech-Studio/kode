package main

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const askedForRevision = `Address my comments on the artifact "report.md" and write a new revision of it.`

// Who sends the comments from the viewer waits for nothing else: the turn starts, and
// the model reads the comments in it.
func TestSentCommentsStartATurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tui, open string
		keys      []string // each after what it answers is shown
	}{
		{"fullscreen", "/artifacts report.md\r", []string{"c comment", "ccite the source\r", "s send 1 comment", "s"}},
		{"classic", "/artifacts report.md\r", []string{"1. Add a comment", "1", "Lines (1-2", "2\r", "Comment: ", "cite the source\r", "2. Send 1 comment to kode", "2"}},
		{"classic", "/artifacts\r", []string{"[open]", "\r", "1. Add a comment", "1", "Lines (1-2", "2\r", "Comment: ", "cite the source\r", "2. Send 1 comment to kode", "2"}},
	} {
		t.Run(tc.tui+strings.TrimSpace(tc.open), func(t *testing.T) {
			t.Parallel()
			srv := newLoopServer(t, 0)
			homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: "+tc.tui+"\n")
			inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := inst.Artifacts.Write(artifact.KindDoc, "report.md", "alpha\nbeta\n"); err != nil {
				t.Fatal(err)
			}
			_ = inst.Close()

			send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
			send(tc.open)
			for i := 0; i < len(tc.keys); i += 2 {
				waitForOutput(t, out, tc.keys[i])
				send(tc.keys[i+1])
			}
			waitForOutput(t, out, "answer 1")
			end()
			asked := srv.requests()
			if len(asked) != 1 || !strings.HasSuffix(asked[0], askedForRevision) || !strings.Contains(asked[0], "cite the source") {
				t.Fatalf("the model was asked %q", asked)
			}
			if !strings.Contains(plainOutput(out.String()), "Address my comments on the artifact") {
				t.Error("the conversation does not show the message")
			}
		})
	}
}

// Who leaves the viewer without sending is told, once, when the comments go.
func TestUnsentCommentsGoWithTheNextMessage(t *testing.T) {
	t.Parallel()
	_, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindDoc, "report.md", "alpha\nbeta\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []int{1, 2} {
		if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: line, LineEnd: line, Body: "why"}); err != nil {
			t.Fatal(err)
		}
	}
	const waiting = "2 comments for kode with your next message"
	for name, keys := range map[string][]string{
		"report.md": {"3. Done", "3"},
		"":          {"❯ report.md", "\r", "3. Done", "3", "❯ report.md", "\r", "3. Done", "3", "❯ report.md", "\x04"},
	} {
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		var note string
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			note, err = u.command(t.Context(), name)
		}()
		for i := 0; i < len(keys); i += 2 {
			feed.see(t, keys[i])
			feed.press(t, keys[i+1])
		}
		<-done
		if err != nil || note != waiting || *u.next != "" {
			t.Errorf("/artifacts %s = %q, %v, and %q is sent", name, note, err, *u.next)
		}
	}
	u.deliverComments(t.Context())
	if note := u.unsent(t.Context()); note != "" {
		t.Errorf("with every comment sent: %q", note)
	}
}

// The viewer of a diff is the same, so its comments can be sent from it too.
func TestCommentsOnADiffAreSentAtOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ last, key, said, next string }{
		"sent": {"2. Send 1 comment to kode", "2", "", "Address my comments on the diff of uncommitted changes."},
		"left": {"3. Done", "3", "1 comment for kode with your next message", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, u := newArtifactRig(t)
			feed := newKeyFeed(t)
			u.prompter = feed.prompter()
			hunks, added, deleted := ui.DiffText("one\n", "two\n")
			layout := diffLayout{limit: maxShownDiffBytes}
			layout.add(changedFile{path: "a.txt", added: added, deleted: deleted}, nil, hunks)
			changes := newChangesUI(u)
			var said string
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				said, _, err = changes.show(t.Context(), "uncommitted changes", layout.changes(), false)
			}()
			for _, step := range [][2]string{{"1. Add a comment", "1"}, {"Lines (1-", "4\r"}, {"Comment: ", "why two?\r"}, {tc.last, tc.key}} {
				feed.see(t, step[0])
				feed.press(t, step[1])
			}
			<-done
			if err != nil || said != tc.said || *u.next != tc.next {
				t.Errorf("show = %q, %v, and %q is sent", said, err, *u.next)
			}
			if told := lastUserMessage(u.session); !strings.Contains(told, "- a.txt") || !strings.Contains(told, "why two?") {
				t.Errorf("the agent reads %q", told)
			}
		})
	}
}
