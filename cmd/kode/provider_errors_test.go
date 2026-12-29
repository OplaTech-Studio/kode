package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// TestAWaitForTheProviderSaysWhy: the status line names the reason in words, and
// after some tries what the user can do about it.
func TestAWaitForTheProviderSaysWhy(t *testing.T) {
	t.Parallel()
	const advice = "/model for another, esc to stop"
	for _, tc := range []struct {
		err     error
		attempt int
		want    string
		advised bool
	}{
		{&httpclient.StatusError{StatusCode: 529}, 2, "the provider is overloaded (HTTP 529) · retrying in 4s (2/10)", false},
		{&httpclient.StatusError{StatusCode: 503}, 7, "the provider is overloaded (HTTP 503) · retrying in 4s (7/10)", true},
		{&httpclient.StatusError{StatusCode: 429}, 1, "too many requests for the provider (HTTP 429)", false},
		{&httpclient.StatusError{StatusCode: 500}, 1, "the provider has a fault (HTTP 500)", false},
		{errors.New("dial tcp: no route to host"), 1, "no answer from the provider · retrying", false},
	} {
		if got := retryLine(tc.attempt, 10, 4*time.Second, tc.err); !strings.Contains(got, tc.want) || strings.Contains(got, advice) != tc.advised {
			t.Errorf("%v, try %d shows %q, want %q, with advice %t", tc.err, tc.attempt, got, tc.want, tc.advised)
		}
	}
	if got := retryLine(2, 10, time.Minute, &httpclient.StatusError{StatusCode: 429}); !strings.HasSuffix(got, "retrying in 1m0s (2/10) · "+advice) {
		t.Errorf("before a long wait the line is %q", got)
	}
	if got := retryLine(0, 0, 4*time.Second, errors.New("no route to host")); got != "no answer from the provider · retrying in 4s · "+advice {
		t.Errorf("while the provider is out of reach the line is %q", got)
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
		{&llm.APIError{StatusCode: 404, Model: "m", ModelUnavailable: true}, "API 404", []string{`"m" is not available`, "/model"}},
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
		if got := ui.FormatError(tc.err.Error()); tc.says != "" && got != tc.says {
			t.Errorf("%v is shown as %q, want %q", tc.err, got, tc.says)
		}
	}
}
