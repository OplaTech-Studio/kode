package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// TestAWaitForTheProviderSaysWhy: the status line names the reason in words.
func TestAWaitForTheProviderSaysWhy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&httpclient.StatusError{StatusCode: 529}, "the provider is overloaded (HTTP 529)"},
		{&httpclient.StatusError{StatusCode: 503}, "the provider is overloaded (HTTP 503)"},
		{&httpclient.StatusError{StatusCode: 429}, "the provider had too many requests (HTTP 429)"},
		{&httpclient.StatusError{StatusCode: 500}, "the provider has a fault (HTTP 500)"},
		{io.ErrUnexpectedEOF, "the answer broke off"},
		{&url.Error{Op: "Post", URL: "http://127.0.0.1:19999/v1", Err: errors.New("dial tcp: connect: connection refused")}, "cannot reach 127.0.0.1:19999 (connection refused)"},
		{errors.New("dial tcp: something"), "no answer from the provider"},
	} {
		if got := retryReason(tc.err); got != tc.want {
			t.Errorf("%v is shown as %q, want %q", tc.err, got, tc.want)
		}
	}
}

// TestEscInAWaitKeepsTheReason: whoever stops the wait for a provider still reads what
// was wrong and what helps, and reads nothing of a wait that an answer has ended.
func TestEscInAWaitKeepsTheReason(t *testing.T) {
	t.Parallel()
	limited := &httpclient.StatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"message":"Rate limit reached for requests"}}`}
	for _, answered := range []bool{false, true} {
		var out bytes.Buffer
		r := &repl{renderer: ui.NewRenderer(&out, ui.NewStyles(true)), editor: ui.NewEditor(ui.EditorOptions{})}
		r.activity = ui.NewActivity(r.renderer, false, nil)
		var waits []bool // what a goal is told
		streams := &turnStreams{renderer: r.renderer, activity: r.activity, waits: func(yes bool) { waits = append(waits, yes) }}
		retryNotice(r.activity, streams, nil, func(time.Duration) bool { return false })(llm.Retry{Attempt: 2, Most: 10, Err: limited})
		if answered {
			if err := errors.Join(streams.writeDelta(llm.StreamEvent{TextDelta: "hel"}), streams.writeDelta(llm.StreamEvent{TextDelta: "lo"})); err != nil {
				t.Fatal(err)
			}
		}
		if want := []bool{true, false}[:map[bool]int{false: 1, true: 2}[answered]]; !slices.Equal(waits, want) {
			t.Errorf("with an answer: %t, the goal hears %v", answered, waits)
		}
		r.showTurnError(t.Context(), context.Canceled, streams.failure(), false)
		got := strings.Join(strings.Fields(out.String()), " ")
		const why = "✗ API 429: Rate limit reached for requests the provider could not take the request — try again in a while"
		if strings.Contains(got, why) == answered || !strings.HasSuffix(got, "interrupted · type what kode should do instead") {
			t.Errorf("with an answer: %t, the end of the turn reads %q", answered, got)
		}
	}
}

// TestAnErrorSaysWhatToDo: every way in which no answer comes names what happened in
// words and a command or key that helps.
func TestAnErrorSaysWhatToDo(t *testing.T) {
	t.Parallel()
	refused := func(address string) error {
		return &url.Error{Op: "Post", URL: address, Err: errors.New("dial tcp: connect: connection refused")}
	}
	for _, tc := range []struct {
		err  error
		says string
		hint []string
	}{
		{&llm.APIError{StatusCode: 529}, "API 529", []string{"try again in a while", "/model"}},
		{&llm.APIError{StatusCode: 429}, "API 429", []string{"try again in a while", "/model"}},
		{&llm.APIError{StatusCode: 500, Message: "upstream exploded"}, "API 500: upstream exploded", []string{"the fault is at the provider", "try again in a while", "/model"}},
		{&llm.APIError{StatusCode: 502}, "API 502", []string{"the fault is at the provider"}},
		{&llm.APIError{StatusCode: 402}, "API 402", []string{"no credit left"}},
		{llm.NewAPIError(&httpclient.StatusError{StatusCode: 429, Body: `{"error":{"code":"credit_balance_exhausted","message":"Credit balance exhausted"}}`}, "m"), "API 429: Credit balance exhausted", []string{"no credit left", "/model"}},
		{llm.NewAPIError(&httpclient.StatusError{StatusCode: 429, Body: `{"error":{"code":"organization_spend_limit_exceeded","message":"Spend limit reached"}}`}, "m"), "API 429: Spend limit reached", []string{"no credit left", "/model"}},
		{llm.NewAPIError(&httpclient.StatusError{StatusCode: 429, Body: `{"type":"error","error":{"type":"rate_limit_error","message":"Spend limit reached","details":{"error_code":"enforced_spend_limit_reached"}}}`}, "m"), "API 429: Spend limit reached", []string{"no credit left", "/model"}},
		{llm.NewAPIError(&httpclient.StatusError{StatusCode: 400, Body: `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the API."}}`}, "m"), "API 400: Your credit balance is too low to access the API.", []string{"no credit left", "/model"}},
		{&llm.APIError{StatusCode: 404, Model: "m", ModelUnavailable: true}, "API 404", []string{`"m" is not available`, "/model"}},
		{llm.NewAPIError(&httpclient.StatusError{StatusCode: 400, Body: `{"error":{"code":400,"message":"API key not valid.","details":[{"reason":"API_KEY_INVALID"}]}}`}, "m"), "API 400: API key not valid.", []string{"refused the key", "/provider"}},
		{&llm.APIError{StatusCode: 400}, "API 400", nil},
		{refused("http://127.0.0.1:19999/v1/chat/completions"), "cannot reach 127.0.0.1:19999 (connection refused)", []string{"start the model server", "/provider"}},
		{refused("https://api.example.com/v1/chat/completions"), "cannot reach api.example.com (connection refused)", []string{"check your network", "/provider"}},
		{fmt.Errorf("read stream: %w", io.ErrUnexpectedEOF), "the connection broke before the answer was complete", []string{"send your message again", "↑", "/model"}},
		{&url.Error{Op: "Post", URL: "http://127.0.0.1/", Err: context.Canceled}, "", nil},
		{errors.New("something else"), "something else", nil},
	} {
		hint := modelErrorHint(tc.err)
		if (hint == "") != (tc.hint == nil) {
			t.Errorf("%v: the hint is %q", tc.err, hint)
		}
		for _, want := range tc.hint {
			if !strings.Contains(hint, want) {
				t.Errorf("%v: the hint is %q, want %q in it", tc.err, hint, want)
			}
		}
		printed := withoutInputBox.Replace(hint)
		if strings.Contains(printed, "/model") || strings.Contains(printed, "↑") || strings.Contains(printed, "/provider") && !strings.Contains(printed, "in kode without -p") {
			t.Errorf("%v: -p names what it does not have: %q", tc.err, printed)
		}
		if got := ui.FormatError(tc.err.Error()); tc.says != "" && got != tc.says {
			t.Errorf("%v is shown as %q, want %q", tc.err, got, tc.says)
		}
	}
}

// The requests that are made again within a turn are a part of what was waited for, and a quota that is
// used up is not called too many requests: /recap has nothing else to tell why the night stood still.
func TestTheRecapKnowsWhyAndHowLongItWaited(t *testing.T) {
	t.Parallel()
	d := &diary{dir: t.TempDir(), session: func() string { return "s" }, now: time.Now, clean: scrubSecretsOnly}
	activity := ui.NewActivity(ui.NewRenderer(io.Discard, ui.NewStyles(false)), false, nil)
	notice := retryNotice(activity, &turnStreams{activity: activity}, d, func(time.Duration) bool { return true })
	usedUp := &httpclient.StatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"message":"You have used up the quota of your plan"}}`}
	notice(llm.Retry{Attempt: 2, Most: 10, Delay: 20 * time.Second, Err: usedUp})
	notice(llm.Retry{Attempt: 3, Most: 10, Delay: 50 * time.Second, Err: usedUp})
	d.turnOver(time.Minute, llm.UsageSummary{}, usedUp, false)
	d.waits(time.Minute, usedUp)
	got := story{happened: d.read("s")}.used()
	if want := "waited 2m10s for the provider: the quota was used up (HTTP 429)"; len(got) != 2 || got[1] != want {
		t.Errorf("it tells %q, want %q", got, want)
	}
}
