package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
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

// A refused key ends no work where a backup is set, and is not hidden by it either: what to
// repair stands in the conversation, and under the input box for as long as it is so.
func TestABackupAnswersWhereTheKeyIsRefused(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/main/") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range sseAnswerFrames("still here") {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	home, repo := newTUITestRepo(t, srv.URL+"/main", "    fallbacks: [spare, backup]\n  choices:\n    - {model: spare, context_window: 50000}\n    - {provider: other, model: backup, context_window: 50000}\n"+
		"ui:\n  tui: fullscreen\n  prompt_suggestions: off\n")
	raw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err == nil {
		other := strings.Replace(string(raw), "models:\n", "  other:\n    base_url: \""+srv.URL+"/other\"\n    api_key_env: \"KODE_API_KEY\"\nmodels:\n", 1)
		err = os.WriteFile(filepath.Join(home, "config.yaml"), []byte(other), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	send, out, end := openSession(t, cliOptions{CWD: repo, HomeDir: home})
	send("are you there?\r")
	waitForOutput(t, out, "still here")
	waitForOutput(t, out, "test-main: key refused, /provider") // in the footer
	end()
	if got := out.String(); !strings.Contains(got, "test-main is unavailable (API 401: Invalid API key); backup takes over") || strings.Contains(got, "spare takes over") {
		t.Errorf("the user reads\n%s", got)
	}
}

// While the backup answers, the model that the user chose stays the one of the session: it is
// what the next process begins with, and a provider that they repair is asked again at once.
func TestABackupIsNoChoiceOfTheUser(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1", "    fallbacks: [backup]\n  choices:\n    - {model: backup, context_window: 50000}\n")
	opts := cliOptions{CWD: repo, HomeDir: home}
	a, err := newApp(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	_, main, err := a.LLMRouter.Main()
	if err != nil || !a.LLMRouter.FailOver(main, llm.NewAPIError(&httpclient.StatusError{StatusCode: http.StatusForbidden}, "test-main"), false) {
		t.Fatalf("no backup takes over: %v", err)
	}
	s := newSupervisor(home)
	t.Cleanup(s.Close)
	if row, err := s.newRow(t.Context(), a, opts); err != nil || row.Model != "test-main" {
		t.Errorf("the next process begins with %q, %v", row.Model, err)
	}
	if _, err := a.reloadProviders(opts); err != nil || a.LLMRouter.ModelsSnapshot().Main.Model != "test-main" {
		t.Errorf("after /provider %s answers, %v", a.LLMRouter.ModelsSnapshot().Main.Model, err)
	}
}

// The main model need not be one of the choices, also when it has a backup.
func TestAnotherModelCanBeNamedBesideABackup(t *testing.T) {
	t.Parallel()
	home, repo := newTUITestRepo(t, "http://127.0.0.1:1", "    fallbacks: [backup]\n  choices:\n    - {model: backup, context_window: 50000}\n")
	a, err := newApp(cliOptions{CWD: repo, HomeDir: home, ModelOverride: "backup"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if models := a.LLMRouter.ModelsSnapshot(); models.Main.Model != "backup" || !models.Offers(config.ModelSpec{Model: "test-main"}) {
		t.Errorf("the models are %+v", models)
	}
}

// Where a model stops in the middle of its answer for good and another one takes over, the
// answer of that one is printed as it is.
func TestPrintHasNothingOfAnAnswerThatBrokeOff(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if body.Model == "test-main" {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"half of it"}}]}`+"\n\ndata: {\"choices\n\n")
			return
		}
		for _, frame := range sseAnswerFrames("all of it") {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	home, repo := newTUITestRepo(t, srv.URL, "    fallbacks: [backup]\n  choices:\n    - {model: backup, context_window: 50000}\n")
	print := func(format string) string {
		var stdout, stderr bytes.Buffer
		if err := runApp(t.Context(), cliOptions{CWD: repo, HomeDir: home, PrintPrompt: "go", OutputFormat: format}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		return stdout.String()
	}
	if got := print(outputFormatText); strings.TrimSpace(got) != "all of it" {
		t.Errorf("as text: %q", got)
	}
	// What was streamed stands; the last word had not gone out yet.
	if got := print(outputFormatStreamJSON); strings.Contains(got, "itall") || !strings.Contains(got, `"result":"all of it"`) {
		t.Errorf("as a stream: %s", got)
	}
}

func TestBackupTakesOverImmediatelyWhenCreditIsExhausted(t *testing.T) {
	t.Parallel()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		asked = append(asked, body.Model)
		if body.Model == "test-main" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"credit_balance_exhausted","message":"Your credit balance is too low."}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range sseAnswerFrames("from backup") {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	home, repo := newTUITestRepo(t, srv.URL, "    fallbacks: [backup]\n  choices:\n    - {model: backup, context_window: 50000}\n")
	var stdout, stderr bytes.Buffer
	if err := runApp(t.Context(), cliOptions{CWD: repo, HomeDir: home, PrintPrompt: "go", OutputFormat: outputFormatText}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	if got := fmt.Sprint(asked); got != "[test-main backup]" {
		t.Errorf("asked %s, want [test-main backup]", got)
	}
	if strings.TrimSpace(stdout.String()) != "from backup" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "from backup")
	}
	if got := stderr.String(); !strings.Contains(got, "no credit left") || !strings.Contains(got, "backup takes over") {
		t.Errorf("stderr = %q, want credit hint and failover notice", got)
	}
}
