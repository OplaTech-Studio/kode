package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// kode --help: exit 1 is for an "incomplete -p turn". A reply the provider
// blocked, or one with no text at all, is not a completed turn.
func TestPrintModeReportsRepliesWithoutAnAnswer(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{
		{"blocked by the content filter", `data: {"choices":[{"delta":{"content":"Partial ans"},"finish_reason":"content_filter"}]}`},
		{"empty reply", `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSSEServer(t, func(int, int) []string {
				return []string{tc.frame, `data: [DONE]`}
			})
			homeDir := filepath.Join(t.TempDir(), "home")
			writeTestProviderConfig(t, homeDir, srv.URL)
			t.Setenv("KODE_HOME", homeDir)
			var out, errBuf bytes.Buffer
			code := runCLI([]string{"--cwd", t.TempDir(), "--output-format", "json", "-p", "hi"}, nil, strings.NewReader(""), &out, &errBuf)
			if code == 0 {
				t.Fatalf("exit 0, stderr=%q, stdout=%s", errBuf.String(), out.String())
			}
		})
	}
}

// A provider that never answers is a failed request, not something the user
// interrupted; scripts read the subtype to decide whether to retry.
func TestPrintModeProviderTimeoutIsNotAnInterrupt(t *testing.T) {
	release := make(chan struct{})
	srv := newFakeSSEServer(t, func(int, int) []string {
		<-release
		return nil
	})
	t.Cleanup(func() { close(release) })
	homeDir := t.TempDir()
	yaml := "providers:\n  default:\n    base_url: \"" + srv.URL + "\"\n    api_key_env: \"KODE_API_KEY\"\n    timeout: 1s\nmodels:\n  main:\n    provider: \"default\"\n    model: \"test-main\"\n    context_window: 100000\n"
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KODE_HOME", homeDir)
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"--cwd", t.TempDir(), "--output-format", "json", "-p", "hi"}, nil, strings.NewReader(""), &out, &errBuf)
	evs, _ := decodeNDJSONLines(t, out.String())
	if code != 1 || evs[0].Subtype == "error_interrupted" {
		t.Fatalf("nobody interrupted anything; exit=%d stdout=%s", code, out.String())
	}
}

// What a session says to do about a conversation that is too long are commands of a session.
func TestPrintModeSaysWhatToDoAboutAPromptThatIsTooLong(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 8192 tokens","code":"context_length_exceeded"}}`)
	}))
	t.Cleanup(srv.Close)
	homeDir := filepath.Join(t.TempDir(), "home")
	writeTestProviderConfig(t, homeDir, srv.URL)
	t.Setenv("KODE_HOME", homeDir)
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"--cwd", t.TempDir(), "-p", "hi"}, nil, strings.NewReader(""), &out, &errBuf)
	if said := errBuf.String(); code != 1 || !strings.Contains(said, "send less, or name a model with a larger context window with --model") || strings.Contains(said, "/compact") {
		t.Errorf("exit %d, it says %q", code, said)
	}
}
