package stream

import (
	"net/http"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// whenToRetry finds the pause that a provider names in the body of a refusal: OpenAI and Groq
// write "Please try again in 1m2.5s", and Google "Please retry in 45.06s" beside a RetryInfo.
var whenToRetry = textutil.Lazily(`(?i)(?:\b(?:try again|retry) in |"retryDelay":\s*")([0-9hms.]+)`)

// namedPause is how long the body of a refusal asks callers to wait, 0 when it does not say.
// A failure inside a stream has no header that could, and Google sends none.
func namedPause(status int, body string) time.Duration {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return 0
	}
	said := whenToRetry.Get().FindStringSubmatch(body)
	if said == nil || strings.Contains(body, "PerDay") { // Google names some seconds for a quota of the day, too
		return 0
	}
	pause, err := time.ParseDuration(strings.TrimRight(said[1], "."))
	if err != nil {
		return 0
	}
	return max(0, pause)
}
