package gemini

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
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

// awayVertex gives tokens that last ten minutes, and is out of reach for the first requests.
type awayVertex struct {
	away          int
	tokens, tries int
	ends          time.Time
}

func (v *awayVertex) RoundTrip(r *http.Request) (*http.Response, error) {
	status, kind, body := http.StatusOK, "application/json", ""
	switch {
	case !strings.Contains(r.URL.Path, "publishers"):
		v.tokens++
		v.ends = time.Now().Add(10 * time.Minute)
		body = `{"access_token":"token-` + strconv.Itoa(v.tokens) + `","expires_in":600}`
	case time.Now().After(v.ends) || r.Header.Get("Authorization") != "Bearer token-"+strconv.Itoa(v.tokens):
		status, body = http.StatusUnauthorized, `{"error":{"code":401,"message":"the token has expired"}}`
	default:
		if v.tries++; v.tries <= v.away {
			status, body = http.StatusServiceUnavailable, `{"error":{"code":503,"message":"away"}}`
		} else if strings.Contains(r.URL.Path, "predict") {
			body = `{"predictions":[{"embeddings":{"values":[1,2]}}]}`
		} else {
			kind, body = "text/event-stream", "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]},\"finishReason\":\"STOP\"}]}\n\n"
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// A request may wait longer for another try than its token lasts.
func TestEachTryHasATokenThatIsGood(t *testing.T) {
	t.Parallel()
	for _, embeds := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			v := &awayVertex{away: 2}
			c := NewClient(Options{Endpoint: stream.Endpoint{
				Protocol: config.ProtocolVertex, BaseURL: "https://vertex.example/v1", APIKey: config.NewSecret(`{"type":"authorized_user"}`),
				HTTPClient: httpclient.New(httpclient.WithTransport(v)),
				// A wait is anything up to these, so they are so long that none is too short.
				RetryBaseDelay: 1000 * time.Hour, RetryMaxDelay: 2000 * time.Hour,
			}, Project: "p", Location: "l"})
			var err error
			if embeds {
				_, err = c.Embed(t.Context(), "text-embedding-005", []string{"a"})
			} else {
				_, err = c.StreamChat(t.Context(), llm.ChatRequest{Model: "g", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil)
			}
			if err != nil || v.tries != 3 || v.tokens < 2 {
				t.Errorf("embeds %v: %d tries with %d tokens: %v", embeds, v.tries, v.tokens, err)
			}
		})
	}
}
