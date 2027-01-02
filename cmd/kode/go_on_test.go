package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// The mail that began a turn begins no other when that turn breaks off, and the team waits.
func TestATurnThatNobodyTypedGoesOnAfterAnError(t *testing.T) {
	t.Parallel()
	a, open, said := &app{}, "one", 0
	g := &goOn{app: a, session: func() string { return open }, ready: make(chan struct{}, 1), retries: []time.Duration{30 * time.Millisecond, 40 * time.Millisecond}, say: func(string, error, time.Time) { said++ }}
	overloaded := errors.New("HTTP 500: overloaded")
	broken := func(err error) {
		g.mine = true
		g.turnFailed(err)
	}
	waits := func() bool { return a.agentsAtWork() && len(a.staysHere(false)) == 1 }

	g.turnFailed(overloaded) // one of the user, who sees it
	if g.next != "" || said != 0 || waits() {
		t.Fatalf("a turn that the user typed is sent again: %+v", g)
	}
	for range g.retries {
		if broken(overloaded); !waits() || a.loopStatus.Load() != nil {
			t.Error("the computer or the session may go to sleep while it waits, or no /goal may begin")
		}
		if g.due != g.due.Round(0) {
			t.Error("it goes by the clock that stands still while the computer sleeps")
		}
		if _, ok := g.Take(); ok {
			t.Error("it does not wait")
		}
		<-g.Ready()
		line, ok := g.Take()
		if !ok || !line.fromTeam || !strings.Contains(line.text, "HTTP 500: overloaded") || ui.TypedText(line.text) != "" || a.agentsAtWork() || len(a.staysHere(false)) != 0 {
			t.Fatalf("after the wait: %+v, %v", line, ok)
		}
	}

	// What comes first takes it along, and goes on with it when that breaks off as well.
	g.drop()
	broken(overloaded)
	if text := g.before("what is this?"); !strings.HasSuffix(text, "\n\nwhat is this?") || !strings.Contains(text, "HTTP 500: overloaded") || !g.mine || waits() {
		t.Errorf("the message of the user goes without it: %q", text)
	}
	if text := g.before("and this?"); text != "and this?" {
		t.Errorf("told twice: %q", text)
	}

	g.drop()
	broken(overloaded)
	open = "two" // the user has opened another conversation
	if text := g.before("hello"); text != "hello" || waits() {
		t.Errorf("it goes on in another conversation: %q", text)
	}
	for _, end := range []error{context.Canceled, errTimeLimit, llm.ErrSpendCap} {
		if broken(end); g.next != "" || waits() {
			t.Errorf("it goes on after %v", end)
		}
	}
	broken(overloaded)
	if !g.drop() || g.drop() || waits() {
		t.Error("the user cannot end it")
	}
}

// A task that the user has typed goes on when it had begun, and until they say otherwise. Who
// gets no answer at all sits there and sends the message again.
func TestWorkThatBrokeOffGoesOn(t *testing.T) {
	t.Parallel()
	srv := newFakeSSEServer(t, func(request, _ int) []string {
		if request == 2 {
			return []string{sseToolCallFrame("c1", "read_file", map[string]any{"path": "a.txt"}), "data: [DONE]"}
		}
		return []string{`data: {"error":{"message":"The model is overloaded"}}`}
	})
	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("hello\r")
	waitForOutput(t, out, "The model is overloaded")
	send("read a.txt\r")
	waitForOutput(t, out, ", and with your next message at once")
	waitForOutput(t, out, "goes on at ") // in the footer
	send("\x03")
	waitForOutput(t, out, goOnDropped)
	end()
	if n := strings.Count(out.String(), "it goes on at"); n != 1 {
		t.Errorf("it goes on after %d turns, want one", n)
	}
}

// After a rewind nothing takes up the work again that the user has just taken back.
func TestARewindEndsWhatWasToGoOn(t *testing.T) {
	t.Parallel()
	a, active := &app{LLMRouter: &llm.Router{}}, &activeSession{id: "one"}
	var said []string
	say := func(line string) { said = append(said, line) }
	r := &repl{
		editor: ui.NewEditor(ui.EditorOptions{In: strings.NewReader(""), Out: io.Discard, Styles: ui.NewStyles(true)}),
		goOn:   &goOn{app: a, session: active.currentID, ready: make(chan struct{}, 1), retries: []time.Duration{time.Hour}, say: func(string, error, time.Time) { /* it says when it goes on */ }},
		goal:   &goalLoop{pin: noPin, app: a, active: active, sessionID: "one", goal: "g", most: 9, began: time.Now(), ready: make(chan struct{}, 1), retries: []time.Duration{time.Hour}, say: say},
	}
	overloaded := errors.New("HTTP 500: overloaded")
	r.goOn.mine = true
	r.goOn.turnFailed(overloaded)
	r.goal.turnFailed(overloaded)
	if r.goOn.next == "" || r.goal.goal == "" || a.goesOn.Load() == nil {
		t.Fatal("nothing waits, so this shows nothing")
	}
	said = nil
	r.showRewound("the first message", nil)
	if text := r.goOn.before("another"); text != "another" || r.goal.goal != "" || a.goesOn.Load() != nil {
		t.Errorf("the next message goes out as %q, and the goal is %q", text, r.goal.goal)
	}
	if len(said) != 1 || !strings.Contains(said[0], goalStopped) {
		t.Errorf("the user hears %q", said)
	}
}

// A turn that nobody typed goes on however often it breaks off, and whatever the provider says.
func TestATurnThatNobodyTypedNeverGivesUp(t *testing.T) {
	t.Parallel()
	a := &app{}
	g := &goOn{app: a, session: func() string { return "one" }, ready: make(chan struct{}, 1), retries: []time.Duration{time.Hour}, say: func(string, error, time.Time) { /* it says when it goes on */ }}
	for range 20 {
		g.mine = true
		if g.turnFailed(errors.New("HTTP 500: overloaded")); g.next == "" || a.goesOn.Load() == nil {
			t.Fatal("it gives up")
		}
	}
	g.retries = llm.LaterTries
	g.drop()
	g.mine = true
	g.turnFailed(llm.NewAPIError(&httpclient.StatusError{StatusCode: 401}, "m"))
	if wait := time.Until(g.due); g.next == "" || wait < 14*time.Minute || wait > 15*time.Minute {
		t.Errorf("a key that was refused is tried again in %s", wait)
	}
}

// Nobody sits at a session in the background: a message goes on there although it got no
// answer at all, and the list says when and why.
func TestAMessageToTheBackgroundGoesOnAfterAnError(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"Invalid API key"}}`, http.StatusUnauthorized)
	}))
	t.Cleanup(refuses.Close)
	path := filepath.Join(r.home, "config.yaml")
	raw, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(path, []byte(strings.ReplaceAll(string(raw), r.model.URL, refuses.URL)), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	r.wait(r.start("look at it"), "going on later", func(row fleet.Session) bool {
		return row.State == fleet.Working && strings.HasPrefix(row.Summary, "goes on at ") && strings.HasSuffix(row.Summary, "API 401: Invalid API key")
	})
}

// Who reads it later, or on the phone, sees what happened and a time that stays true.
func TestWhatIsSaidOfATurnThatGoesOn(t *testing.T) {
	t.Parallel()
	here, elsewhere := "", ""
	g := &goalLoop{say: func(line string) { here = line }, tell: func(line, state string) { elsewhere = line + state }}
	g.goesOnAt("it", errors.New("API 429: You have used up the quota"), time.Date(2027, 1, 2, 17, 48, 0, 0, time.Local))
	if want := "it goes on at 17:48, and with your next message at once; it tries until that works, at least once an hour · /goal stop ends that, also without a goal"; here != want || elsewhere != "API 429: You have used up the quota"+notePaused {
		t.Errorf("the terminal says %q, and the page %q", here, elsewhere)
	}
}
