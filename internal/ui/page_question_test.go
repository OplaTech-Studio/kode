package ui

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// everyApproval are the questions that another screen shows and answers, with the answer that
// is given there and what comes of it.
var everyApproval = map[string]struct {
	open   func(r *fullscreenRig) (any, error)
	shows  string // is in what the other screen gets
	labels string // of the answers
	answer OutsideAnswer
	want   any
}{
	"command": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make\ngit push", Reason: "it uses the network", CanPersistPrefix: true, PersistPrefixes: []string{"git push"}})
	}, `"asks":"Run this command?","body":[{"k":"code","lines":[[{"t":"make"}],[{"t":"git push"}]]}],"notes":["It uses the network"]`,
		"Yes|Yes, and don't ask again for `git push` commands in this project|No, and tell kode what to do differently",
		OutsideAnswer{Option: 1}, ApprovalResult{Approved: true, ByPerson: true, Choice: ChoicePersist}},
	"no, with a word": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveShell(r.ctx, ShellPrompt{AgentName: "tester", Command: "rm x", Outside: true, Unheld: true})
	}, `"from":"tester","asks":"Run this command outside the sandbox?"`, "Yes|No, and tell kode what to do differently",
		OutsideAnswer{Option: 1, Note: " move it instead\n"}, ApprovalResult{Choice: ChoiceNo, Feedback: "move it instead"}},
	"an answer that is none": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
	}, `"title":"Bash command"`, "Yes|No, and tell kode what to do differently",
		OutsideAnswer{Option: 7}, ApprovalResult{Choice: ChoiceNo}},
	"typing": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "yes\n", Into: "npm init"})
	}, `"asks":"Type this into npm init?"`, "Yes|No, and tell kode what to do differently", OutsideAnswer{}, ApprovalResult{Approved: true, ByPerson: true, Choice: ChoiceYes}},
	"edit": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "edit_file", Path: "web/index.html", OldContent: "a\nb\n", NewContent: "a\nc\x1b[2J\n"})
	}, `"title":"Edit file · web/index.html","asks":"Make this edit to index.html?","body":[{"k":"diff","says":"web/index.html","diff":[{"n":1,"t":"a"},{"k":"d","n":2,"t":"b"},{"k":"a","n":2,"t":"c\\x1b[2J"}]}]`,
		"Yes|Yes, allow all edits this session|No, and tell kode what to do differently", OutsideAnswer{Option: 1}, ApprovalResult{Approved: true, ByPerson: true, Choice: ChoiceAutoEdit}},
	"move": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "move_file", Path: "a.go", NewPath: "b/a.go"})
	}, `[{"t":"a.go"}],[{"t":"to b/a.go"}]`, "Yes|Yes, allow all edits this session|No, and tell kode what to do differently", OutsideAnswer{}, ApprovalResult{Approved: true, ByPerson: true, Choice: ChoiceYes}},
	"read outside": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveExternalRead(r.ctx, ExternalReadPrompt{TargetPath: "/etc/hosts", Directory: "/etc"})
	}, `"asks":"Allow this read?","body":[{"k":"code","lines":[[{"t":"/etc/hosts"}]]}]`, "Yes, this file once|Yes, and allow reading /etc for this session|No", OutsideAnswer{Option: 1}, ReadDirectory},
	"a site": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveWeb(r.ctx, WebPrompt{Tool: "web_fetch", Domain: "go.dev", URL: "https://go.dev/doc", CanPersistDomain: true})
	}, `"asks":"Allow network access to go.dev?"`, "Yes, allow once|Yes, and don't ask again for go.dev in this project|No, and tell kode what to do differently", OutsideAnswer{}, ApprovalResult{Approved: true, ByPerson: true, Choice: ChoiceYes}},
	"trust": {func(r *fullscreenRig) (any, error) {
		return r.p.ApproveProjectHooks(r.ctx, ProjectHooksPrompt{WorktreeRoot: "/w", Hooks: []string{"post_edit: make fmt"}})
	}, `"from":"Project hooks · /w"`, "Yes|No", OutsideAnswer{Option: 1}, false},
}

// A question that is too large is cut down to what fits, says so, and can be refused, whatever part
// of it is the large one.
func TestAQuestionThatIsTooLarge(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("<\U0001F980", maxPageQuestion/4) // not one byte of it is one byte in JSON
	options := []PageOption{{Number: 0, Label: "Yes", Yes: true}, {Number: 1, Label: "No"}}
	for name, q := range map[string]PageQuestion{
		"its text":      {Asks: "Run it?", Body: commandBlocks(long), Options: options},
		"its notes":     {Asks: "Run it?", Notes: []string{"short", long, long}, Options: options},
		"many notes":    {Asks: "Run it?", Notes: slices.Repeat([]string{strings.Repeat("a note ", 100)}, 2000), Options: options},
		"its names":     {Title: long, From: long, Asks: long, Options: options},
		"its questions": {Title: "Kind", Parts: []AskQuestion{{Question: long}}},
	} {
		got := q.Signed()
		raw, err := json.Marshal(got)
		if err != nil || len(raw) > maxPageQuestion {
			t.Errorf("%s: %d bytes of %d, %v", name, len(raw), maxPageQuestion, err)
		}
		if len(got.Options) != 1 || got.Options[0].Yes || got.Body != nil || got.Parts != nil || len(got.Notes) == 0 || got.Notes[0] != tooLongForPage || got.Digest == "" {
			t.Errorf("%s: %+v", name, got.Options)
		}
	}
	small := PageQuestion{Title: "Kind", Parts: []AskQuestion{{Question: "Which?"}}, Notes: []string{"a", "b"}}
	if got := small.Signed(); len(got.Parts) != 1 || len(got.Notes) != 2 || got.Options != nil {
		t.Errorf("one that fits: %+v", got)
	}
}

func TestAnotherScreenShowsAndAnswersEveryApproval(t *testing.T) {
	t.Parallel()
	for name, tc := range everyApproval {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 100, 24), &waits{answers: make(chan OutsideAnswer, 1)}
			r.ed.onWait = w.onWait
			var got any
			var err error
			done := make(chan struct{})
			go func() { defer close(done); got, err = tc.open(r) }()
			w.told(t)
			raw, _ := json.Marshal(w.page)
			if !strings.Contains(string(raw), tc.shows) {
				t.Errorf("shows %s\nwant %s", raw, tc.shows)
			}
			var labels []string
			for i, o := range w.page.Options {
				labels = append(labels, o.Label)
				if o.Yes == (i == len(w.page.Options)-1) {
					t.Errorf("answer %d: %+v", i, o)
				}
			}
			if all := strings.Join(labels, "|"); all != tc.labels || len(w.page.Digest) != 64 {
				t.Errorf("answers %q, want %q; digest %q", all, tc.labels, w.page.Digest)
			}
			w.answers <- tc.answer
			waitDone(t, done)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, tc.want)
			}
			r.waitScreen(t, "the end of the dialog", func(rows []string) bool { return !shows("❯")(rows) && !shows("1.")(rows) })
		})
	}
}

// told waits until the session has said what it waits for.
func (w *waits) told(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		w.mu.Lock()
		n := len(w.seen)
		w.mu.Unlock()
		if n > 0 {
			return
		}
	}
	t.Fatal("nobody was told of the question")
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the question is still open")
	}
}

// A plan is approved for what was read, and never into bypass.
func TestAnotherScreenDecidesAboutAPlan(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer OutsideAnswer
		change string
		want   ArtifactDecision
	}{
		"approved":            {answer: OutsideAnswer{Option: 2}, want: ArtifactDecision{Action: ArtifactApprove, Mode: "default"}},
		"into bypass":         {answer: OutsideAnswer{Option: 3}, want: ArtifactDecision{Action: ArtifactReject}},
		"refused with a word": {answer: OutsideAnswer{Option: 4, Note: "smaller"}, want: ArtifactDecision{Action: ArtifactReject, Reason: "smaller"}},
		"changed since":       {change: "# Another plan", want: ArtifactDecision{Action: ArtifactReject, Reason: "The plan changed while I was reading it. Submit it again."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 100, 24), &waits{answers: make(chan OutsideAnswer, 1)}
			r.ed.onWait, r.p.mode = w.onWait, func() string { return bypassMode }
			src := newFakeArtifact("plan", samplePlan)
			done := startView(t, r.p, r.ctx, src, true)
			w.told(t)
			if n := len(w.page.Options); n != 4 || len(w.page.Body) == 0 || strings.Contains(w.page.Options[2].Label, "bypass") {
				t.Fatalf("the plan: %+v", w.page)
			}
			tc.answer.Digest = w.page.Digest
			if tc.change != "" {
				src.mu.Lock()
				src.revs = append(src.revs, tc.change)
				src.info.Revision++
				src.mu.Unlock()
			}
			w.answers <- tc.answer
			if res := waitView(t, done); res.err != nil || res.dec != tc.want {
				t.Errorf("decided %+v, want %+v", res, tc.want)
			}
		})
	}
}

// The answer from another screen also ends the reading of the keys here. On a busy machine that end
// was seen first, and the answer counted as an interruption: the turn broke off.
func TestAnAnswerAboutAPlanIsNoInterruption(t *testing.T) {
	t.Parallel()
	for range 12 { // which of the two is seen first is up to chance
		r, w := newFullscreenRig(t, 100, 24), &waits{answers: make(chan OutsideAnswer, 1)}
		r.ed.onWait = w.onWait
		done := startView(t, r.p, r.ctx, newFakeArtifact("plan", samplePlan), true)
		w.told(t)
		r.waitText(t, "cache-plan.md")
		r.scr.mu.Lock() // the view draws for so long that both are there when it looks again
		r.scr.onResize()
		time.Sleep(20 * time.Millisecond)
		w.answers <- OutsideAnswer{Option: 4, Note: "smaller", Digest: w.page.Digest}
		time.Sleep(20 * time.Millisecond)
		r.scr.mu.Unlock()
		if res := waitView(t, done); res.err != nil || res.dec.Reason != "smaller" {
			t.Fatalf("decided %+v, %v", res.dec, res.err)
		}
	}
}

// How long a question waits is counted down on the page, and no line for the terminal.
func TestThePageKnowsHowLongAQuestionWaits(t *testing.T) {
	t.Parallel()
	d := &approvalDialog{title: "Bash", question: "Do you want to proceed?", options: yesNoOptions(), ends: time.UnixMilli(5000), later: true,
		notes: []string{"Asking because: it is new", withoutAnswer + "the second model is asked again after " + roughly(3*time.Minute) + "."}}
	if q := d.forPage(); q.Ends != 5000 || !q.Again || len(q.Notes) != 1 {
		t.Errorf("it waits until %d, %q, %q", q.Ends, q.Notes, d.notes)
	}
}

// What is too large to be shown can only be refused where it is not seen.
func TestAQuestionTooLargeForAnotherScreen(t *testing.T) {
	t.Parallel()
	d := &approvalDialog{title: "Edit file · a", question: "Do you want to make this edit to a?", options: []dialogOption{{label: "Yes", choice: ChoiceYes}, refuseOption},
		blocks: func() []PageBlock {
			return diffBlocks(FileDiff{Path: "a", NewContent: strings.Repeat("<line>\n", 40000)})
		}}
	q := d.forPage()
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > 2000 || len(q.Options) != 1 || q.Options[0].Yes || !strings.Contains(q.Notes[0], "too long") || q.Files != 1 || q.Lines != 40000 || !q.Whole {
		t.Errorf("%d bytes: %+v, %v", len(raw), q.Options, err)
	}
	if a := d.outsideAnswer(q, OutsideAnswer{}); a.choice != ChoiceNo {
		t.Errorf("its only answer is %+v", a)
	}
}

// Who interrupts in the terminal has not said yes, whatever arrives meanwhile.
func TestAnInterruptInTheTerminalStands(t *testing.T) {
	t.Parallel()
	r, w := newFullscreenRig(t, 80, 20), &waits{answers: make(chan OutsideAnswer, 1)}
	r.ed.onWait = w.onWait
	outside, err := r.ed.askOutside(r.ctx, Wait{}, func(ctx context.Context) error {
		w.answers <- OutsideAnswer{}
		<-ctx.Done()
		return ErrInputInterrupted
	})
	if outside != nil || !errors.Is(err, ErrInputInterrupted) {
		t.Errorf("answered %+v, %v", outside, err)
	}
}

// Edits and commands that a page would fold carry Whole: true and their line and file counts, and
// the digest covers them.
func TestFoldedEditsAndCommandsRequireReadingTheWhole(t *testing.T) {
	t.Parallel()
	manyLines := func(n int) string {
		lines := make([]string, n)
		for i := range n {
			lines[i] = "line"
		}
		return strings.Join(lines, "\n") + "\n"
	}
	multiFile := EditPrompt{Operation: "edit_file", Path: "a.go", OldContent: "x\n", NewContent: "y\n", Also: []FileDiff{{Path: "b.go", OldContent: "1\n", NewContent: "2\n"}}}
	twoHunksOld := strings.Repeat("same\n", 40)
	twoHunksNew := "changed-top\n" + strings.Repeat("same\n", 38) + "changed-bottom\n"

	for name, tc := range map[string]struct {
		d     *approvalDialog
		lines int
		files int
		whole bool
	}{
		"short edit": {
			d: &approvalDialog{title: "Edit file · a.go", question: "Do you want to make this edit to a.go?", blocks: func() []PageBlock {
				return diffBlocks(FileDiff{Path: "a.go", OldContent: "a\nb\n", NewContent: "a\nc\n"})
			}, options: yesNoOptions()},
			lines: 3, files: 1, whole: false,
		},
		"long single-file edit": {
			d:     &approvalDialog{title: "Edit file · a.go", question: "Do you want to make this edit to a.go?", blocks: func() []PageBlock { return diffBlocks(FileDiff{Path: "a.go", NewContent: manyLines(15)}) }, options: yesNoOptions()},
			lines: 15, files: 1, whole: true,
		},
		"multi-file edit": {
			d:     &approvalDialog{title: "Edit files · a.go and 1 more", question: "Do you want to make these edits to 2 files?", blocks: multiFile.pageBody, options: yesNoOptions()},
			lines: 4, files: 2, whole: true,
		},
		"two-hunk edit excludes separator from line count": {
			d: &approvalDialog{title: "Edit file · a.go", question: "Do you want to make this edit to a.go?", blocks: func() []PageBlock {
				return diffBlocks(FileDiff{Path: "a.go", OldContent: twoHunksOld, NewContent: twoHunksNew})
			}, options: yesNoOptions()},
			lines: 10, files: 1, whole: false,
		},
		"short command": {
			d:     &approvalDialog{title: "Bash", question: "Do you want to proceed?", blocks: func() []PageBlock { return commandBlocks("make\ngit push") }, options: yesNoOptions()},
			lines: 2, files: 0, whole: false,
		},
		"short unheld command": {
			d:     &approvalDialog{title: "Bash", question: "Do you want to proceed?", blocks: func() []PageBlock { return commandBlocks("rm x") }, whole: true, options: yesNoOptions()},
			lines: 1, files: 0, whole: true,
		},
		"long command": {
			d:     &approvalDialog{title: "Bash", question: "Do you want to proceed?", blocks: func() []PageBlock { return commandBlocks("a\nb\nc\nd\ne") }, options: yesNoOptions()},
			lines: 5, files: 0, whole: true,
		},
		"wide one-line command": {
			d:     &approvalDialog{title: "Bash", question: "Do you want to proceed?", blocks: func() []PageBlock { return commandBlocks("echo " + strings.Repeat("a", 160)) }, options: yesNoOptions()},
			lines: 1, files: 0, whole: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := tc.d.forPage()
			if q.Lines != tc.lines || q.Files != tc.files || q.Whole != tc.whole {
				t.Errorf("got lines=%d files=%d whole=%v, want lines=%d files=%d whole=%v", q.Lines, q.Files, q.Whole, tc.lines, tc.files, tc.whole)
			}
			// Changing any of Whole, Lines or Files changes the digest.
			other := q
			other.Lines++
			if other.Signed().Digest == q.Digest {
				t.Error("changing Lines did not change Digest")
			}
			other = q
			other.Files++
			if other.Signed().Digest == q.Digest {
				t.Error("changing Files did not change Digest")
			}
			other = q
			other.Whole = !q.Whole
			if other.Signed().Digest == q.Digest {
				t.Error("changing Whole did not change Digest")
			}
		})
	}
}

func TestCommandBlocksPreserveExactTextAndQuestionKinds(t *testing.T) {
	t.Parallel()
	raw := "echo \"hello     world\"\r\n    indented  --flag=\"a   b\"\n\t\x1b[31m\u202ehi\n"
	blocks := commandBlocks(raw)
	if len(blocks) != 1 || blocks[0].Kind != pageCode {
		t.Fatalf("blocks = %+v", blocks)
	}
	var lines []string
	for _, line := range blocks[0].Lines {
		var b strings.Builder
		for _, sp := range line {
			b.WriteString(sp.Text)
		}
		lines = append(lines, b.String())
	}
	got := strings.Join(lines, "\n")
	want := "echo \"hello     world\"\\x0d\n    indented  --flag=\"a   b\"\n\t\\x1b[31m\\u202ehi\n"
	if got != want {
		t.Errorf("commandBlocks:\ngot  %q\nwant %q", got, want)
	}

	cases := []struct {
		name string
		open func(r *fullscreenRig) (any, error)
		kind string
	}{
		{"shell", func(r *fullscreenRig) (any, error) { return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"}) }, PageKindCommand},
		{"type into", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "yes\n", Into: "npm init"})
		}, ""},
		{"confirm command", func(r *fullscreenRig) (any, error) {
			return r.p.ConfirmCommand(r.ctx, "Run", "Run it?", "rm x")
		}, PageKindCommand},
		{"edit", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "edit_file", Path: "a.go", OldContent: "a\n", NewContent: "b\n"})
		}, PageKindEdit},
		{"delete", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "delete_file", Path: "a.go", OldContent: "a\n"})
		}, PageKindDelete},
		{"move", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "move_file", Path: "a.go", NewPath: "b/a.go"})
		}, PageKindMove},
		{"read outside", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveExternalRead(r.ctx, ExternalReadPrompt{TargetPath: "/etc/hosts", Directory: "/etc"})
		}, ""},
		{"app steps", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveAppSteps(r.ctx, AppStepsPrompt{App: "Notes", Window: "Doc", Steps: []string{"Click Save"}})
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 100, 24), &waits{answers: make(chan OutsideAnswer, 1)}
			r.ed.onWait = w.onWait
			done := make(chan struct{})
			go func() { defer close(done); _, _ = tc.open(r) }()
			w.told(t)
			if w.page.Kind != tc.kind {
				t.Errorf("Kind = %q, want %q", w.page.Kind, tc.kind)
			}
			w.answers <- OutsideAnswer{Option: len(w.page.Options) - 1}
			waitDone(t, done)
		})
	}
	plan := planQuestion(newFakeArtifact("plan", samplePlan), []PlanModeChoice{{Mode: "default", Label: "Yes"}})
	if plan.Kind != PageKindPlan {
		t.Errorf("plan Kind = %q, want %q", plan.Kind, PageKindPlan)
	}
}

func TestPageQuestionRequiresWholeReadForBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		open func(r *fullscreenRig) (any, error)
		want bool
	}{
		{"edit", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "edit_file", Path: "a.go", OldContent: "a\n", NewContent: strings.Repeat("b\n", 40)})
		}, true},
		{"multi-file edit", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveEdit(r.ctx, EditPrompt{Operation: "edit_file", Path: "a.go", OldContent: "a\n", NewContent: "b\n", Also: []FileDiff{{Path: "b.go", OldContent: "x\n", NewContent: "y\n"}}})
		}, true},
		{"sandboxed long shell", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "echo 1\necho 2\necho 3\necho 4\necho 5"})
		}, true},
		{"sandboxed short shell", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "echo one\necho two"})
		}, false},
		{"unheld short shell", func(r *fullscreenRig) (any, error) {
			return r.p.ApproveShell(r.ctx, ShellPrompt{Command: "rm x", Unheld: true})
		}, true},
		{"bodyless confirm", func(r *fullscreenRig) (any, error) {
			return r.p.ConfirmStart(r.ctx, "Start", "Begin?", "note")
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, w := newFullscreenRig(t, 100, 24), &waits{answers: make(chan OutsideAnswer, 1)}
			r.ed.onWait = w.onWait
			done := make(chan struct{})
			go func() { defer close(done); _, _ = tc.open(r) }()
			w.told(t)
			if w.page.Whole != tc.want {
				t.Errorf("Whole = %v, want %v", w.page.Whole, tc.want)
			}
			w.answers <- OutsideAnswer{Option: len(w.page.Options) - 1}
			waitDone(t, done)
		})
	}
	plan := planQuestion(newFakeArtifact("plan", samplePlan), []PlanModeChoice{{Mode: "default", Label: "Yes"}})
	if !plan.Whole {
		t.Errorf("plan Whole = false, want true")
	}
}
