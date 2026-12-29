package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// statusOverloaded is what some providers answer while they have no room.
const statusOverloaded = 529

// busyStatuses are the answers of a provider that may take the request later.
var busyStatuses = []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, statusOverloaded}

// laterOrAnother is what helps against a fault that is not the user's.
const laterOrAnother = "try again in a while, or pick another model with /model, where b sets a backup that takes over by itself"

// modelErrorHint says what the user can do about an answer that did not come: the
// provider refused, had a fault or could not be reached, or the answer broke off. It
// is "" for every other error.
func modelErrorHint(err error) string {
	apiErr, ok := errors.AsType[*llm.APIError](err)
	switch {
	case !ok:
		return connectionHint(err)
	case apiErr.StatusCode == http.StatusPaymentRequired:
		return "the account at the provider has no credit left — top it up there, or pick another model with /model"
	case apiErr.StatusCode == http.StatusUnauthorized:
		return "the provider refused the key — set it with /provider"
	case slices.Contains(busyStatuses, apiErr.StatusCode):
		return "the provider could not take the request — " + laterOrAnother
	case apiErr.StatusCode >= http.StatusInternalServerError:
		return "the fault is at the provider, not in your message — " + laterOrAnother
	case !apiErr.ModelUnavailable:
		return ""
	}
	name := "the model"
	if apiErr.Model != "" {
		name = `the model "` + apiErr.Model + `"`
	}
	return name + " is not available — pick another with /model"
}

// connectionHint is modelErrorHint for a request without an answer of the provider.
func connectionHint(err error) string {
	if errors.Is(err, context.Canceled) {
		return ""
	}
	request, sent := errors.AsType[*url.Error](err)
	switch {
	case errors.Is(err, llm.ErrInvalidStreamContentType):
		return "is this the address of a model provider? — /provider shows and changes it"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, llm.ErrStreamIdleTimeout):
		return "send your message again (↑ brings it back) — if it goes on, check your network, or pick another model with /model"
	case sent && config.IsLoopbackURL(request.URL):
		return "nothing answers there on this machine — start the model server (for Ollama: ollama serve), or change the address with /provider"
	case sent:
		return "check your network, and the address of the provider with /provider"
	}
	return ""
}

// The user hears what else to do after so many tries, or when the next one is long off.
const (
	retriesUntilAdvice = 4
	longPause          = 10 * time.Second
)

// retryReason says in words why the model has to be asked again.
func retryReason(err error) string {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok {
		return "no answer from the provider"
	}
	why := "the provider has a fault"
	switch status.StatusCode {
	case http.StatusTooManyRequests:
		why = "too many requests for the provider"
	case http.StatusServiceUnavailable, statusOverloaded:
		why = "the provider is overloaded"
	}
	return fmt.Sprintf("%s (HTTP %d)", why, status.StatusCode)
}

// retryLine is the status line while kode waits to ask the model again.
func retryLine(attempt, maxAttempts int, delay time.Duration, err error) string {
	delay = max(delay.Round(100*time.Millisecond), 100*time.Millisecond)
	line := fmt.Sprintf("%s · retrying in %s", retryReason(err), delay)
	if maxAttempts > 0 {
		line += fmt.Sprintf(" (%d/%d)", attempt, maxAttempts)
	}
	if maxAttempts == 0 || attempt > retriesUntilAdvice || delay >= longPause {
		line += " · /model for another, esc to stop"
	}
	return line
}

// retryNotice shows that the model is asked again, and ends what the failed try
// had printed: takeStream returns its stream, nil when it printed nothing.
func retryNotice(activity *ui.Activity, takeStream func() *ui.StreamSession) llm.RetryNoticeFunc {
	return func(attempt, maxAttempts int, delay time.Duration, err error) {
		if s := takeStream(); s != nil {
			_ = s.Finish()
			if s.WroteText() {
				activity.Info("the answer broke off; asking for it again")
			}
		}
		activity.Thinking(0) // the status line went when the answer began
		activity.Detail(retryLine(attempt, maxAttempts, delay, err))
	}
}
