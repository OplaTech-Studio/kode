package openai_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

func TestResponseSchemaIsDroppedOnlyWhenRefused(t *testing.T) {
	t.Parallel()

	const schema = `{"type":"object"}`
	for _, tc := range []struct {
		name     string
		status   int // of a request that carries the schema
		body     string
		requests int
		answered bool
	}{
		{"supported", http.StatusOK, "", 1, true},
		{"unknown to the provider", http.StatusBadRequest, `{"error":{"message":"response_format is not supported"}}`, 2, true},
		{"unknown to the model", http.StatusUnprocessableEntity, `{"detail":[{"loc":["body","Response_Format"]}]}`, 2, true},
		{"in other words", http.StatusBadRequest, `{"error":{"message":"Failed to parse grammar"}}`, 2, true},
		{"not implemented", http.StatusNotImplemented, `{"error":{"message":"structured outputs"}}`, 2, true},
		{"no access", http.StatusForbidden, `{"error":{"message":"response_format needs a paid plan"}}`, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				var body struct {
					ResponseFormat json.RawMessage `json:"response_format"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode: %v", err)
				}
				if want := `{"type":"json_schema","json_schema":{"name":"answer","schema":` + schema + `}}`; requests == 1 && string(body.ResponseFormat) != want {
					t.Errorf("response_format %s, want %s", body.ResponseFormat, want)
				}
				if len(body.ResponseFormat) > 0 && tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"{}"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(srv.Close)
			client := openai.NewClient(openai.Options{BaseURL: srv.URL, APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New()})
			resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "m", ResponseSchema: json.RawMessage(schema)}, nil)
			if _, isAPI := errors.AsType[*llm.APIError](err); requests != tc.requests || (err == nil) != tc.answered || !tc.answered && !isAPI {
				t.Errorf("%d requests, answer %q, error %v", requests, resp.Message.Content, err)
			}
		})
	}
}
