package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPrintGoesOnWithTheFallbackModel(t *testing.T) {
	t.Parallel()

	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		asked = append(asked, body.Model)
		if body.Model == "test-main" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"overloaded\u001b[2J, key sk-live-0123456789abcdef0123456789abcdef"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"still here"}}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":0}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	_, repo := newTUITestRepo(t, srv.URL, "")
	home := t.TempDir()
	writePricedProviderConfig(t, home, srv.URL)
	appendConfig(t, home, "    fallbacks: [backup]\n  choices:\n    - {model: backup, context_window: 50000, pricing: {input_per_1m: 7, output_per_1m: 9}}\n")

	opts, err := parseFlags([]string{"--output-format", "json", "-p", "go"})
	if err != nil {
		t.Fatal(err)
	}
	opts.CWD, opts.HomeDir = repo, home
	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), opts, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(asked); got != "[test-main test-main test-main backup]" {
		t.Errorf("asked %s", got)
	}
	events, _ := decodeNDJSONLines(t, stdout.String())
	if last := events[len(events)-1]; last.Result != "still here" || last.CostUSD < 0.0069 || last.CostUSD > 0.0071 {
		t.Errorf("result %+v, want the fallback's answer at its price", last)
	}
	if got := stderr.String(); !strings.Contains(got, "test-main is unavailable") || !strings.Contains(got, "backup takes over") || strings.Contains(got, "\x1b[2J") || strings.Contains(got, "0123456789abcdef") {
		t.Errorf("notice %q", got)
	}
}
