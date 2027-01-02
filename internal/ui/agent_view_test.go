package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// fakeBoard has sessions for the agent view and notes what is asked of them.
type fakeBoard struct {
	*fullscreenRig
	mu   sync.Mutex
	rows []SessionRow
	did  []string
	left chan error
}

func (b *fakeBoard) note(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.did = append(b.did, fmt.Sprintf(format, args...))
}

// change edits the session id, or all of the rows.
func (b *fakeBoard) change(id string, do func(r *SessionRow)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.rows {
		if b.rows[i].ID == id {
			do(&b.rows[i])
		}
	}
}

func (b *fakeBoard) waitDid(t *testing.T, want string) {
	t.Helper()
	var did []string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		b.mu.Lock()
		did = slices.Clone(b.did)
		b.mu.Unlock()
		if slices.Contains(did, want) {
			return
		}
	}
	t.Fatalf("no %q among %q", want, did)
}

func (b *fakeBoard) has(want string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.did, want)
}

func boardRows() []SessionRow {
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	return []SessionRow{
		{ID: "d1", Name: "cli flag docs", State: "completed", Since: ago(time.Hour), Summary: "Updated 4 docs pages", Dir: "~/docs", Result: "Updated 4 docs pages.\nAll links work."},
		{ID: "w1", Name: "dark mode toggle", State: "working", Since: ago(3 * time.Minute), Summary: "Editing Settings.tsx", Dir: "~/web", Running: true, Prompt: "add a dark theme"},
		{ID: "q1", Name: "api client retries", State: "needs_input", Since: ago(12 * time.Minute), Summary: "Should it retry on 429?", Dir: "~/web", Running: true,
			QuestionID: "x", Questions: []AskQuestion{{Header: "Retry", Question: "Should it retry on 429?", Options: []AskOption{{Label: "Retry", Description: "with backoff"}, {Label: "Fail"}}}}},
		{ID: "f1", Name: "flaky test", State: "failed", Since: ago(40 * time.Minute), Summary: "HTTP 500", Dir: "~/web"},
	}
}

func openBoard(t *testing.T, cols, height int, edit func(o *AgentViewOptions), rows ...SessionRow) *fakeBoard {
	t.Helper()
	b := &fakeBoard{fullscreenRig: newFullscreenRig(t, cols, height), rows: rows, left: make(chan error, 1)}
	n := 0
	opts := AgentViewOptions{
		Rows: func(context.Context) ([]SessionRow, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			return slices.Clone(b.rows), nil
		},
		Next: func() string { return "test-model · default" },
		Dispatch: func(_ context.Context, prompt string, images []llm.Image) (string, string, error) {
			n++
			id := fmt.Sprint("new", n)
			b.note("dispatch %s: %s (%d images)", id, prompt, len(images))
			b.mu.Lock()
			defer b.mu.Unlock()
			b.rows = append(b.rows, SessionRow{ID: id, Name: prompt, State: "working", Since: time.Now(), Running: true})
			return id, "started " + id, nil
		},
		Command: func(_ context.Context, line string) (string, bool, bool, error) {
			b.note("command %s", line)
			return "model: other", line == "/model other" || line == "/exit", line == "/exit", nil
		},
		Open: func(_ context.Context, id string) (string, error) {
			b.note("open %s", id)
			return "back from " + id, nil
		},
		Reply: func(_ context.Context, id, text string) (string, error) {
			b.note("reply %s: %s", id, text)
			return "sent", nil
		},
		Answer: func(_ context.Context, id, questionID string, answers []AskAnswer) (string, error) {
			b.note("answer %s/%s: %+v", id, questionID, answers)
			return "answered", nil
		},
		Stop: func(_ context.Context, id string) (string, error) { b.note("stop %s", id); return "stopped", nil },
		Remove: func(_ context.Context, id string) (string, error) {
			b.note("remove %s", id)
			return "removed " + id, nil
		},
		Rename: func(_ context.Context, id, name string) error { b.note("rename %s: %s", id, name); return nil },
		Pin:    func(_ context.Context, id string, on bool) error { b.note("pin %s %v", id, on); return nil },
		Swap:   func(_ context.Context, x, y string) error { b.note("swap %s %s", x, y); return nil },
		SetByDir: func(on bool) error {
			b.note("by directory %v", on)
			return nil
		},
	}
	if edit != nil {
		edit(&opts)
	}
	go func() { _, err := b.p.AgentView(b.ctx, opts); b.left <- err }()
	b.waitScreen(t, "the view", shows("describe a task for a new session"))
	b.waitPrompt(t)
	return b
}

func (b *fakeBoard) leave(t *testing.T) {
	t.Helper()
	select {
	case err := <-b.left:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the view did not end")
	}
}

// at returns the row of the screen that has text.
func at(t *testing.T, rows []string, text string) int {
	t.Helper()
	i := slices.IndexFunc(rows, func(r string) bool { return strings.Contains(r, text) })
	if i < 0 {
		t.Fatalf("no %q on the screen:\n%s", text, strings.Join(rows, "\n"))
	}
	return i
}

// A question that a command of the list asks stands alone, not below the lines that were
// sent from the list before.
func TestWhatIsSentFromTheListIsNoConversation(t *testing.T) {
	t.Parallel()
	var b *fakeBoard
	b = openBoard(t, 100, 24, func(o *AgentViewOptions) {
		o.Command = func(ctx context.Context, _ string) (string, bool, bool, error) {
			_, _, err := b.p.Pick(ctx, "Bring a conversation back", []PickItem{{Label: "hello"}})
			return "", true, false, err
		}
	}, boardRows()...)
	b.typeKeys(t, "/resume\r")
	rows := b.waitScreen(t, "the question", shows("Bring a conversation back"))
	if shows("❯ /resume")(rows) {
		t.Errorf("the line stands above the question:\n%s", strings.Join(rows, "\n"))
	}
}

func TestAgentViewPutsWhatNeedsTheUserFirst(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 100, 24, nil, boardRows()...)
	got := b.waitScreen(t, "the rows and the box", func(rows []string) bool {
		return shows("api client retries")(rows) && shows("❯ describe a task")(rows)
	})
	order := []string{
		"1 needs you · 1 working · 1 stopped · 1 done", "Needs you", "api client retries", "Working", "dark mode toggle",
		"Stopped", "flaky test", "Done", "cli flag docs", "❯ describe a task", "enter to open · space to reply",
	}
	for i := 1; i < len(order); i++ {
		if at(t, got, order[i-1]) >= at(t, got, order[i]) {
			t.Errorf("%q is not above %q:\n%s", order[i-1], order[i], strings.Join(got, "\n"))
		}
	}
	for row, want := range map[string]string{
		"api client retries": "❯ * api client retries  Should it retry on 429?",
		"dark mode toggle":   "  * dark mode toggle",
		"flaky test":         "stopped: HTTP 500",
	} {
		if line := got[at(t, got, row)]; !strings.Contains(line, want) {
			t.Errorf("row %q, want %q", line, want)
		}
	}
	if line := got[at(t, got, "api client retries")]; !strings.HasSuffix(strings.TrimSpace(line), "12m") {
		t.Errorf("no age at the end of %q", line)
	}
	b.typeKeys(t, "\x1b")
	b.leave(t)
}

func TestEachLineStartsASessionOfItsOwn(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 20, nil)
	b.typeKeys(t, "fix the login\r")
	b.waitDid(t, "dispatch new1: fix the login (0 images)")
	b.typeKeys(t, "write the docs, please? yes!\r")
	b.waitDid(t, "dispatch new2: write the docs, please? yes! (0 images)")
	b.waitScreen(t, "both, the new one highlighted", func(rows []string) bool {
		return shows("fix the login")(rows) && slices.ContainsFunc(rows, func(row string) bool {
			return strings.Contains(row, "write the docs") && strings.Contains(row, "❯ *")
		})
	})
	b.typeKeys(t, "ab\r")
	b.waitScreen(t, "the refusal", shows("a session needs a task of a few words"))
	b.waitScreen(t, "the text again", shows("❯ ab"))
	b.typeKeys(t, "\x15/model other\r")
	b.waitDid(t, "command /model other")
	b.waitScreen(t, "its result", shows("model: other"))
	b.typeKeys(t, "/review the code\r")
	b.waitDid(t, "dispatch new3: /review the code (0 images)")
	b.typeKeys(t, "/exit\r")
	b.leave(t)
}

// TestANewSessionKeepsTheHighlight: rows that were read before a session was
// started, and arrive after it, do not move the highlight off it.
func TestANewSessionKeepsTheHighlight(t *testing.T) {
	t.Parallel()
	reading, next := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	b := openBoard(t, 90, 20, func(o *AgentViewOptions) {
		rows := o.Rows
		o.Rows = func(ctx context.Context) ([]SessionRow, error) {
			got, err := rows(ctx)
			switch reads.Add(1) { // the first is that of the start
			case 2: // that of the clock ends while the next one runs, if both may
				close(reading)
				select {
				case <-next:
				case <-time.After(700 * time.Millisecond):
				}
			case 3: // that after the new session
				close(next)
				time.Sleep(100 * time.Millisecond)
			}
			return got, err
		}
	}, boardRows()...)
	<-reading
	b.typeKeys(t, "write the docs\r")
	b.waitDid(t, "dispatch new1: write the docs (0 images)")
	b.waitScreen(t, "the new session highlighted", func(rows []string) bool {
		return slices.ContainsFunc(rows, func(row string) bool {
			return strings.Contains(row, "write the docs") && strings.Contains(row, "❯ *")
		})
	})
}

// Every plain letter is text, whatever is highlighted, also those that other
// lists of kode take for commands.
func TestLettersAreTextInTheAgentView(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 20, nil, boardRows()...)
	b.typeKeys(t, "x q d r ! o\r")
	b.waitDid(t, "dispatch new1: x q d r ! o (0 images)")
	b.typeKeys(t, "!ls -la\r")
	b.waitDid(t, "dispatch new2: !ls -la (0 images)")
	long := strings.Repeat("line of a long paste\n", 30)
	b.typeKeys(t, "do this: \x1b[200~"+long+"\x1b[201~")
	b.waitScreen(t, "the placeholder", shows("[Pasted text #1"))
	b.typeKeys(t, "\r")
	b.waitDid(t, "dispatch new3: do this: "+long+" (0 images)")
}

func TestTheKeysOfTheAgentView(t *testing.T) {
	t.Parallel()
	const up, down, right, left, shiftUp, shiftDown = "\x1b[A", "\x1b[B", "\x1b[C", "\x1b[D", "\x1b[1;2A", "\x1b[1;2B"
	const ctrlT, ctrlR, ctrlX = "\x14", "\x12", "\x18"
	more := append(boardRows(), SessionRow{ID: "d2", Name: "second done", State: "completed", Since: time.Now()})
	for name, tc := range map[string]struct {
		keys []string
		want string
	}{
		"enter opens":              {[]string{"\r"}, "open q1"},
		"right opens":              {[]string{"\x1b[H", right}, "open q1"},
		"end":                      {[]string{"\x1b[F", "\r"}, "open d2"},
		"down goes past a heading": {[]string{"\x1b[H", down, "\r"}, "open w1"},
		"up goes past a heading":   {[]string{"\x1b[H", down, up, "\r"}, "open q1"},
		"page down":                {[]string{"\x1b[6~", "\r"}, "open d2"},
		"page up and down":         {[]string{"\x1b[6~", "\x1b[5~", "\r"}, "open q1"},
		"left does nothing":        {[]string{left, "\r"}, "open q1"},
		"pin":                      {[]string{ctrlT}, "pin q1 true"},
		"rename":                   {[]string{ctrlR, "\x15", "a new name\r"}, "rename q1: a new name"},
		"reorder":                  {[]string{"\x1b[F", shiftUp}, "swap d2 d1"},
		"reorder down":             {[]string{"\x1b[F", up, shiftDown}, "swap d1 d2"},
		"by directory":             {[]string{"\x13"}, "by directory true"},
		"stop":                     {[]string{ctrlX}, "stop q1"},
		"remove":                   {[]string{"\x1b[F", ctrlX, ctrlX}, "remove d2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := openBoard(t, 90, 24, nil, more...)
			for _, k := range tc.keys {
				b.typeKeys(t, k)
				b.settle(t)
			}
			b.waitDid(t, tc.want)
		})
	}
}

func TestCtrlXAsksBeforeItRemoves(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, nil, boardRows()...)
	b.typeKeys(t, "\x1b[F\x18")
	b.waitScreen(t, "the question", shows("ctrl+x again takes cli flag docs off the list"))
	b.typeKeys(t, "\x1b[A") // another key takes it back
	b.settle(t)
	b.typeKeys(t, "\x1b[B")
	b.settle(t)
	if b.has("remove d1") || b.has("stop d1") {
		t.Errorf("did %q", b.did)
	}
	b.typeKeys(t, "\x18")
	b.waitScreen(t, "the question again", shows("ctrl+x again takes cli flag docs off the list"))
	if b.has("remove d1") {
		t.Error("one ctrl+x removed it, after another key had taken the first one back")
	}
	b.typeKeys(t, "\x18")
	b.waitDid(t, "remove d1")
	b.waitScreen(t, "what happened", shows("removed d1"))
}

func TestThePanelAnswersAQuestion(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 100, 30, nil, boardRows()...)
	b.typeKeys(t, " ")
	got := b.waitScreen(t, "the panel", shows("needs you · 12m"))
	for _, want := range []string{"Should it retry on 429?", "1. Retry — with backoff", "2. Fail", "❯ a number, or an answer in your own words"} {
		at(t, got, want)
	}
	b.typeKeys(t, "2\r")
	b.waitDid(t, "answer q1/x: [{Header:Retry Question:Should it retry on 429? Selected:[Fail] Custom:}]")
	b.typeKeys(t, "1\r") // a second answer goes nowhere
	b.settle(t)
	b.typeKeys(t, "\x1b[B") // to the next session, which works
	b.waitScreen(t, "the next session", shows("❯ reply to dark mode toggle"))
	b.typeKeys(t, "also the footer\r")
	b.waitDid(t, "reply w1: also the footer")
	b.typeKeys(t, "/model big\r")
	b.waitDid(t, "reply w1: /model big")
	b.typeKeys(t, "\x1b[B\x1b[B") // over the one that failed
	b.waitScreen(t, "the answer of one that is done", shows("All links work."))
	b.waitScreen(t, "that its process is gone", shows("its process has ended"))
	b.typeKeys(t, " ")
	b.waitScreen(t, "the closed panel", shows("describe a task"))
	n := 0
	for _, d := range b.did {
		if strings.HasPrefix(d, "answer") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d answers were sent: %q", n, b.did)
	}
}

func TestSeveralQuestionsAreAnsweredOneAfterTheOther(t *testing.T) {
	t.Parallel()
	row := boardRows()[2]
	row.Questions = append(row.Questions, AskQuestion{Header: "Where", Question: "Which clients?", MultiSelect: true,
		Options: []AskOption{{Label: "Web"}, {Label: "CLI"}, {Label: "Bot"}}})
	b := openBoard(t, 100, 30, nil, row)
	b.typeKeys(t, " ")
	b.waitScreen(t, "the first", shows("question 1 of 2"))
	b.typeKeys(t, "only 3 times\r")
	b.waitScreen(t, "the second", shows("Which clients?"))
	b.typeKeys(t, "1, 3\r")
	b.waitDid(t, "answer q1/x: [{Header:Retry Question:Should it retry on 429? Selected:[] Custom:only 3 times} "+
		"{Header:Where Question:Which clients? Selected:[Web Bot] Custom:}]")
}

func TestThePanelLeavesPermissionsToTheSession(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 100, 24, nil, SessionRow{ID: "p1", Name: "deploy", State: "needs_input", Since: time.Now().Add(-5 * time.Minute),
		Summary: "asks for permission: Bash command", Running: true, OnlyInside: true})
	b.typeKeys(t, " ")
	got := b.waitScreen(t, "the panel", shows("needs you · 5m"))
	at(t, got, "asks for permission: Bash command")
	at(t, got, "open the session to answer")
}

func TestFiltersOfTheAgentView(t *testing.T) {
	t.Parallel()
	all := []string{"cli flag docs", "dark mode toggle", "api client retries", "flaky test"}
	for line, want := range map[string][]string{
		"s:working":    {"dark mode toggle"},
		"s:blocked":    {"api client retries"},
		"n:DARK":       {"dark mode toggle"},
		"n:dark theme": {"dark mode toggle"},
		"o:links work": {"cli flag docs"},
		"s:failed n:t": {"flaky test"},
		"s:stopped":    {"flaky test"},
		"s:needs you":  {"api client retries"},
		"n:c s:done":   {"cli flag docs"},
		"n:":           all,
		"fix n:t":      all, // a task, not a filter
	} {
		t.Run(line, func(t *testing.T) {
			t.Parallel()
			b := openBoard(t, 90, 24, nil, boardRows()...)
			b.typeKeys(t, line)
			b.waitScreen(t, strings.Join(want, ", "), func(rows []string) bool {
				text := strings.Join(rows, "\n")
				for _, name := range all {
					if strings.Contains(text, name) != slices.Contains(want, name) {
						return false
					}
				}
				return true
			})
			b.typeKeys(t, "\x1b")
			b.waitScreen(t, "all of them again", func(rows []string) bool {
				return !slices.ContainsFunc(all, func(name string) bool { return !shows(name)(rows) })
			})
		})
	}
}

func TestEnterOnAFilterOpensAndNeverStarts(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, nil, boardRows()...)
	b.typeKeys(t, "\x06flaky\r")
	b.waitDid(t, "open f1")
	b.waitScreen(t, "the way back", shows("back from f1"))
	b.typeKeys(t, "\x1b\x1b[99~s:nonsense")
	b.waitScreen(t, "the states there are", shows("no state nonsense: needs you, working, queued, stopped or done"))
	if slices.ContainsFunc(b.did, func(d string) bool { return strings.HasPrefix(d, "dispatch") }) {
		t.Errorf("did %q", b.did)
	}
}

func TestAFoldedGroupOpensForAFilter(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, nil, boardRows()...)
	b.typeKeys(t, "\x1b[F\x0f")
	got := b.waitScreen(t, "the fold", shows("Done · 1 folded"))
	if !shows("enter to unfold the group")(got) {
		t.Errorf("over a folded group the line under the box says\n%s", strings.Join(got, "\n"))
	}
	if shows("cli flag docs")(got) {
		t.Error("a folded session is shown")
	}
	b.typeKeys(t, "n:cli")
	b.waitScreen(t, "the match", shows("cli flag docs"))
	b.typeKeys(t, "\x1b")
	b.waitScreen(t, "the fold again", shows("Done · 1 folded"))
	b.typeKeys(t, "\x1b[F\r") // a folded group is a line that enter opens, with its first session in hand
	b.waitScreen(t, "the group", shows("cli flag docs"))
	b.typeKeys(t, "\r")
	b.waitDid(t, "open d1")
}

func TestALowTerminalKeepsWhatMatters(t *testing.T) {
	t.Parallel()
	rows := boardRows()
	for i := range 200 {
		rows = append(rows, SessionRow{ID: fmt.Sprint("o", i), Name: fmt.Sprintf("old session %03d", i), State: "completed", Since: time.Now()})
	}
	b := openBoard(t, 80, 16, nil, rows...)
	got := b.waitScreen(t, "the rows", shows("api client retries"))
	at(t, got, "dark mode toggle")
	at(t, got, "more")
	b.typeKeys(t, "\x1b[F")
	got = b.waitScreen(t, "the last one", shows("old session 199"))
	at(t, got, "above")
	b.tty.resize(60, 12)
	b.scr.resized()
	got = b.waitScreen(t, "the smaller screen", func(rows []string) bool { return len(rows) == 12 && shows("old session 199")(rows) })
	for _, row := range got {
		if len([]rune(row)) > 60 {
			t.Errorf("a row is too wide: %q", row)
		}
	}
	b.typeKeys(t, "n:session 077")
	b.waitScreen(t, "the one found", shows("old session 077"))
}

func TestTheViewRingsOncePerChange(t *testing.T) {
	t.Parallel()
	for _, bell := range []bool{true, false} {
		t.Run(fmt.Sprint(bell), func(t *testing.T) {
			t.Parallel()
			b := openBoard(t, 90, 24, func(o *AgentViewOptions) { o.Bell = bell }, boardRows()...)
			rings := func() int {
				// The titles end in the same byte.
				return strings.Count(b.buf.String(), "\a") - strings.Count(b.buf.String(), "\x1b]2;")
			}
			b.waitScreen(t, "the rows", shows("api client retries"))
			b.change("w1", func(r *SessionRow) { r.State, r.Since, r.Summary = "needs_input", time.Now(), "Which color?" })
			b.waitScreen(t, "the change", shows("Which color?"))
			b.change("w1", func(r *SessionRow) { r.Summary = "Which color, really?" })
			b.waitScreen(t, "another text", shows("really?"))
			time.Sleep(2 * agentViewRefresh)
			if got := rings(); got != map[bool]int{true: 1, false: 0}[bell] {
				t.Errorf("the bell rang %d times", got)
			}
			if !strings.Contains(b.buf.String(), titleANSI("2 need you · kode agents")) {
				t.Error("the title does not say how many wait")
			}
			b.typeKeys(t, "\x1b")
			b.leave(t)
			if !strings.HasSuffix(strings.TrimRight(b.buf.String(), "\x00"), restoreTitleANSI) && !strings.Contains(b.buf.String(), restoreTitleANSI) {
				t.Error("the title is not put back")
			}
		})
	}
}

// The line under the box has room for one line: what a shell would get below it is not half shown.
func TestTheListSaysOneLineOfASession(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, func(o *AgentViewOptions) {
		o.Open = func(context.Context, string) (string, error) {
			return "your phone still opens it\nkode attach q1 does, too", nil
		}
	}, boardRows()...)
	b.typeKeys(t, "\r")
	rows := b.waitScreen(t, "what it says", shows("your phone still opens it"))
	if shows("kode attach")(rows) {
		t.Errorf("more than a line:\n%s", strings.Join(rows, "\n"))
	}
	b.typeKeys(t, "\x1b")
	b.leave(t)
}

// What tells two sessions of one name apart stays where the name has to be cut.
func TestTheListShowsWhichOfTwoSessionsItIs(t *testing.T) {
	t.Parallel()
	v := &agentView{now: time.Now}
	for name, want := range map[string]string{
		"keep the cart free of negative counts · 23:45": "keep the cart … · 23:45",
		"keep the cart free of negative counts":         "keep the cart free of …",
		"short · 23:45":                                 "short · 23:45",
	} {
		if line := v.rowLine(NewStyles(false), SessionRow{Name: name, Running: true}, 0, 23, 80); !strings.Contains(line, " "+want) {
			t.Errorf("%q, want %q", line, want)
		}
	}
}

// Who leaves kode in a session that was opened from the list is not led back to it.
func TestTheListEndsWithTheSessionThatTheUserQuits(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, func(o *AgentViewOptions) {
		o.Open = func(context.Context, string) (string, error) { return "", io.EOF }
	}, boardRows()...)
	b.typeKeys(t, "\r")
	b.leave(t)
}

func TestEscClosesOneThingAtATime(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 24, nil, boardRows()...)
	b.typeKeys(t, " reply text")
	b.waitScreen(t, "the panel", shows("enter to send"))
	b.typeKeys(t, "\x1b")
	b.waitScreen(t, "the empty box", shows("a number, or an answer"))
	b.typeKeys(t, "\x1b")
	b.waitScreen(t, "the list", shows("describe a task"))
	b.typeKeys(t, "?")
	b.waitScreen(t, "the keys", shows("group by state or by directory"))
	b.typeKeys(t, "\x1b")
	b.waitGone(t, "group by state or by directory")
	b.typeKeys(t, "\x1b")
	b.leave(t)
}

func TestTextOfASessionCannotDrawOnTheTerminal(t *testing.T) {
	t.Parallel()
	evil := "\x1b]0;owned\x07\x1b[2J\u202eevil"
	b := openBoard(t, 100, 24, nil, SessionRow{ID: evil, Name: evil, State: "needs_input", Summary: evil, Since: time.Now(), Dir: evil, Model: evil,
		Usage: evil, QuestionID: "x", Questions: []AskQuestion{{Question: evil, Options: []AskOption{{Label: evil, Description: evil}}}}, Facts: []string{evil}})
	b.typeKeys(t, " ")
	b.waitScreen(t, "the panel", shows("needs you · now"))
	if out := b.buf.String(); strings.Contains(out, "\x1b]0;owned") || strings.Contains(out, "\u202e") {
		t.Error("control characters of a session reached the terminal")
	}
}

func TestAFailedStartKeepsTheText(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 90, 20, func(o *AgentViewOptions) {
		o.Dispatch = func(context.Context, string, []llm.Image) (string, string, error) {
			return "", "", errors.New("the disk is full")
		}
	})
	b.typeKeys(t, "a long task\r")
	b.waitScreen(t, "why", shows("the disk is full"))
	b.waitScreen(t, "the text", shows("❯ a long task"))
}

// The panel is about one session. When that leaves the list, what the user typed
// for it goes nowhere else.
func TestAReplyGoesToNoOtherSession(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 100, 30, nil, boardRows()...)
	b.change("q1", func(r *SessionRow) { r.QuestionID, r.Questions, r.Summary = "", nil, "limit reached" })
	b.waitScreen(t, "the change", shows("limit reached"))
	b.typeKeys(t, " yes, delete the old table")
	b.waitScreen(t, "the reply", shows("yes, delete the old table"))
	b.mu.Lock()
	b.rows = slices.DeleteFunc(b.rows, func(r SessionRow) bool { return r.ID == "q1" })
	b.mu.Unlock()
	b.waitScreen(t, "the word that it is gone", shows("api client retries is not on the list any more"))
	b.typeKeys(t, "\r")
	b.settle(t)
	time.Sleep(100 * time.Millisecond)
	b.mu.Lock()
	if len(b.did) != 0 {
		t.Errorf("it did %q", b.did)
	}
	b.mu.Unlock()
	b.waitScreen(t, "the text", shows("yes, delete the old table"))
	b.typeKeys(t, "\x15\x1b")
	b.waitScreen(t, "the list", func(rows []string) bool {
		return !shows("not on the list any more")(rows) && shows("❯ * dark mode toggle")(rows)
	})
}

// The hint under the panel names what ctrl+x does to the session it is about:
// it stops one that runs, and takes one that has ended off the list.
func TestThePanelHintNamesWhatCtrlXDoes(t *testing.T) {
	t.Parallel()
	b := openBoard(t, 110, 24, nil, boardRows()...)
	b.typeKeys(t, " ")
	got := b.waitScreen(t, "the panel over one that runs", shows("space to close"))
	if line := got[at(t, got, "ctrl+x")]; !strings.Contains(line, "ctrl+x to stop") {
		t.Errorf("over a session that runs the hint says %q", line)
	}
	b.typeKeys(t, "\x1b[B\x1b[B\x1b[B") // to the completed one
	got = b.waitScreen(t, "the panel over one that has ended", shows("reply to cli flag docs"))
	if line := got[at(t, got, "ctrl+x")]; !strings.Contains(line, "ctrl+x to remove") {
		t.Errorf("over a session that has ended the hint says %q", line)
	}
}

// A name is cut only when its line has no room left, and what stands on the right stays.
func TestANameGetsTheRoomThatIsLeft(t *testing.T) {
	t.Parallel()
	name := "the cart does not notice a negative amount of goods"
	row := SessionRow{ID: "a", Name: name, State: "working", Since: time.Now(), Summary: "go test ./cart", Dir: "~/web", Model: "test-model", Usage: "1.2k", Running: true}
	shown := func(change func(r *SessionRow)) string {
		r := row
		change(&r)
		b := openBoard(t, 120, 24, nil, r)
		got := b.waitScreen(t, "the row", shows("the cart does not"))
		b.typeKeys(t, "\x1b")
		b.leave(t)
		return got[at(t, got, "the cart does not")]
	}
	if line := shown(func(*SessionRow) {}); !strings.Contains(line, name+"  go test ./cart") || !strings.Contains(line, "test-model · 1.2k · now") {
		t.Errorf("with a short summary:\n%s", line)
	}
	if line := shown(func(r *SessionRow) { r.Summary = strings.Repeat("so much to say ", 9) }); strings.Contains(line, name) || !strings.Contains(line, "so much to say so much to say") {
		t.Errorf("with a long summary:\n%s", line)
	}
}

// The columns on the right of a row stay in place while the age in the last
// one grows from one width to the next: 9m, 10m, 1h.
func TestTheRightColumnsStayPutAsTheAgeGrows(t *testing.T) {
	t.Parallel()
	now := time.Now()
	row := func(id string, age time.Duration) SessionRow {
		return SessionRow{ID: id, Name: "same name", State: "working", Since: now.Add(-age),
			Summary: "same summary", Dir: "~/web", Model: "test-model", Usage: "1.2k", Running: true}
	}
	b := openBoard(t, 120, 24, nil, row("a", 9*time.Minute), row("b", 10*time.Minute), row("c", time.Hour))
	got := b.waitScreen(t, "the three rows", func(rows []string) bool {
		n := 0
		for _, r := range rows {
			if strings.Contains(r, "same summary") {
				n++
			}
		}
		return n == 3
	})
	var cols [][3]int // the column where usage, model and directory begin in each row
	for _, line := range got {
		if !strings.Contains(line, "same summary") {
			continue
		}
		var pos [3]int
		for i, field := range []string{"1.2k", "test-model", "~/web"} {
			pos[i] = visibleWidth(line[:strings.Index(line, field)])
		}
		cols = append(cols, pos)
	}
	if len(cols) != 3 {
		t.Fatalf("found %d rows:\n%s", len(cols), strings.Join(got, "\n"))
	}
	for _, c := range cols[1:] {
		if c != cols[0] {
			t.Errorf("the columns moved as the age changed length: %v, rows:\n%s", cols, strings.Join(got, "\n"))
			break
		}
	}
	b.typeKeys(t, "\x1b")
	b.settle(t)
	b.typeKeys(t, "\x1b")
	b.leave(t)
}
