package openai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
)

func modelsServer(t *testing.T, status int, body string, auth *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if auth != nil {
			auth.Store(r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListModelsReadsWhatTheProviderSays(t *testing.T) {
	t.Parallel()

	// OpenRouter style: per-token prices as strings, context_length, modalities.
	const body = `{"data": [
		{"id": "z-ai/glm-4.6", "context_length": 202752,
		 "pricing": {"prompt": "0.0000004", "completion": "0.00000175", "input_cache_read": "0.00000011"},
		 "architecture": {"input_modalities": ["text"]},
		 "supported_parameters": ["tools", "reasoning_effort"]},
		{"id": "a/vision", "context_window": "131072", "pricing": {"input": 3, "output": 15},
		 "architecture": {"input_modalities": ["text", "image"]}},
		{"id": "b/plain", "object": "model", "owned_by": "x"},
		{"id": "c/nonsense", "context_length": 10, "max_model_len": 1e12,
		 "pricing": {"prompt": "-1", "completion": "-1"}, "architecture": "text->text"},
		{"id": "d/free", "top_provider": {"context_length": 32768}, "pricing": {"prompt": "0", "completion": "0"}},
		{"id": "e/huge-price", "pricing": {"prompt": 900000, "completion": 1}},
		{"id": "f/nano", "context_length": 1048576, "architecture": {"input_modalities": ["text", "image", "video"]},
		 "pricing": {"prompt": 0.435, "completion": 0.87, "cacheReadInputPer1kTokens": 3.6e-06, "unit": "per_million_tokens"},
		 "reasoning_efforts": ["none", "high", "\u001b[2J"], "supported_parameters": ["reasoning_effort"]},
		{"id": "b/plain"},
		{"id": "bad id"},
		{"id": "esc\u001b[2J"},
		{"id": 42},
		{}
	]}`
	var auth atomic.Value
	srv := modelsServer(t, http.StatusOK, body, &auth)
	c := openai.NewClient(openai.Options{BaseURL: srv.URL + "/v1/", APIKey: config.NewSecret("sk-test")})

	got, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if auth.Load() != "Bearer sk-test" {
		t.Errorf("Authorization = %v", auth.Load())
	}
	byID := map[string]llm.ModelInfo{}
	var ids []string
	for _, m := range got {
		byID[m.ID] = m
		ids = append(ids, m.ID)
	}
	if want := "a/vision b/plain c/nonsense d/free e/huge-price f/nano z-ai/glm-4.6"; strings.Join(ids, " ") != want {
		t.Fatalf("ids = %q, want %q (sorted, deduplicated, invalid ones dropped)", strings.Join(ids, " "), want)
	}
	glm := byID["z-ai/glm-4.6"]
	if glm.ContextWindow != 202752 || !glm.HasPricing || glm.Pricing != (config.ModelPricing{InputPer1M: 0.4, CachedPer1M: 0.11, OutputPer1M: 1.75}) ||
		!glm.VisionKnown || glm.Vision || !slices.Equal(glm.Efforts, []string{"minimal", "low", "medium", "high"}) {
		t.Errorf("glm = %+v", glm)
	}
	if v := byID["a/vision"]; v.ContextWindow != 131072 || v.Pricing.InputPer1M != 3 || v.Pricing.OutputPer1M != 15 || !v.Vision || !v.VisionKnown || v.Efforts != nil {
		t.Errorf("per-1M prices and image input = %+v", v)
	}
	if n := byID["f/nano"]; n.Pricing != (config.ModelPricing{InputPer1M: 0.435, CachedPer1M: 0.0036, OutputPer1M: 0.87}) || !n.Vision || !slices.Equal(n.Efforts, []string{"none", "high"}) {
		t.Errorf("NanoGPT = %+v", n)
	}
	for _, id := range []string{"b/plain", "c/nonsense", "d/free", "e/huge-price"} {
		m := byID[id]
		if m.HasPricing || m.VisionKnown || (id != "d/free" && m.ContextWindow != 0) {
			t.Errorf("%s: unknown or nonsense metadata was trusted: %+v", id, m)
		}
	}
	if byID["d/free"].ContextWindow != 32768 {
		t.Errorf("top_provider.context_length not read: %+v", byID["d/free"])
	}
}

func TestListModelsFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, body, want string
		status           int
	}{
		{"not found", `{"error": "no"}`, "HTTP 404", http.StatusNotFound},
		{"redirect is not followed", "", "HTTP 302", http.StatusFound},
		{"not json", "<html>", "not a model list", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := modelsServer(t, tc.status, tc.body, nil)
			_, err := openai.NewClient(openai.Options{BaseURL: srv.URL + "/v1"}).ListModels(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ListModels error = %v, want %q", err, tc.want)
			}
		})
	}
	t.Run("an endless body is cut off", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data": [`)
			chunk := strings.Repeat(`{"id": "m"},`, 1<<12)
			for range 1 << 9 {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
		}))
		t.Cleanup(srv.Close)
		_, err := openai.NewClient(openai.Options{BaseURL: srv.URL + "/v1"}).ListModels(context.Background())
		if err == nil || !strings.Contains(err.Error(), "more than") {
			t.Fatalf("ListModels error = %v, want a size error", err)
		}
	})
}

type recordingTransport struct{ requests atomic.Int32 }

func (rt *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	rt.requests.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data": []}`)), Header: http.Header{}}, nil
}

func TestListModelsNeverSendsTheKeyOverPlainHTTPOffThisMachine(t *testing.T) {
	t.Parallel()

	for _, base := range []string{"http://models.example.test/v1", "http://10.0.0.5:8080/v1", "ftp://example.com/v1"} {
		rt := &recordingTransport{}
		c := openai.NewClient(openai.Options{
			BaseURL:    base,
			APIKey:     config.NewSecret("sk-secret"),
			HTTPClient: httpclient.New(httpclient.WithTransport(rt)),
		})
		if _, err := c.ListModels(context.Background()); err == nil {
			t.Errorf("%s: ListModels succeeded", base)
		}
		if n := rt.requests.Load(); n != 0 {
			t.Errorf("%s: %d requests sent", base, n)
		}
	}
}
