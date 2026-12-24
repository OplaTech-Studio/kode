package gemini

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

type tokenServer struct{}

func (tokenServer) RoundTrip(r *http.Request) (*http.Response, error) {
	body := io.NopCloser(strings.NewReader(`{"access_token":"t","expires_in":3599}`))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: r}, nil
}

// The monotonic clock stands still while a Mac sleeps. A time without it is
// compared by the wall clock, by which the token really ends.
func TestTokenEndsByTheWallClock(t *testing.T) {
	t.Parallel()
	s := tokenSource{
		credentials: config.NewSecret(`{"type":"authorized_user"}`),
		client:      httpclient.New(httpclient.WithTransport(tokenServer{})),
	}
	if _, _, err := s.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.renew.IsZero() || strings.Contains(s.renew.String(), " m=") {
		t.Errorf("the token is renewed at %s", s.renew)
	}
}
