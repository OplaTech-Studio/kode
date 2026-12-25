package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

func TestAFailureBehindARelayIsTriedAgain(t *testing.T) {
	t.Parallel()
	const relay = `{"error":{"message":"openai_error","type":"bad_response_status_code","param":"","code":"bad_response_status_code"}}`
	for name, tc := range map[string]struct {
		body            string
		failures, calls int32
		works           bool
	}{
		"it passes":            {relay, 2, 3, true},
		"it stays":             {relay, 9, 3, false},
		"the request is wrong": {`{"error":{"message":"messages is empty","code":"invalid_request"}}`, 9, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) <= tc.failures {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(srv.Close)
			client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{Protocol: config.ProtocolOpenAI, BaseURL: srv.URL, APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New(), RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond}})
			resp, err := client.StreamChat(t.Context(), llm.ChatRequest{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hello"}}}, nil)
			if (err == nil) != tc.works || calls.Load() != tc.calls || tc.works && resp.Message.Content != "hi" {
				t.Errorf("%d calls, %q, %v", calls.Load(), resp.Message.Content, err)
			}
		})
	}
}
