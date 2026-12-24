package anthropic_test

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// The fields are those of https://platform.claude.com/docs/en/api/models/list.
func TestListModelsReadsAllPages(t *testing.T) {
	t.Parallel()
	const yes, no = `{"supported":true}`, `{"supported":false}`
	effort := func(all, high string) string {
		return `{"supported":true,"low":` + all + `,"medium":` + all + `,"high":` + high + `,"xhigh":null,"max":` + yes + `}`
	}
	pages := map[string]string{
		"": `{"data":[
			{"type":"model","id":"claude-opus-5-6","display_name":"Claude Opus 5.6","max_input_tokens":1000000,"max_tokens":128000,
				"capabilities":{"effort":` + effort(yes, yes) + `,"image_input":` + yes + `,"thinking":{"supported":true,"types":{"enabled":` + no + `}}}},
			{"type":"model","id":"claude-haiku-4-5-20251001","max_input_tokens":200000,
				"capabilities":{"effort":{"supported":false,"low":` + no + `},"image_input":` + no + `,"thinking":{"supported":true,"types":{"enabled":` + yes + `}}}}
			],"has_more":true,"first_id":"claude-opus-5-6","last_id":"claude-haiku-4-5-20251001"}`,
		"claude-haiku-4-5-20251001": `{"data":[
			{"type":"model","id":"claude-a","max_input_tokens":0,"capabilities":null},
			{"type":"model","id":"claude-opus-5-6"},
			{"type":"model","id":"bad\nname"},
			{"type":"model","id":"claude-b","capabilities":{"effort":` + effort(yes, no) + `}}
			],"has_more":false,"last_id":"claude-b"}`,
	}
	requests := 0
	client := clientFor(t, "/v1/", func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/models" || r.URL.Query().Get("limit") != "1000" || r.Header.Get("X-Api-Key") != testKey || r.Header.Get("Anthropic-Version") == "" {
			t.Errorf("%s with %v", r.URL, r.Header)
		}
		_, _ = io.WriteString(w, pages[r.URL.Query().Get("after_id")])
	})
	got, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.ModelInfo{
		{ID: "claude-a"},
		{ID: "claude-b", Efforts: []string{"low", "medium", "max"}},
		{ID: "claude-haiku-4-5-20251001", ContextWindow: 200_000, VisionKnown: true, Efforts: []string{"low", "medium", "high"}},
		{ID: "claude-opus-5-6", ContextWindow: 1_000_000, Vision: true, VisionKnown: true, Efforts: []string{"low", "medium", "high", "max"}},
	}
	if !reflect.DeepEqual(got, want) || requests != 2 {
		t.Errorf("after %d requests:\n got %+v\nwant %+v", requests, got, want)
	}
}

func TestListModelsFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"wrong key":              {401, `{"type":"error","error":{"type":"authentication_error","message":"` + testKey + `"}}`, "HTTP 401"},
		"another kind of page":   {200, `<html>`, "not a model list"},
		"a list that never ends": {200, `{"data":[{"id":"claude-a"}],"has_more":true,"last_id":"claude-a"}`, "never ends"},
	} {
		requests := 0
		client := clientFor(t, "", func(w http.ResponseWriter, _ *http.Request) {
			requests++
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		_, err := client.ListModels(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), testKey) || requests > 100 {
			t.Errorf("%s: err = %v after %d requests", name, err, requests)
		}
	}
}
