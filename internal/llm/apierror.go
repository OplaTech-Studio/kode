package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// maxAPIErrorMessageRunes caps the provider message shown to the user.
const maxAPIErrorMessageRunes = 300

// APIError is a non-2xx answer from a model endpoint, reduced to the
// provider's own message. The raw body stays in Status for the log file.
type APIError struct {
	StatusCode int
	// Message is the provider's message (or the trimmed body when it is not
	// JSON) on one line, at most about 300 runes.
	Message string
	// Model is the model the request named.
	Model string
	// ModelUnavailable reports an error about the model itself: a 404 or
	// 410, or a body naming the "model" parameter or a model_* code.
	ModelUnavailable bool
	// Status keeps the full status and body, so retry classification and
	// the log see them; Error never prints the body.
	Status *httpclient.StatusError
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("API %d", e.StatusCode)
	}
	return fmt.Sprintf("API %d: %s", e.StatusCode, e.Message)
}

func (e *APIError) Unwrap() error { return e.Status }

// Refused reports whether a provider does not want to answer at all, as for a wrong key, an
// account without credit or a model that it does not have, or cannot be asked without a key.
// That may change, by the user or by itself, but not within a minute.
func Refused(err error) bool {
	_, answered := errors.AsType[*APIError](err)
	return answered && !httpclient.IsRetryableError(err) || errors.Is(err, ErrNoAPIKey)
}

// LaterTries are the pauses of work that goes on by itself, for NextTry.
var LaterTries = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// refusedPause is the shortest pause after a refusal.
const refusedPause = 15 * time.Minute

// NextTry is how long work that nobody watches waits before it asks a provider again that
// has failed with err, and failed times in a row before. The last of pauses comes again and
// again: such work ends by the user or a limit of theirs, and never because a provider was
// away for a night. A request that fails costs nothing.
func NextTry(pauses []time.Duration, failed int, err error) time.Duration {
	wait := pauses[min(failed, len(pauses)-1)]
	if Refused(err) {
		wait = max(wait, refusedPause)
	}
	return wait
}

// tooLong matches how the providers say that a request exceeds the context
// window of the model. Each has its own words, and few have a code for it.
var tooLong = regexp.MustCompile(`(?i)(?:prompt|input)(?: is)? too long|context_length_exceeded|context (?:length|window|size|limit)|input token count` +
	`|prompt exceeds max length` + // Z.ai
	`|exceeded model token limit` + // Kimi
	`|maximum prompt length` + // xAI
	`|number of input tokens exceeds` + // Nova on Amazon Bedrock
	`|reduce the length of the messages` + // Groq
	`|range of input length should be`) // Qwen

// IsTooLong reports whether a provider refused a request for its length.
func IsTooLong(err error) bool {
	api, ok := errors.AsType[*APIError](err)
	return ok && (OverTheRate(api.Status.Body) ||
		(api.StatusCode == http.StatusBadRequest || api.StatusCode == http.StatusRequestEntityTooLarge) && tooLong.MatchString(api.Status.Body))
}

// OverTheRate reports whether body refuses a request that alone has more tokens than the account
// may send in a minute, as OpenAI and Groq say it. It never goes through as it is.
func OverTheRate(body string) bool { return strings.Contains(body, "Request too large for ") }

// billingBlocks are error codes and phrases with which a provider says the
// account has no credit left or has hit a hard spend limit, rather than a
// transient rate limit.
var billingBlocks = []string{
	"credit_balance_exhausted",
	"insufficient_quota",
	"billing_hard_limit_reached",
	"organization_spend_limit_exceeded",
	"project_spend_limit_exceeded",
	"api_key_spend_limit_exceeded",
	"organization_usage_limit_exceeded",
	"enforced_spend_limit_reached",
	"credit balance is too low",
}

// BillingBlocked reports whether body refuses a request because the account has
// no credit left or reached a spend limit.
func BillingBlocked(body string) bool {
	lower := strings.ToLower(body)
	return slices.ContainsFunc(billingBlocks, func(code string) bool {
		return strings.Contains(lower, code)
	})
}

// NoCredit reports whether a provider refused a request because the account has
// no credit left or reached its spend limit.
func NoCredit(err error) bool {
	api, ok := errors.AsType[*APIError](err)
	return ok && (api.StatusCode == http.StatusPaymentRequired ||
		api.Status != nil && BillingBlocked(api.Status.Body))
}

// NewAPIError builds an APIError from a non-2xx status and its body for a
// request that named model.
func NewAPIError(status *httpclient.StatusError, model string) *APIError {
	msg, param, code := ParseAPIErrorBody(status.Body)
	return &APIError{
		StatusCode: status.StatusCode,
		Message:    msg,
		Model:      model,
		ModelUnavailable: status.StatusCode == http.StatusNotFound || status.StatusCode == http.StatusGone ||
			param == "model" || strings.HasPrefix(strings.ToLower(code), "model"),
		Status: status,
	}
}

// ParseAPIErrorBody returns the message of an OpenAI-style error body
// ({"error":{"message","type","param","code"}}, {"error":"..."},
// {"message":...} or {"detail":...}) on one line and capped, plus its param
// and code. Of a web page, which a gateway puts in the place of an answer, the words
// are the message. Any other body comes back trimmed and capped.
func ParseAPIErrorBody(body string) (message, param, code string) {
	body = strings.TrimSpace(body)
	if webPage.Get().MatchString(body) {
		return capMessage(pageText(body)), "", ""
	}
	var list []json.RawMessage // Google may answer a streaming call with a list of one error
	if json.Unmarshal([]byte(body), &list) == nil && len(list) == 1 {
		body = string(list[0])
	}
	var parsed struct {
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
		Detail  json.RawMessage `json:"detail"`
	}
	if !strings.HasPrefix(body, "{") || json.Unmarshal([]byte(body), &parsed) != nil {
		return capMessage(body), "", ""
	}
	var nested struct {
		Message json.RawMessage `json:"message"`
		Param   json.RawMessage `json:"param"`
		Code    json.RawMessage `json:"code"`
	}
	if len(parsed.Error) > 0 && parsed.Error[0] == '{' {
		_ = json.Unmarshal(parsed.Error, &nested)
	}
	for _, cand := range []json.RawMessage{nested.Message, parsed.Error, parsed.Message, parsed.Detail} {
		if s := jsonText(cand); strings.TrimSpace(s) != "" {
			message = s
			break
		}
	}
	if message == "" {
		message = body
	}
	return capMessage(message), jsonText(nested.Param), jsonText(nested.Code)
}

var (
	webPage   = textutil.Lazily(`(?i)^<(?:!doctype html|html)\b`)
	pageTitle = textutil.Lazily(`(?is)<title[^>]*>(.*?)</title>`)
	markup    = textutil.Lazily(`(?is)<(?:script|style)\b.*?</(?:script|style)>|<[^>]*>`)
	leadCode  = textutil.Lazily(`^\s*[1-5]\d\d\b[\s:|-]*`)
)

// pageText is the title of a web page, or all of its text when it has none, without the
// status that mostly stands before the words.
func pageText(page string) string {
	if title := pageTitle.Get().FindStringSubmatch(page); title != nil {
		page = title[1]
	}
	return leadCode.Get().ReplaceAllString(html.UnescapeString(markup.Get().ReplaceAllString(page, " ")), "")
}

// jsonText renders a JSON string as its text and a number as its digits;
// objects, arrays, booleans and null as "". A FastAPI validation "detail"
// array is kept as compact JSON, which is still more useful than nothing.
func jsonText(raw json.RawMessage) string {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	case '[':
		return string(raw)
	case '{', 'n', 't', 'f':
		return ""
	default:
		return string(raw)
	}
}

// capMessage collapses whitespace to single spaces and cuts the text at a
// word boundary near maxAPIErrorMessageRunes, ending it with "…".
func capMessage(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxAPIErrorMessageRunes {
		return s
	}
	cut := maxAPIErrorMessageRunes
	// Back up to the last space, unless that loses more than a fifth.
	for i := cut; i > maxAPIErrorMessageRunes*4/5; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	return strings.TrimRightFunc(string(runes[:cut]), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	}) + "…"
}
