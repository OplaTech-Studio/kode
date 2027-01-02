package ui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAQuestionThatNobodyAnswersIsRefused(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 24)
	wait := time.Duration(0)
	r.p.wait = func(context.Context) time.Duration { return wait }
	ask := func(ctx context.Context) (ApprovalResult, error) {
		return r.p.ApproveShell(ctx, ShellPrompt{Command: "curl https://example.com", Reason: "it needs the network"})
	}
	type answer struct {
		res ApprovalResult
		err error
	}
	later := func() <-chan answer {
		ch := make(chan answer, 1)
		go func() { res, err := ask(r.ctx); ch <- answer{res, err} }()
		return ch
	}

	// Without a limit a question waits.
	ch := later()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	select {
	case got := <-ch:
		t.Fatalf("answered by itself: %+v", got)
	case <-time.After(60 * time.Millisecond):
	}
	r.typeKeys(t, "1")
	if got := <-ch; !got.res.Approved || got.err != nil {
		t.Fatalf("a yes gave %+v", got)
	}

	wait = 40 * time.Millisecond
	res, err := ask(r.ctx)
	if err != nil || res.Approved || !strings.Contains(res.Feedback, "the user is away") {
		t.Errorf("nobody answered, and the model gets %+v, %v", res, err)
	}
	r.waitScreen(t, "no question any more", func(rows []string) bool { return !shows("Do you want to proceed?")(rows) })

	// From now on nothing is shown and nothing waits.
	wait = time.Hour
	if res, err = ask(r.ctx); err != nil || res.Approved || res.Feedback == "" {
		t.Errorf("the next question gives %+v, %v", res, err)
	}
	outside := ExternalReadPrompt{TargetPath: "/x/y", Directory: "/x"}
	if scope, err := r.p.ApproveExternalRead(r.ctx, outside); scope != ReadDenied || !errors.Is(err, ReadRefusal(NobodyAnswered)) {
		t.Errorf("a read outside gives %v, %v", scope, err)
	}
	// A judge has the last word about it, and nobody is asked.
	for verdict, want := range map[ApprovalResult]ReadScope{{Approved: true}: ReadFileOnly, {Feedback: "it is private"}: ReadDenied} {
		r.p.judge = func(context.Context, Request) (ApprovalResult, bool) { return verdict, true }
		scope, err := r.p.ApproveExternalRead(r.ctx, outside)
		if refused, _ := errors.AsType[ReadRefusal](err); scope != want || string(refused) != verdict.Feedback {
			t.Errorf("the judge says %+v, and the read gives %v, %v", verdict, scope, err)
		}
	}
	r.p.judge = nil
	if res, err := r.p.AskUser(r.ctx, AskPrompt{Questions: []AskQuestion{{Question: "A or B?", Options: []AskOption{{Label: "A"}, {Label: "B"}}}}}); err != nil || !res.Away || !res.Cancelled {
		t.Errorf("a question of the model gives %+v, %v", res, err)
	}

	if res, err := r.p.ApproveDebug(r.ctx, DebugTrustPrompt{Adapter: "delve"}); err != nil || res.Approved || res.Feedback == "" {
		t.Errorf("the trust in a debugger gives %+v, %v", res, err)
	}
	if ok, err := r.p.ApproveLanguageServers(r.ctx, LanguageServerPrompt{Server: "gopls"}); ok || err != nil {
		t.Errorf("the trust in a language server gives %v, %v", ok, err)
	}

	if dec, err := r.p.ViewArtifact(r.ctx, newFakeArtifact("plan", samplePlan), true); err != nil || dec.Action != ArtifactUnanswered {
		t.Errorf("a plan gives %+v, %v", dec, err)
	}

	// A key says that the user is back.
	r.typeKeys(t, "x\x7f")
	r.settle(t)
	ch = later()
	r.waitScreen(t, "the question for the user who is back", shows("Do you want to proceed?"))
	r.typeKeys(t, "2")
	r.waitScreen(t, "the note", shows("Tell kode what to do differently"))
	r.typeKeys(t, "\x1b\x1b[99~")
	if got := <-ch; got.res.Approved || got.res.Feedback != "" || got.err != nil {
		t.Errorf("a no gives %+v", got)
	}

	// The end of the turn is not a missing answer.
	ctx, cancel := context.WithCancel(r.ctx)
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := ask(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled turn gives %v", err)
	}
}

// Somebody who reads or types is there, however long it takes.
func TestEveryKeyGivesTheQuestionItsTimeAgain(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 24)
	r.p.wait = func(context.Context) time.Duration { return 400 * time.Millisecond }
	ch := make(chan ApprovalResult, 1)
	go func() { res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"}); ch <- res }()
	r.waitScreen(t, "the question", shows("Do you want to proceed?"))
	for range 6 {
		time.Sleep(100 * time.Millisecond)
		r.typeKeys(t, "\x1b[B")
	}
	select {
	case res := <-ch:
		t.Fatalf("refused under the hands of the user: %+v", res)
	default:
	}
	r.typeKeys(t, "1")
	if res := <-ch; !res.Approved {
		t.Errorf("the yes gave %+v", res)
	}
}

// A judge that is out of reach while the user sleeps is asked until it answers: the question was refused
// for that, and the quota was back a minute later. What nobody has decided in the end is told.
func TestAJudgeOutOfReachIsAskedAgain(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 90, 24)
	r.p.wait = func(context.Context) time.Duration { return 30 * time.Millisecond }
	var told []string
	r.p.unanswered = func(_ context.Context, req Request) { told = append(told, req.Action) }
	asked, pauses := 0, 0
	away := ApprovalResult{Feedback: "the second model did not answer", Later: true}
	r.p.judge = func(context.Context, Request) (ApprovalResult, bool) {
		if asked++; asked < 3 {
			return away, false
		}
		return ApprovalResult{Approved: true}, true
	}
	waiting, most := 0, 0
	waits := func() func() {
		waiting++
		most = max(most, waiting)
		return func() { waiting-- }
	}
	r.p.judgeAgain = func(context.Context) (func(), error) { pauses++; return waits(), nil }
	ask := func(command string) (ApprovalResult, error) {
		return r.p.ApproveShell(r.ctx, ShellPrompt{Command: command, Reason: "it needs the network"})
	}
	if res, err := ask("curl https://a.example"); err != nil || !res.Approved || asked != 3 || pauses != 2 || told != nil {
		t.Errorf("%+v, %v after %d questions to the judge and %d pauses, told %q", res, err, asked, pauses, told)
	}
	stop := errors.New("the turn was stopped")
	r.p.judgeAgain = func(context.Context) (func(), error) { return waits(), stop }
	if asked = 0; !errors.Is(second(ask("curl https://b.example")), stop) || told != nil {
		t.Errorf("a turn that is stopped meanwhile goes on, told %q", told)
	}
	if waiting != 0 || most != 2 {
		t.Errorf("%d waits are not over, and a pause begins with %d, not before the last one is over", waiting, most)
	}
	away.Later = false
	asked = 0
	if res, err := ask("curl https://c.example"); err != nil || res.Feedback != NobodyAnswered || !slices.Equal(told, []string{"curl https://c.example"}) {
		t.Errorf("without a judge: %+v, %v, told %q", res, err, told)
	}
}

func second(_ ApprovalResult, err error) error { return err }
