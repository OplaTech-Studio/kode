package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// statusOverloaded is what some providers answer while they have no room.
const statusOverloaded = 529

// busyStatuses are the answers of a provider that may take the request later.
var busyStatuses = []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, statusOverloaded}

// modelErrorHint says what to do when the key is refused, when the account has no
// credit, or when the provider rejected the model itself (unknown or retired), and is "" for every
// other error.
func modelErrorHint(err error) string {
	apiErr, ok := errors.AsType[*llm.APIError](err)
	if ok && apiErr.StatusCode == http.StatusPaymentRequired {
		return "the account at the provider has no credit left — top it up there, or pick another model with /model"
	}
	if ok && apiErr.StatusCode == http.StatusUnauthorized {
		return "the provider refused the key — set it with /provider"
	}
	if ok && slices.Contains(busyStatuses, apiErr.StatusCode) {
		return "the provider could not take the request — try again in a while, or pick another model with /model, where b sets a backup that takes over by itself"
	}
	if !ok || !apiErr.ModelUnavailable {
		return ""
	}
	name := "the model"
	if apiErr.Model != "" {
		name = `the model "` + apiErr.Model + `"`
	}
	return name + " is not available — pick another with /model or set models.main.model in ~/.kode/config.yaml"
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
