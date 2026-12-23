package llm

import (
	"errors"
	"net/http"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// OnFailOver sets who is told that FailOver replaced the main model, and why.
func (r *Router) OnFailOver(fn func(from, to config.ModelSpec, why error)) {
	r.mu.Lock()
	r.onFailOver = fn
	r.mu.Unlock()
}

// ErrNoAPIKey reports a provider without the key it needs.
var ErrNoAPIKey = errors.New("API key is missing")

// FailOver replaces the main model with the next of models.main.fallbacks when
// err says that the provider of failed, after its own retries, is overloaded
// or broken. With images, a fallback that cannot see them is passed over. The
// new model stays: going back would lose the prompt cache again. Only when the
// last one fails too does the first come back, for the next request to try.
// The result reports whether the main model is another one now, also when a
// sub-agent beside the caller has already replaced it. Such an error comes in
// place of an answer, so nothing was streamed.
func (r *Router) FailOver(failed config.ModelSpec, err error, images bool) bool {
	r.mu.Lock()
	if !unavailable(err, len(r.failed) > 0) {
		r.mu.Unlock()
		return false
	}
	if !SameModel(r.models.Main, failed) {
		defer r.mu.Unlock()
		return r.failed[modelKey(failed)]
	}
	if r.failed == nil {
		r.failed, r.first = map[string]bool{}, r.models.Main
	}
	r.failed[modelKey(failed)] = true
	next, found := r.nextFallbackLocked(images)
	if found {
		next.Fallbacks = r.models.Main.Fallbacks
		r.models.Main = next
	} else {
		r.models.Main, r.failed = r.first, nil
	}
	notify := r.onFailOver
	r.mu.Unlock()
	if found && notify != nil {
		notify(failed, next, err)
	}
	return found
}

// unavailable reports whether another model should answer in place of the one
// that failed with err. A fallback the user never saw working may also have a
// wrong name or key.
func unavailable(err error, fallback bool) bool {
	api, ok := errors.AsType[*APIError](err)
	if !ok {
		return fallback && errors.Is(err, ErrNoAPIKey)
	}
	switch api.StatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound:
		return fallback
	}
	return api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= http.StatusInternalServerError
}

func (r *Router) nextFallbackLocked(images bool) (config.ModelSpec, bool) {
	for _, name := range r.models.Main.Fallbacks {
		if next, ok := r.models.FindChoice(name); ok && !r.failed[modelKey(next)] && (next.Vision || !images) {
			return next, true
		}
	}
	return config.ModelSpec{}, false
}

func modelKey(s config.ModelSpec) string { return providerOrDefault(s.Provider) + " " + s.Model }

// SameModel reports whether a and b are the same model of the same provider.
func SameModel(a, b config.ModelSpec) bool { return modelKey(a) == modelKey(b) }
