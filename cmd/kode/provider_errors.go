package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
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
const laterOrAnother = tryAgain + "pick another model with /model, where b sets a backup that takes over by itself"

// tryAgain is left out where kode does that by itself.
const tryAgain = "try again in a while, or "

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

// withoutInputBox words an error or a hint for a run that has no input box to type a command into.
var withoutInputBox = strings.NewReplacer(
	"/compact it, /clear it, or switch to a model with a larger context window", "send less, or name a model with a larger context window with --model",
	"; /provider signs you in", "; /provider, in kode without -p, signs you in",
	"/resume lists them", "kode --resume lists them",
	"send your message again (↑ brings it back)", "run it again",
	"with /model, where b sets a backup that takes over by itself", "with --model",
	"with /model", "with --model",
	"— /provider shows and changes it", "— /provider, in kode without -p, shows and changes it",
	"with /provider", "with /provider, in kode without -p",
)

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

// retryReason says in words why the model has to be asked again.
func retryReason(err error) string {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok {
		return connectionReason(err)
	}
	why := "the provider has a fault"
	switch status.StatusCode {
	case http.StatusTooManyRequests:
		why = "the provider had too many requests"
		if strings.Contains(strings.ToLower(status.Body), "quota") {
			why = "the quota is used up"
		}
	case http.StatusServiceUnavailable, statusOverloaded:
		why = "the provider is overloaded"
	}
	return fmt.Sprintf("%s (HTTP %d)", why, status.StatusCode)
}

// connectionReason is retryReason for a request without an answer of the provider.
func connectionReason(err error) string {
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "the answer broke off"
	}
	if _, why, ok := strings.Cut(ui.FormatError(err.Error()), "cannot reach "); ok {
		return "cannot reach " + why
	}
	return "no answer from the provider"
}

// retryNotice shows that the model is asked again, and ends what the failed try
// had printed.
// goesOn says whether the work goes on by itself when this turn gives up after so long.
func retryNotice(activity *ui.Activity, streams *turnStreams, book *diary, goesOn func(after time.Duration) bool) llm.RetryNoticeFunc {
	return func(next llm.Retry) {
		book.waits(next.Delay, next.Err)
		if streams.drop() {
			again := "the answer broke off; asking for it again"
			if next.Most > 0 {
				again += fmt.Sprintf(" (try %d of %d)", next.Attempt, next.Most)
			}
			activity.Info(again)
		}
		why := next.Err
		if status, ok := errors.AsType[*httpclient.StatusError](why); ok {
			why = llm.NewAPIError(status, "")
		}
		streams.asksAgain(why)
		activity.Thinking(0) // the status line went when the answer began
		activity.AskAgain(ui.AskAgain{
			Why: retryReason(next.Err), Attempt: next.Attempt, Most: next.Most, In: next.Delay, Left: next.Left,
			Help: ui.WaitHelp, GoesOn: goesOn(next.Left),
		})
	}
}
