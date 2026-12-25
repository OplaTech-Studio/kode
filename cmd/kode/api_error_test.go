package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestREPLShowsARetiredModelErrorOnOneLineWithAModelHint(t *testing.T) {
	t.Parallel()

	const body = `{"error":{"message":"Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead.","type":"invalid_request_error","param":"model","code":"model_not_found"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir}, strings.NewReader("hello\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	// The block wraps at the terminal width; compare it unwrapped.
	got := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"✗ API 410: Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead. the model",
		`the model "test-main" is not available — pick another with /model or set models.main.model in ~/.kode/config.yaml`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "invalid_request_error") {
		t.Errorf("raw JSON body reached the terminal:\n%s", got)
	}

	err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hello"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.HasPrefix(err.Error(), "API 410: Muse Spark") || !strings.Contains(modelErrorHint(err), `"test-main"`) {
		t.Fatalf("-p error = %v (hint %q), want the one-line API message and a model hint", err, modelErrorHint(err))
	}
}

func TestModelErrorHintIsEmptyForOtherErrors(t *testing.T) {
	t.Parallel()
	broke := llm.NewAPIError(&httpclient.StatusError{StatusCode: http.StatusPaymentRequired, Body: `{"error":{"message":"Insufficient Balance"}}`}, "deepseek-flash")
	if hint := modelErrorHint(broke); !strings.Contains(hint, "no credit left") {
		t.Errorf("without credit the hint is %q", hint)
	}
	if hint := modelErrorHint(context.Canceled); hint != "" {
		t.Fatalf("hint for a non-API error = %q, want none", hint)
	}
}
