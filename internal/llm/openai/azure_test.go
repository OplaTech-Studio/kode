package openai_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const azureKey = "azure-key-0123456789"

// azureClient talks to handler at base, a path on it.
func azureClient(t *testing.T, base, apiVersion string, handler http.HandlerFunc) *openai.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return openai.NewClient(openai.Options{
		Endpoint: stream.Endpoint{
			Protocol: config.ProtocolAzure, BaseURL: srv.URL + base, APIKey: config.NewSecret(azureKey), RetryBaseDelay: time.Millisecond,
		},
		APIVersion: apiVersion,
	})
}

func TestAzureRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, apiVersion string
		want                   []string
	}{
		{"v1", "/", "", []string{"/openai/v1/chat/completions", "/openai/v1/embeddings"}},
		{"v1 with the URL Azure shows", "/openai/v1/", "", []string{"/openai/v1/chat/completions", "/openai/v1/embeddings"}},
		{"a deployment", "", "2024-10-21", []string{
			"/openai/deployments/my%2Fgpt/chat/completions?api-version=2024-10-21",
			"/openai/deployments/my%2Fgpt/embeddings?api-version=2024-10-21",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			client := azureClient(t, tc.base, tc.apiVersion, func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.URL.String())
				body, _ := io.ReadAll(r.Body)
				if r.Header.Get("api-key") != azureKey || r.Header.Get("Authorization") != "" || !strings.HasPrefix(string(body), `{"model":"my/gpt",`) {
					t.Errorf("headers = %v, body = %s", r.Header, body)
				}
				if strings.Contains(r.URL.Path, "embeddings") {
					_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2]}]}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				// Azure starts with a chunk of filter results and no choices.
				_, _ = io.WriteString(w, `data: {"choices":[],"prompt_filter_results":[{"prompt_index":0}]}`+"\n\n"+okStream)
			})
			resp, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: "my/gpt"}, nil)
			if err != nil || resp.Message.Content != "ok" {
				t.Errorf("content = %q, err = %v", resp.Message.Content, err)
			}
			if vecs, err := client.Embed(context.Background(), "my/gpt", []string{"a"}); err != nil || len(vecs) != 1 {
				t.Errorf("embeddings = %v, err = %v", vecs, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("requests = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAzureRetriesAndReportsErrors(t *testing.T) {
	t.Parallel()
	calls := 0
	client := azureClient(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			http.Error(w, `{"error":{"code":"429","message":"rate limit"}}`, http.StatusTooManyRequests)
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, okStream)
		default:
			http.Error(w, `{"error":{"code":"DeploymentNotFound","message":"No deployment for `+r.Header.Get("api-key")+`"}}`, http.StatusNotFound)
		}
	})
	core, logs := observer.New(zap.DebugLevel)
	ctx := logging.WithLogger(context.Background(), zap.New(core))
	resp, err := client.StreamChat(ctx, llm.ChatRequest{Model: "gone"}, nil)
	if err != nil || resp.Message.Content != "ok" || calls != 2 {
		t.Fatalf("content = %q after %d requests, err = %v", resp.Message.Content, calls, err)
	}
	_, err = client.StreamChat(ctx, llm.ChatRequest{Model: "gone"}, nil)
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok || err.Error() != "API 404: No deployment for [REDACTED]" || !api.ModelUnavailable {
		t.Errorf("err = %v", err)
	}
	if entries := logs.All(); len(entries) != 1 || strings.Contains(fmt.Sprint(entries[0].ContextMap()), azureKey) {
		t.Errorf("log = %v", entries)
	}
}

// Azure lists the models it could deploy, none of which a request can name.
func TestAzureDoesNotListModels(t *testing.T) {
	t.Parallel()
	client := azureClient(t, "", "", func(_ http.ResponseWriter, r *http.Request) { t.Errorf("asked for %s", r.URL) })
	if models, err := client.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "deployment") {
		t.Errorf("models = %v, err = %v", models, err)
	}
}
