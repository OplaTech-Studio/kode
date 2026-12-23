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

// FailOver replaces the main model with the next of models.main.fallbacks when
// err says that the provider of failed, after its own retries, is overloaded
// or broken. It stays replaced: going back would lose the prompt cache again.
// The result reports whether the main model is another one now, also when a
// sub-agent beside the caller has already replaced it. Such an error comes in
// place of an answer, so nothing was streamed.
func (r *Router) FailOver(failed config.ModelSpec, err error) bool {
	api, ok := errors.AsType[*APIError](err)
	if !ok || api.StatusCode != http.StatusTooManyRequests && api.StatusCode < http.StatusInternalServerError {
		return false
	}
	r.mu.Lock()
	if !SameModel(r.models.Main, failed) {
		defer r.mu.Unlock()
		return r.failed[modelKey(failed)]
	}
	if r.failed == nil {
		r.failed = map[string]bool{}
	}
	r.failed[modelKey(failed)] = true
	next, found := r.nextFallbackLocked()
	if found {
		next.Fallbacks = r.models.Main.Fallbacks
		r.models.Main = next
	}
	notify := r.onFailOver
	r.mu.Unlock()
	if found && notify != nil {
		notify(failed, next, err)
	}
	return found
}

func (r *Router) nextFallbackLocked() (config.ModelSpec, bool) {
	for _, name := range r.models.Main.Fallbacks {
		if next, ok := r.models.FindChoice(name); ok && !r.failed[modelKey(next)] {
			return next, true
		}
	}
	return config.ModelSpec{}, false
}

func modelKey(s config.ModelSpec) string { return providerOrDefault(s.Provider) + " " + s.Model }

// SameModel reports whether a and b are the same model of the same provider.
func SameModel(a, b config.ModelSpec) bool { return modelKey(a) == modelKey(b) }
