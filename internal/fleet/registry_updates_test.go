package fleet

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// Every field a later process reads back is written through its setter and
// seen again on the session.
func TestStoreUpdatesSessionPlaceAndSettings(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")

	found, ok, err := s.OfTranscript(ctx, "transcript-a1")
	if err != nil || !ok || found.ID != "a1" {
		t.Errorf("OfTranscript = %+v, %v, %v; want a1", found, ok, err)
	}
	if _, ok, err := s.OfTranscript(ctx, "no-such-transcript"); err != nil || ok {
		t.Errorf("OfTranscript of an unknown transcript = %v, %v", ok, err)
	}
	limits := Limits{Steps: 12, InputTokens: 345, OutputTokens: 67, CostUSD: 1.5}
	if err := s.SetLimits(ctx, "a1", limits); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTranscript(ctx, "a1", "new-transcript"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlace(ctx, "a1", "/work/a1", "/work/a1-wt", "feature/x"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSettings(ctx, "a1", "openai", "gpt-x", "high", "acceptEdits"); err != nil {
		t.Fatal(err)
	}
	got := find(t, s, "a1")
	if got.SessionID != "new-transcript" || got.CWD != "/work/a1" || got.Worktree != "/work/a1-wt" || got.Branch != "feature/x" {
		t.Errorf("transcript/place = %+v", got)
	}
	if got.Provider != "openai" || got.Model != "gpt-x" || got.Effort != "high" || got.Mode != "acceptEdits" {
		t.Errorf("settings = %+v", got)
	}
	if got.Limits.Steps != 12 || got.Limits.InputTokens != 345 || got.Limits.OutputTokens != 67 || got.Limits.CostUSD != 1.5 {
		t.Errorf("limits = %+v", got.Limits)
	}
}

func TestStoreUpdatesLaunchAndRejectsMissingSessions(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")
	addSession(t, s, "a2", "two", "do it too")

	launch := json.RawMessage(`{"resume":"new-transcript"}`)
	if err := s.SetLaunch(ctx, "a1", launch, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Launched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if started := find(t, s, "a1"); started.Started.IsZero() {
		t.Error("Launched did not note a start time")
	}
	if err := s.NotLaunched(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	got := find(t, s, "a1")
	if string(got.Launch) != string(launch) || !got.Unwatched || !got.Started.IsZero() {
		t.Errorf("launch = %s unwatched=%v started=%v", got.Launch, got.Unwatched, got.Started)
	}
	if err := s.Swap(ctx, "a1", "a2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Swap(ctx, "missing", "a1"); err == nil {
		t.Error("Swap with a missing session returned no error")
	}
	if err := s.Rename(ctx, "missing", "new name"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Rename of a missing session = %v, want ErrNotFound", err)
	}
}

// Stopping a session from outside notes it on one without a live process, in a turn or
// waiting, and leaves alone one whose own process is up.
func TestWorkStoppedMarksOnlyAPausedSessionWithoutAProcess(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")
	for _, last := range []Report{{State: Working, InTurn: true, Summary: "working"}, {State: Working, Summary: "looks again at 15:04: the build"},
		{State: NeedsInput, Waiting: WaitPermission, Summary: "an agent beside it asks"},
		{State: NeedsInput, Waiting: WaitBlocked, Summary: "blocked: one task of its team"}} {
		if err := errors.Join(s.Publish(ctx, "a1", last), s.WorkStopped(ctx, "a1")); err != nil {
			t.Fatal(err)
		}
		if got := find(t, s, "a1"); got.InTurn || got.State != Stopped || got.Summary != "stopped by you" {
			t.Errorf("after WorkStopped = %+v", got)
		}
	}

	release := hold(t, s, "a1")
	defer release()
	if err := s.Publish(ctx, "a1", Report{State: Working, InTurn: true, Summary: "working"}); err != nil {
		t.Fatal(err)
	}
	if err := s.WorkStopped(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if got := find(t, s, "a1"); !got.InTurn {
		t.Errorf("WorkStopped touched a session with a live process: %+v", got)
	}
}

// Whoever sent an answer hears that it counts, so reading it does not take it yet.
func TestAnAnswerThatWasReadIsNotTaken(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	addSession(t, s, "a1", "one", "do it")
	question := &Question{ID: "q1", Parts: []QuestionPart{{Text: "Which?"}}}
	if err := errors.Join(s.Publish(t.Context(), "a1", Report{State: NeedsInput, Waiting: WaitQuestion, InTurn: true, Question: question}),
		s.Send(t.Context(), "a1", Message{Text: "this one", QuestionID: "q1"})); err != nil {
		t.Fatal(err)
	}
	if text, ok, err := s.Answer(t.Context(), "a1", "q1"); !ok || err != nil || text != "this one" {
		t.Errorf("Answer = %q, %v, %v", text, ok, err)
	}
	if arrived, err := s.AnswerArrived(t.Context(), "a1", "q1"); err != nil || arrived {
		t.Errorf("AnswerArrived once it was read = %v, %v; want false", arrived, err)
	}
	if _, ok, err := s.Answer(t.Context(), "a1", "q2"); ok || err != nil {
		t.Errorf("an answer to another question: %v, %v", ok, err)
	}
}

// The inbox tells whether a question was answered, drops an answer the session
// did not use, takes back an unsent message and counts what waits.
func TestInboxAnswersAndWaitingCount(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "do it")
	if _, ok, err := s.Take(ctx, "a1", "", 0); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := s.Publish(ctx, "a1", Report{State: NeedsInput, Waiting: WaitQuestion, InTurn: true,
		Question: &Question{ID: "q1", Parts: []QuestionPart{{Text: "Which?"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "a1", Message{Text: "the answer", QuestionID: "q1"}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Waiting(ctx, "a1"); err != nil || n != 1 {
		t.Errorf("Waiting = %d, %v; want 1", n, err)
	}
	if arrived, err := s.AnswerArrived(ctx, "a1", "q1"); err != nil || arrived {
		t.Errorf("AnswerArrived before taking = %v, %v; want false", arrived, err)
	}
	if _, ok, err := s.Take(ctx, "a1", "q1", 1); !ok || err != nil {
		t.Fatalf("Take answer = %v, %v", ok, err)
	}
	if arrived, err := s.AnswerArrived(ctx, "a1", "q1"); err != nil || !arrived {
		t.Errorf("AnswerArrived after taking = %v, %v; want true", arrived, err)
	}
	if _, err := s.AnswerArrived(ctx, "a1", "no-such-question"); !errors.Is(err, ErrAnswered) {
		t.Errorf("AnswerArrived of an unknown question = %v, want ErrAnswered", err)
	}
	if err := s.DropAnswer(ctx, "a1", "q1"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Waiting(ctx, "a1"); err != nil || n != 0 {
		t.Errorf("Waiting after DropAnswer = %d, %v; want 0", n, err)
	}
	if err := s.DropAnswer(ctx, "a1", "q1"); err != nil {
		t.Errorf("second DropAnswer = %v", err)
	}

	first := Message{Text: "first note"}
	if err := s.Send(ctx, "a1", first); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, "a1", Message{Text: "second note"}); err != nil {
		t.Fatal(err)
	}
	if back, err := s.TakeBack(ctx, "a1", first); err != nil || !back {
		t.Fatal(back, err)
	}
	if n, err := s.Waiting(ctx, "a1"); err != nil || n != 1 {
		t.Errorf("Waiting after TakeBack = %d, %v; want 1", n, err)
	}
	left, ok, err := s.Take(ctx, "a1", "", 2)
	if err != nil || !ok || left.Text != "second note" {
		t.Errorf("left after TakeBack = %+v, %v, %v; want the second note", left, ok, err)
	}
	for _, m := range []Message{first, {Text: "second note"}} {
		if back, err := s.TakeBack(ctx, "a1", m); err != nil || back {
			t.Errorf("TakeBack of %q, which is not there or taken = %v, %v", m.Text, back, err)
		}
	}
}

func TestTerminalNudgeAndPasteEndTypeKeys(t *testing.T) {
	t.Parallel()
	term := NewTerminal()
	if !term.IsTerminal() {
		t.Error("IsTerminal = false")
	}
	if cols, rows, err := term.Size(); err != nil || cols != 100 || rows != 30 {
		t.Errorf("Size = %d, %d, %v; want 100x30", cols, rows, err)
	}
	term.Nudge()
	term.EndPaste()
	buf := make([]byte, 64)
	n, err := term.Read(buf)
	if err != nil || string(buf[:n]) != "\x1b[99~\x1b[201~" {
		t.Errorf("typed keys = %q, %v; want the nudge then the paste end", buf[:n], err)
	}
	term.Close()
}

// Plain text goes into a running turn, also when it begins with a path. A command does not, and
// holds up what was sent after it.
func TestOnlyPlainTextGoesIntoARunningTurn(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "begin")
	for _, text := range []string{"/tmp/x fails", "/compact", "and then"} {
		if err := s.Send(ctx, "a1", Message{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	got := []string{}
	for range 4 {
		if text, ok, err := s.TakeText(ctx, "a1", 0); err != nil {
			t.Fatal(err)
		} else if ok {
			got = append(got, text)
		}
	}
	if want := []string{"begin", "/tmp/x fails"}; !slices.Equal(got, want) {
		t.Errorf("the turn reads %q, want %q", got, want)
	}
}

// A command that a session answers beside its turn is taken from behind what waits, once.
func TestACommandIsTakenFromBehindWhatWaits(t *testing.T) {
	t.Parallel()
	s := openStores(t, 1)[0]
	ctx := t.Context()
	addSession(t, s, "a1", "one", "begin")
	for _, text := range []string{"/compact", "/tmp/x fails", "/goal stop", "/goal stop now"} {
		if err := s.Send(ctx, "a1", Message{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	is := func(text string) bool { return text != "/compact" }
	for _, want := range []string{"/goal stop", "/goal stop now", ""} {
		if text, ok, err := s.TakeCommand(ctx, "a1", is); err != nil || ok != (want != "") || ok && text != want {
			t.Errorf("taken: %q, %v, %v; want %q", text, ok, err, want)
		}
	}
	if err := s.Recover(ctx, "a1", 0); err != nil {
		t.Fatal(err)
	}
	if left, err := s.Pending(ctx, "a1"); err != nil || !slices.Equal(left, []string{"begin", "/compact", "/tmp/x fails"}) {
		t.Errorf("left: %q, %v", left, err)
	}
}
