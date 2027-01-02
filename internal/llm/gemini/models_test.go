package gemini_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestListModels(t *testing.T) {
	t.Parallel()
	var got []string
	client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.String()+" "+r.Header.Get("X-Goog-Api-Key"))
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = io.WriteString(w, `{"models":[
				{"name":"models/gemini-helium","displayName":"Gemini Helium","inputTokenLimit":2097152,"outputTokenLimit":65536,"supportedGenerationMethods":["generateContent","countTokens"],"thinking":true},
				{"name":"models/gemini-embedding-2","inputTokenLimit":8192,"supportedGenerationMethods":["embedContent"]},
				{"name":"models/bad\u001bname","supportedGenerationMethods":["generateContent"]}
			],"nextPageToken":"a+b"}`)
			return
		}
		_, _ = io.WriteString(w, `{"models":[{"name":"models/gemma-4-31b-it","inputTokenLimit":-1,"supportedGenerationMethods":["generateContent"]}]}`)
	})
	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.ModelInfo{
		{ID: "gemini-helium", ContextWindow: 2097152, Efforts: []string{"low", "medium", "high"}},
		{ID: "gemma-4-31b-it"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("models = %+v", models)
	}
	if want := []string{"GET /v1beta/models?pageSize=1000 " + apiKey, "GET /v1beta/models?pageSize=1000&pageToken=a%2Bb " + apiKey}; !reflect.DeepEqual(got, want) {
		t.Errorf("requests = %q", got)
	}
}

func TestListModelsFailures(t *testing.T) {
	t.Parallel()
	pages := 0
	endless := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) {
		pages++
		_, _ = io.WriteString(w, `{"nextPageToken":"more"}`)
	})
	if models, err := endless.ListModels(context.Background()); err != nil || len(models) != 0 || pages > 20 {
		t.Errorf("a list without end: %d pages, err = %v", pages, err)
	}
	refused := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	if _, err := refused.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v", err)
	}
	broken := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") })
	if _, err := broken.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "not a model list") {
		t.Errorf("err = %v", err)
	}
	vertex := newClient(t, config.ProtocolVertex, "", func(http.ResponseWriter, *http.Request) { t.Error("Vertex AI was asked for models") })
	if _, err := vertex.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "Vertex AI") {
		t.Errorf("err = %v", err)
	}
}

func TestEmbed(t *testing.T) {
	t.Parallel()
	const vertexModels = "/v1/projects/my-project/locations/europe-west1/publishers/google/models/"
	for _, tc := range []struct {
		protocol, model string
		answers, want   []string
	}{
		{config.ProtocolGemini, "gemini-embedding-2",
			[]string{`{"embeddings":[{"values":[1,0.5]},{"values":[2,0.5]}],"usageMetadata":{"promptTokenCount":7}}`},
			[]string{`/v1beta/models/gemini-embedding-2:batchEmbedContents {"requests":[` +
				`{"model":"models/gemini-embedding-2","content":{"parts":[{"text":"a"}]}},{"model":"models/gemini-embedding-2","content":{"parts":[{"text":"b"}]}}]}`}},
		{config.ProtocolVertex, "gemini-embedding-2",
			[]string{`{"embedding":{"values":[1,0.5]},"usageMetadata":{"promptTokenCount":3},"truncated":false}`, `{"embedding":{"values":[2,0.5]},"usageMetadata":{"promptTokenCount":4}}`},
			[]string{vertexModels + `gemini-embedding-2:embedContent {"content":{"parts":[{"text":"a"}]}}`, vertexModels + `gemini-embedding-2:embedContent {"content":{"parts":[{"text":"b"}]}}`}},
		{config.ProtocolVertex, "gemini-embedding-001",
			[]string{`{"predictions":[{"embeddings":{"values":[1,0.5],"statistics":{"token_count":3,"truncated":false}}}]}`, `{"predictions":[{"embeddings":{"values":[2,0.5],"statistics":{"token_count":4.0}}}]}`},
			[]string{vertexModels + `gemini-embedding-001:predict {"instances":[{"content":"a"}]}`, vertexModels + `gemini-embedding-001:predict {"instances":[{"content":"b"}]}`}},
		// docs.cloud.google.com/gemini-enterprise-agent-platform/reference/models/text-embeddings-api
		{config.ProtocolVertex, "text-embedding-005",
			[]string{`{"predictions":[{"embeddings":{"values":[1,0.5],"statistics":{"token_count":3,"truncated":false}}}]}`, `{"predictions":[{"embeddings":{"values":[2,0.5],"statistics":{"token_count":4.0}}}]}`},
			[]string{vertexModels + `text-embedding-005:predict {"instances":[{"content":"a"}]}`, vertexModels + `text-embedding-005:predict {"instances":[{"content":"b"}]}`}},
	} {
		t.Run(tc.protocol+" "+tc.model, func(t *testing.T) {
			t.Parallel()
			var got []string
			client := newClient(t, tc.protocol, "", func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_, _ = io.WriteString(w, tc.answers[len(got)])
				got = append(got, fmt.Sprintf("%s %s", r.URL, body))
			})
			vectors, usage, err := client.EmbedWithUsage(context.Background(), tc.model, []string{"a", "b"})
			if err != nil || !reflect.DeepEqual(vectors, [][]float32{{1, 0.5}, {2, 0.5}}) || usage != (llm.TokenUsage{InputTokens: 7}) {
				t.Errorf("vectors = %v, usage = %+v, err = %v", vectors, usage, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("requests = %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestEmbedFailures(t *testing.T) {
	t.Parallel()
	none := newClient(t, config.ProtocolGemini, "", func(http.ResponseWriter, *http.Request) { t.Error("nothing to embed") })
	if vectors, err := none.Embed(context.Background(), "m", nil); err != nil || len(vectors) != 0 {
		t.Errorf("vectors = %v, err = %v", vectors, err)
	}
	for _, body := range []string{`{}`, `{"embeddings":[{"values":[1]}]}`, `{"embeddings":[{"values":[1]},{}]}`, `{"embeddings":[{"values":[1]},{"values":[1]},{"values":[1]}]}`} {
		client := newClient(t, config.ProtocolGemini, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		if vectors, err := client.Embed(context.Background(), "m", []string{"a", "b"}); err == nil {
			t.Errorf("%s gave %v", body, vectors)
		}
	}
	// What was embedded before the failure is paid for.
	asks := 0
	client := newClient(t, config.ProtocolVertex, "", func(w http.ResponseWriter, _ *http.Request) {
		if asks++; asks > 1 {
			http.Error(w, `{"error":{"code":400,"message":"too long"}}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"embedding":{"values":[1]},"usageMetadata":{"promptTokenCount":3}}`)
	})
	if _, usage, err := client.EmbedWithUsage(context.Background(), "gemini-embedding-2", []string{"a", "b"}); err == nil || err.Error() != "API 400: too long" || usage.InputTokens != 3 {
		t.Errorf("usage = %+v, err = %v", usage, err)
	}
}
