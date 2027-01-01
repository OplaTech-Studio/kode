package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// What a model at home remembers is what its server gives it. The answers are those of the
// documentation of Ollama, with other names and settings.
func TestOllamaTellsWhatItsModelsRemember(t *testing.T) {
	t.Parallel()
	show := func(settings, can, more string) string {
		return `{"parameters": "temperature 0.7\n` + settings + `", "capabilities": [` + can + `],` + more + `
			"model_info": {"gemma4.attention.head_count": 8, "gemma4.context_length": 131072, "general.architecture": "gemma4"}}`
	}
	shown := map[string]string{
		"runs:latest":    show("num_ctx 2048", `"completion", "tools", "vision"`, ""),
		"set:8b":         show("num_ctx 32000", `"completion", "tools", "thinking"`, `"thinking": {"values": [false, "low", "high"], "default": "low"},`),
		"told:8b":        show("", `"completion", "tools"`, `"serving_context_length": 64000,`),
		"nobody-says:8b": show("", `"completion", "tools"`, ""),
		"no-tools:8b":    show("", `"completion"`, ""),
		"words:latest":   show("", `"embedding"`, ""),
		"cloud:latest":   show("", `"completion", "tools"`, ""),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"models": [{"name": "runs:latest"}, {"name": "set:8b"}, {"name": "told:8b"}, {"name": "nobody-says:8b"}, {"name": "no-tools:8b"},
			{"name": "words:latest"}, {"name": "cloud:latest", "remote_host": "https://ollama.com:443"}, {"name": "broken:8b"}]}`)
	})
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"models": [{"name": "runs:latest", "context_length": 4096}]}`)
	})
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) {
		var asked struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&asked); err != nil || shown[asked.Model] == "" {
			http.Error(w, `{"error": "not found"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, shown[asked.Model])
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient(Options{BaseURL: srv.URL + "/v1"})

	entries, err := gatherOllama(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, m := range catalogOf("http://localhost:11434/v1").models(entries, asking{}) {
		got.WriteString("\n" + told(m))
	}
	const want = `
broken:8b | context 0 | no price
cloud:latest | context 131072 | no price | images false
no-tools:8b | context 0 | of 131072 | no price | images false | unfit: no tools
nobody-says:8b | context 0 | of 131072 | no price | images false
runs:latest | context 4096 | no price | images true
set:8b | context 32000 | no price | images false | levels low high
told:8b | context 64000 | no price | images false`
	if got.String() != want {
		t.Errorf("it reads%s\nwant%s", got.String(), want)
	}
}

// Where the better address of a provider is gone, its plain list is read. One that does not answer
// at all is asked once.
func TestTheListThatEveryProviderHas(t *testing.T) {
	t.Parallel()
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `[{"id": "plain", "context_length": 32000}]`)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Options{BaseURL: srv.URL + "/v1", APIKey: config.NewSecret("made-up")})
	cat := catalog{lists: []string{"/api/v1/models", "/api/v0/models"}, gather: gatherOllama, read: readLMStudio}
	entries, err := c.entriesOf(t.Context(), cat)
	if err != nil || len(entries) != 1 || asked != 4 {
		t.Errorf("%d requests give %v, %v", asked, entries, err)
	}
	if models := cat.models(entries, asking{}); len(models) != 1 || models[0].ContextWindow != 32000 {
		t.Errorf("it reads %+v", models)
	}
	srv.Close()
	if _, err := c.entriesOf(t.Context(), cat); err == nil || !strings.Contains(err.Error(), "GET /models") {
		t.Errorf("a server that is down: %v", err)
	}
}
