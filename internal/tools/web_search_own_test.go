package tools

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// A SearXNG server of the user often stands in their own network. The services of others do not,
// and a name of theirs that leads there is a trick.
func TestASearchServerOfOnesOwnMayBePrivate(t *testing.T) {
	t.Parallel()
	for provider, refused := range map[string]bool{"searxng": false, "brave": true, "tavily": true} {
		opts := searchOptions(config.WebConfig{Search: config.WebSearchConfig{Provider: provider, URL: "https://10.255.255.1/search"}})
		if !opts.NoRedirects {
			t.Errorf("%s: the client follows redirects", provider)
		}
		wait := time.Millisecond // nothing answers there
		if refused {
			wait = time.Minute // which needs no answer, but a moment on a busy machine
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		_, err := httpclient.NewWebClient(opts).Fetch(ctx, httpclient.WebRequest{Method: http.MethodGet, URL: "https://10.255.255.1/search"})
		cancel()
		if errors.Is(err, httpclient.ErrDisallowedAddress) != refused {
			t.Errorf("%s: %v", provider, err)
		}
	}
}
