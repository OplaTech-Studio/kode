package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// The tiers beside the main model.
const (
	TierStrong = "strong"
	TierFast   = "fast"
)

// tierRetry is how long another model does the work of one that could not answer.
// A quota or an outage passes, and a run may last all night. It goes by the clock on the wall, as the
// other one stands still while the computer sleeps.
const tierRetry = 10 * time.Minute

// OnFailOver sets who is told that FailOver replaced a model, and why. tier is
// "" for the main one.
func (r *Router) OnFailOver(fn func(tier string, from, to config.ModelSpec, why error)) {
	r.mu.Lock()
	r.onFailOver = fn
	r.mu.Unlock()
}

// ErrNoAPIKey reports a provider without the key it needs.
var ErrNoAPIKey = errors.New("API key is missing")

// FailOver replaces the main model with the next of models.main.fallbacks when
// err says that the provider of failed, after its own retries, is overloaded
// or broken, or refuses it. Who set a backup wants the work to go on, and hears of the
// refusal from OnFailOver, to repair it. With images, a fallback that cannot see them is
// passed over, and after a refused key one that would be asked with the same. The
// new model stays until ComeBack: every change loses the prompt cache. Only when
// the last one fails too does the first come back, for the next request to try, or
// at once when it has had time to recover.
// The result reports whether the main model is another one now, also when a
// sub-agent beside the caller has already replaced it. Such an error comes in
// place of an answer, so nothing was streamed.
//
// The main model takes over from a tier for a while, whatever keeps its
// provider from answering: its key and its account are not those of main. It
// does not where it cannot see the images.
func (r *Router) FailOver(failed config.ModelSpec, err error, images bool) bool {
	r.mu.Lock()
	if tier := r.tierOfLocked(failed); tier != "" {
		key, main, notify := modelKey(failed), r.models.Main, r.onFailOver
		over := (unavailable(err) || unreachable(err)) && (main.Vision || !images)
		known := time.Now().Before(r.down[key])
		if over && !known {
			if r.down == nil {
				r.down = map[string]time.Time{}
			}
			r.down[key] = time.Now().Add(tierRetry).Round(0)
		}
		r.mu.Unlock()
		if over && !known && notify != nil {
			notify(tier, failed, main, err)
		}
		return over
	}
	if !unavailable(err) {
		r.mu.Unlock()
		return false
	}
	if !SameModel(r.models.Main, failed) {
		defer r.mu.Unlock()
		return r.failed[modelKey(failed)] || r.left == modelKey(failed)
	}
	if r.failed == nil {
		r.failed, r.first = map[string]bool{}, r.models.Main
	}
	r.failed[modelKey(failed)] = true
	for _, name := range r.models.Main.Fallbacks {
		if same, ok := r.models.Backup(name); ok && KeyRefused(err) && providerOrDefault(same.Provider) == providerOrDefault(failed.Provider) {
			r.failed[modelKey(same)] = true
		}
	}
	next, found := r.nextFallbackLocked(images)
	if found {
		next.Fallbacks = r.models.Main.Fallbacks
		r.models.Main, r.comeBack = next, time.Now().Add(tierRetry).Round(0)
	} else {
		next, found = r.first, !SameModel(r.first, failed) && r.left == "" && !time.Now().Before(r.comeBack) && (r.first.Vision || !images)
		if found {
			r.left = modelKey(failed)
		}
		r.models.Main, r.failed = r.first, nil
	}
	notify := r.onFailOver
	r.mu.Unlock()
	if found && notify != nil {
		notify("", failed, next, err)
	}
	return found
}

// ComeBack makes the model that the user chose the main one again when FailOver
// replaced it a while ago, and returns it. It is for the beginning of a turn: in the
// middle of one, two models would do a piece of work by halves.
func (r *Router) ComeBack() (spec config.ModelSpec, back bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil || time.Now().Before(r.comeBack) {
		return config.ModelSpec{}, false
	}
	r.models.Main, r.failed = r.first, nil
	return r.first, true
}

// Chosen is the main model that the user chose, also while another one does its work.
func (r *Router) Chosen() config.ModelSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.failed != nil {
		return r.first
	}
	return r.models.Main
}

// SetFallbacks has the models.choices of these names take over from the main model,
// in order. A request that waits for its provider without one gets it, too.
func (r *Router) SetFallbacks(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.models.Main.Fallbacks, r.first.Fallbacks = slices.Clone(names), slices.Clone(names)
	r.tellSwitchedLocked()
}

// tierOfLocked is the tier that spec is the model of, "" for none and for the
// main model, which nobody can take over from but its fallbacks.
func (r *Router) tierOfLocked(spec config.ModelSpec) string {
	is := func(tier config.ModelSpec) bool { return strings.TrimSpace(tier.Model) != "" && SameModel(tier, spec) }
	switch {
	case SameModel(r.models.Main, spec):
		return ""
	case is(r.models.Strong):
		return TierStrong
	case is(r.models.Fast):
		return TierFast
	}
	return ""
}

// IsTier reports whether spec is the model of a tier, whose work the main model
// takes over when it cannot answer.
func (r *Router) IsTier(spec config.ModelSpec) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tierOfLocked(spec) != ""
}

// HasFallback reports whether another model takes over from spec when its
// provider refuses, with images one that sees them.
func (r *Router) HasFallback(spec config.ModelSpec, images bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, found := r.nextFallbackLocked(images)
	return found && SameModel(r.models.Main, spec)
}

var (
	// badRequestKeyRefusals are markers in HTTP 400 responses that mean the
	// provider rejected the API key or OAuth refresh token itself rather than
	// the request body.
	badRequestKeyRefusals = []string{
		"api_key_invalid",
		"api_key_expired",
		"api key not valid",
		"api key expired",
		"invalid_grant",
	}
	// forbiddenKeyRefusals are markers in HTTP 403 responses that point to a
	// refused, expired, leaked or invalid credential for the whole provider,
	// leaving per-model or region 403s free to fall back within the same provider.
	forbiddenKeyRefusals = append(slices.Clone(badRequestKeyRefusals),
		"api_key_service_blocked",
		"api_key_http_referrer_blocked",
		"api_key_ip_address_blocked",
		"api key was reported as leaked",
		"invalid_api_key",
		"invalid api key",
		"authentication_error",
		"unrecognizedclientexception",
		"invalidsignatureexception",
		"expiredtokenexception",
		"security token included in the request is expired",
		"bearer token has expired",
		"request signature we calculated does not match",
	)
)

func refusedKeyBody(api *APIError, markers []string) bool {
	text := api.Message
	if api.Status != nil && api.Status.Body != "" {
		text = api.Status.Body
	}
	lower := strings.ToLower(text)
	return slices.ContainsFunc(markers, func(m string) bool {
		return strings.Contains(lower, m)
	})
}

// KeyRefused reports whether a provider does not take the key, or there is none.
func KeyRefused(err error) bool {
	if errors.Is(err, ErrNoAPIKey) {
		return true
	}
	api, ok := errors.AsType[*APIError](err)
	if !ok {
		return false
	}
	switch api.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusBadRequest:
		return refusedKeyBody(api, badRequestKeyRefusals)
	case http.StatusForbidden:
		return refusedKeyBody(api, forbiddenKeyRefusals)
	}
	return false
}

// unavailable reports whether another model should answer in place of the one
// that failed with err.
func unavailable(err error) bool {
	_, broken := errors.AsType[*json.SyntaxError](err)
	if broken || KeyRefused(err) || NoCredit(err) || errors.Is(err, ErrSilent) || errors.Is(err, ErrStreamIdleTimeout) || errors.Is(err, ErrGarbled) || errors.Is(err, ErrInvalidStreamContentType) {
		return true
	}
	api, ok := errors.AsType[*APIError](err)
	if !ok {
		return false
	}
	switch api.StatusCode {
	// The account has nothing left or is closed, or the model is gone: that happens in the middle of the night.
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusGone, http.StatusFailedDependency, http.StatusTooManyRequests:
		return true
	}
	return api.StatusCode >= http.StatusInternalServerError
}

// unreachable reports whether a request got no answer at all.
func unreachable(err error) bool {
	_, ok := errors.AsType[*url.Error](err)
	return ok && !errors.Is(err, context.Canceled)
}

func (r *Router) nextFallbackLocked(images bool) (config.ModelSpec, bool) {
	for _, name := range r.models.Main.Fallbacks {
		next, ok := r.models.Backup(name)
		if ok && !r.failed[modelKey(next)] && (next.Vision || !images) && (!r.cappedLocked() || r.canMeterLocked(next) == nil) {
			return next, true
		}
	}
	return config.ModelSpec{}, false
}

func modelKey(s config.ModelSpec) string { return providerOrDefault(s.Provider) + " " + s.Model }

// SameModel reports whether a and b are the same model of the same provider.
func SameModel(a, b config.ModelSpec) bool { return a.Same(b) }
