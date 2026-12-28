package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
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
	for status, want := range map[int]string{529: "try again in a while", 429: "try again in a while", 402: "no credit left", 500: ""} {
		if got := modelErrorHint(&llm.APIError{StatusCode: status}); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("the hint for HTTP %d is %q, want %q in it", status, got, want)
		}
	}
}
