package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func waitForLockedBuf(t *testing.T, buf *lockedTestBuf, substr string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), substr) {
			time.Sleep(50 * time.Millisecond) // keys that come before a dialog is painted are dropped
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", substr, buf.String())
}

func TestFirstRunAutoOnboardingPersistsAndChatsInSameSession(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")

	var receivedModel atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		receivedModel.Store(body.Model)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range []string{
			`data: {"choices":[{"delta":{"content":"hello from onboarded provider"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5}}`,
			`data: [DONE]`,
		} {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "fresh-kode-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "custom\r")
		waitForLockedBuf(t, &outBuf, "Base URL")
		_, _ = io.WriteString(inW, srv.URL+"\r")
		waitForLockedBuf(t, &outBuf, "Main model")
		_, _ = io.WriteString(inW, "local-onboard-model\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone URL")
		_, _ = io.WriteString(inW, "\r")
		// Wait for banner showing the freshly configured model, then chat immediately without restart!
		waitForLockedBuf(t, &outBuf, "local-onboard-model")
		waitForLockedBuf(t, &outBuf, "? for shortcuts")
		_, _ = io.WriteString(inW, "say hi\r")
		waitForLockedBuf(t, &outBuf, "hello from onboarded provider")
		_, _ = io.WriteString(inW, "/quit\r")
	}()

	err := runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp auto-onboarding E2E: %v", err)
	}

	if gotModel, _ := receivedModel.Load().(string); gotModel != "local-onboard-model" {
		t.Fatalf("server saw model = %q, want local-onboard-model", gotModel)
	}
	cfgInfo, err := os.Stat(filepath.Join(homeDir, "config.yaml"))
	if err != nil {
		t.Fatalf("config.yaml missing after onboarding: %v", err)
	}
	if cfgInfo.Mode().Perm() != 0o600 {
		t.Errorf("config.yaml mode = %o, want 0600", cfgInfo.Mode().Perm())
	}
}

func TestInitCommandSavesSecretAndEscCancelsWithoutFiles(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")

	t.Run("kode init saves config.yaml and masked .env key", func(t *testing.T) {
		base := t.TempDir()
		homeDir := filepath.Join(base, "kode-home")
		repoDir := filepath.Join(base, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}

		inR, inW := io.Pipe()
		var outBuf lockedTestBuf
		go func() {
			defer func() { _ = inW.Close() }()
			waitForLockedBuf(t, &outBuf, "Custom base URL")
			_, _ = io.WriteString(inW, "\r") // OpenAI
			waitForLockedBuf(t, &outBuf, "API key for api.openai.com")
			_, _ = io.WriteString(inW, "sk-init-rejected\r")
			waitForLockedBuf(t, &outBuf, "rejected this key (HTTP 401)")
			_, _ = io.WriteString(inW, "sk-init-secret-777\r")
			waitForLockedBuf(t, &outBuf, "Main model")
			_, _ = io.WriteString(inW, "\r") // default gpt-4.1
			waitForLockedBuf(t, &outBuf, "Memory Zone URL")
			_, _ = io.WriteString(inW, "\r")
		}()

		keys := &fakeModelsEndpoint{accept: "sk-init-secret-777"}
		err := runApp(context.Background(), cliOptions{
			CWD:               repoDir,
			HomeDir:           homeDir,
			RunInit:           true,
			Terminal:          ui.Terminal(fakeAppTTY{}),
			KeyCheckTransport: keys,
		}, inR, &outBuf, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("runApp kode init: %v", err)
		}

		if strings.Contains(outBuf.String(), "sk-init-secret-777") || strings.Contains(outBuf.String(), "sk-init-rejected") {
			t.Fatalf("kode init echoed raw API key to terminal")
		}
		if got := keys.calls(); len(got) != 4 || got[0] != "https://api.openai.com/v1/models" || len(slices.Compact(got)) != 1 {
			t.Fatalf("requests = %q, want GET https://api.openai.com/v1/models for each key, for none and for the list", got)
		}
		if !strings.Contains(outBuf.String(), "saved "+homeDir+"/config.yaml and "+homeDir+"/.env") {
			t.Errorf("summary should name the real kode home:\n%s", outBuf.String())
		}
		cfgBytes, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
		if err != nil {
			t.Fatalf("read config.yaml: %v", err)
		}
		if strings.Contains(string(cfgBytes), "sk-init-secret-777") {
			t.Fatalf("config.yaml must never contain raw API key")
		}
		envBytes, err := os.ReadFile(filepath.Join(homeDir, ".env"))
		if err != nil {
			t.Fatalf("read .env: %v", err)
		}
		if !strings.Contains(string(envBytes), "KODE_API_KEY=sk-init-secret-777") {
			t.Fatalf(".env missing saved API key:\n%s", string(envBytes))
		}
		envInfo, _ := os.Stat(filepath.Join(homeDir, ".env"))
		if envInfo.Mode().Perm() != 0o600 {
			t.Errorf(".env mode = %o, want 0600", envInfo.Mode().Perm())
		}
	})

	t.Run("Esc cancels kode init without writing files", func(t *testing.T) {
		base := t.TempDir()
		homeDir := filepath.Join(base, "untouched-home")
		repoDir := filepath.Join(base, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}

		inR, inW := io.Pipe()
		var outBuf lockedTestBuf
		go func() {
			defer func() { _ = inW.Close() }()
			waitForLockedBuf(t, &outBuf, "Custom base URL")
			_, _ = io.WriteString(inW, "\x1b")
		}()

		err := runApp(context.Background(), cliOptions{
			CWD:      repoDir,
			HomeDir:  homeDir,
			RunInit:  true,
			Terminal: ui.Terminal(fakeAppTTY{}),
		}, inR, &outBuf, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("runApp kode init cancel: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(homeDir, "config.yaml")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("expected no config.yaml on Esc cancel, got err=%v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(homeDir, ".env")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("expected no .env on Esc cancel, got err=%v", statErr)
		}
	})

	t.Run("kode init fails fast without an interactive terminal", func(t *testing.T) {
		base := t.TempDir()
		repoDir := filepath.Join(base, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := runApp(context.Background(), cliOptions{
			CWD:     repoDir,
			HomeDir: filepath.Join(base, "home"),
			RunInit: true,
		}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
			t.Fatalf("expected interactive terminal error, got %v", err)
		}
	})
}

func TestSlashSetupLiveSwitchesProviderMidSession(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")
	t.Setenv("KODE_MAIN_MODEL", "")

	var hitsA, hitsB atomic.Int32
	var modelB atomic.Value
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-A\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srvA.Close)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // lists no models
			http.NotFound(w, r)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		modelB.Store(body.Model)
		hitsB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-B-live\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srvB.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srvA.URL)

	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "? for shortcuts")
		_, _ = io.WriteString(inW, "/setup\r")
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "custom\r")
		waitForLockedBuf(t, &outBuf, "Base URL")
		_, _ = io.WriteString(inW, srvB.URL+"\r")
		waitForLockedBuf(t, &outBuf, "Main model")
		_, _ = io.WriteString(inW, "model-b\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone URL")
		_, _ = io.WriteString(inW, "\r")
		waitForLockedBuf(t, &outBuf, "--model overrides the saved model; this session uses flag-model")
		_, _ = io.WriteString(inW, "hello after setup\r")
		waitForLockedBuf(t, &outBuf, "from-B-live")
		_, _ = io.WriteString(inW, "/quit\r")
	}()

	// --model holds for the whole session, setup or not.
	err := runApp(context.Background(), cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		ModelOverride: "flag-model",
		Terminal:      ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp /setup E2E: %v", err)
	}
	if got, _ := modelB.Load().(string); got != "flag-model" {
		t.Errorf("model after /setup = %q, want the --model flag-model", got)
	}
	if hitsA.Load() != 0 {
		t.Errorf("expected 0 hits on old provider srvA after /setup, got %d", hitsA.Load())
	}
	if hitsB.Load() != 1 {
		t.Errorf("expected 1 hit on new provider srvB after /setup, got %d", hitsB.Load())
	}
}

// fakeModelsEndpoint stands in for a provider's GET /models during setup's
// key check: the accepted key gets 200, any other 401.
type fakeModelsEndpoint struct {
	accept string
	mu     sync.Mutex
	urls   []string
}

func (f *fakeModelsEndpoint) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.urls = append(f.urls, r.URL.String())
	f.mu.Unlock()
	code := http.StatusUnauthorized
	if r.Header.Get("Authorization") == "Bearer "+f.accept || r.URL.Hostname() == "localhost" { // Ollama asks for no key
		code = http.StatusOK
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"data":[]}`)), Header: http.Header{}, Request: r}, nil
}

func (f *fakeModelsEndpoint) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.urls)
}

func TestCheckKey(t *testing.T) {
	t.Parallel()

	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { otherHits.Add(1) }))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/models" && r.Header.Get("X-Goog-Api-Key") != "goog-good" {
			http.Error(w, `{"error":{"code":400,"message":"API key not valid."}}`, http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/v1/models" && r.URL.Path != "/v1beta/models" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") + r.Header.Get("X-Api-Key") + r.Header.Get("X-Goog-Api-Key") {
		case "Bearer sk-good", "sk-ant-good", "goog-good":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case "Bearer sk-redirect":
			http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
		case "Bearer sk-forbidden":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)

	checkKey := func(protocol, baseURL, key string, rt http.RoundTripper) ui.KeyCheck {
		return cliOptions{KeyCheckTransport: rt}.checkKey(context.Background(), config.ProviderConfig{Protocol: protocol, BaseURL: baseURL, APIKey: config.NewSecret(key)})
	}
	for _, tc := range []struct {
		name, protocol, base, key string
		want                      ui.KeyCheck
	}{
		{"accepted", config.ProtocolOpenAI, "/v1/", "sk-good", ui.KeyCheck{}},
		{"401 rejects", config.ProtocolOpenAI, "/v1", "sk-bad", ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}},
		{"403 rejects", config.ProtocolOpenAI, "/v1", "sk-forbidden", ui.KeyCheck{Rejected: true, Detail: "HTTP 403"}},
		{"404 only warns", config.ProtocolOpenAI, "/nope", "sk-good", ui.KeyCheck{Detail: "GET /models answered HTTP 404"}},
		{"redirect is not followed", config.ProtocolOpenAI, "/v1", "sk-redirect", ui.KeyCheck{Detail: "GET /models answered HTTP 302"}},
		{"Anthropic accepts", config.ProtocolAnthropic, "", "sk-ant-good", ui.KeyCheck{}},
		{"Anthropic rejects", config.ProtocolAnthropic, "", "sk-bad", ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}},
		{"Gemini accepts", config.ProtocolGemini, "", "goog-good", ui.KeyCheck{}},
		{"Gemini rejects", config.ProtocolGemini, "", "sk-bad", ui.KeyCheck{Rejected: true, Detail: "HTTP 400"}},
		{"Vertex AI has no list", config.ProtocolVertex, "", "x", ui.KeyCheck{Detail: "models are not listed by Vertex AI; give the name of one, such as gemini-3.8-flash"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := checkKey(tc.protocol, srv.URL+tc.base, tc.key, nil); got != tc.want {
				t.Errorf("checkKey = %+v, want %+v", got, tc.want)
			}
		})
	}
	if otherHits.Load() != 0 {
		t.Errorf("the key followed a redirect to another host")
	}

	t.Run("never sent over plain http to another host", func(t *testing.T) {
		t.Parallel()
		rec := &fakeModelsEndpoint{accept: "sk-good"}
		got := checkKey(config.ProtocolOpenAI, "http://evil.example/v1", "sk-good", rec)
		if got.Rejected || !strings.Contains(got.Detail, "must use https") || len(rec.calls()) != 0 {
			t.Errorf("checkKey = %+v, requests %q; want no request", got, rec.calls())
		}
	})

	t.Run("network error only warns", func(t *testing.T) {
		t.Parallel()
		got := checkKey(config.ProtocolOpenAI, "http://127.0.0.1:1/v1", "sk-good", nil)
		if got.Rejected || got.Detail == "" {
			t.Errorf("checkKey = %+v, want a warning", got)
		}
	})
}

// OpenRouter and others show their models to everybody, also to one with a wrong key.
func TestAWrongKeyIsRefusedWhereTheModelsArePublic(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models":
			_, _ = io.WriteString(w, `{"data":[]}`)
		case r.Header.Get("Authorization") != "Bearer sk-good":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusBadRequest) // the message has no model
		}
	}))
	t.Cleanup(srv.Close)
	for key, want := range map[string]ui.KeyCheck{"sk-good": {}, "sk-bad": {Rejected: true, Detail: "HTTP 401"}, "": {}} {
		p := config.ProviderConfig{Protocol: config.ProtocolOpenAI, BaseURL: srv.URL + "/v1", APIKey: config.NewSecret(key)}
		if got := (cliOptions{}).checkKey(t.Context(), p); got != want {
			t.Errorf("checkKey with %q = %+v, want %+v", key, got, want)
		}
	}
}

func TestSetupWarnsWhenTheEnvironmentShadowsTheChoice(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "http://127.0.0.1:7/v1")
	t.Setenv("KODE_MAIN_MODEL", "env-model")

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "custom\r")
		waitForLockedBuf(t, &outBuf, "Base URL [")
		_, _ = io.WriteString(inW, "http://127.0.0.1:9/v1\r")
		waitForLockedBuf(t, &outBuf, "Main model")
		_, _ = io.WriteString(inW, "picked-model\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone URL")
		_, _ = io.WriteString(inW, "\r")
	}()
	if err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, RunInit: true, Terminal: ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp kode init: %v", err)
	}
	out := outBuf.String()
	for _, want := range []string{
		"KODE_BASE_URL (environment or " + homeDir + "/.env) overrides the saved base URL; this session uses http://127.0.0.1:7/v1",
		"KODE_MAIN_MODEL or the project .kode.yaml overrides the saved model; this session uses env-model",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
}

func TestFirstRunSetupRunsInsideFullscreen(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")
	t.Setenv("KODE_MAIN_MODEL", "")

	base := t.TempDir()
	homeDir := filepath.Join(base, "fresh-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "ollama\r")
		waitForLockedBuf(t, &outBuf, "Main model")
		_, _ = io.WriteString(inW, "\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone URL")
		_, _ = io.WriteString(inW, "\r")
		waitForLockedBuf(t, &outBuf, "? for shortcuts")
		_, _ = io.WriteString(inW, "\x04")
	}()
	if err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, Terminal: smallTTY{80, 30}, OutputTerminal: true, KeyCheckTransport: &fakeModelsEndpoint{},
	}, inR, &outBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp first run: %v", err)
	}
	out := outBuf.String()
	enter, setup := strings.Index(out, "\x1b[?1049h"), strings.Index(out, "kode setup")
	if enter < 0 || setup < enter {
		t.Fatalf("setup ran before fullscreen started (alt screen at %d, setup at %d)", enter, setup)
	}
	// Leaving fullscreen prints the conversation, wizard and result included.
	// The 80-column transcript wraps the temp-dir path wherever its length
	// lands, so the comparison ignores whitespace and line breaks.
	transcript := out[strings.LastIndex(out, "\x1b[?1049l"):]
	flat := strings.Join(strings.Fields(transcript), "")
	for _, want := range []string{"kode setup", "Provider: Ollama (local)", "Main model", "✓ saved", "fresh-home/config.yaml: Ollama (local) ·"} {
		if !strings.Contains(flat, strings.Join(strings.Fields(want), "")) {
			t.Errorf("conversation after fullscreen misses %q:\n%s", want, transcript)
		}
	}
	// The banner stands over the setup, once.
	if at := strings.Index(flat, "·cwd:"); at < 0 || at > strings.Index(flat, "kodesetup") || strings.Count(flat, "·cwd:") != 1 {
		t.Errorf("not one banner, over the setup:\n%s", transcript)
	}
}

func TestSlashProviderAddsAProviderTheSessionUsesAtOnce(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")
	t.Setenv("KODE_MAIN_MODEL", "")

	var modelA atomic.Value
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // /model asks for its list
			http.NotFound(w, r)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		modelA.Store(body.Model)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-A\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srvA.Close)

	var mu sync.Mutex
	var seenB []string
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/v1/models" {
			if auth != "Bearer sk-b" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"data": [{"id": "model-b", "context_length": 64000}]}`)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seenB = append(seenB, body.Model+" "+auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-B\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srvB.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srvA.URL)

	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		steps := []struct{ wait, send string }{
			{"? for shortcuts", "/provider\r"},
			{"+ Add provider…", "\x1b[B\r"},
			{"Custom base URL…", strings.Repeat("\x1b[B", len(ui.ProviderPresets())) + "\r"},
			{"base URL", srvB.URL + "/v1\r"},
			{"provider name", "\r"},
			{"API key for 127.0.0.1", "sk-bad\r"},
			{"rejected this key", "sk-b\r"},
			{"choose a model of local now?", "n"},
			{"added provider local", "hello one\r"},
			{"from-A", "/model\r"},
			{"Select a model", "model-b"},
			{"1 found", "\r"},
			{"model set to model-b", "hello two\r"},
			{"from-B", "/quit\r"},
		}
		for _, s := range steps {
			waitForLockedBuf(t, &outBuf, s.wait)
			_, _ = io.WriteString(inW, s.send)
		}
	}()

	err := runApp(context.Background(), cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		ModelOverride: "flag-model",
		Terminal:      ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp /provider: %v", err)
	}
	if got, _ := modelA.Load().(string); got != "flag-model" {
		t.Errorf("model after /provider = %q, want --model flag-model kept", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenB) != 1 || seenB[0] != "model-b Bearer sk-b" {
		t.Errorf("new provider saw %q", seenB)
	}
	if strings.Contains(outBuf.String(), "sk-b") || strings.Contains(outBuf.String(), "sk-bad") {
		t.Error("the key was printed")
	}
	dotEnv, err := os.ReadFile(filepath.Join(homeDir, ".env"))
	if err != nil || string(dotEnv) != "KODE_LOCAL_API_KEY=sk-b\n" {
		t.Errorf(".env = %q, %v", dotEnv, err)
	}
	if fi, err := os.Stat(filepath.Join(homeDir, ".env")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf(".env mode = %v, %v", fi, err)
	}
	raw, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
	if err != nil || !strings.Contains(string(raw), "local:") || !strings.Contains(string(raw), "provider: local") {
		t.Errorf("config.yaml =\n%s", raw)
	}
}

func TestCheckRemoteServer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "Bearer rk-good" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	if got := (cliOptions{}).checkRemote(context.Background(), srv.URL, config.NewSecret("rk-good")); got != (ui.KeyCheck{}) {
		t.Errorf("checkRemote accepted = %+v, want empty", got)
	}
	if got := (cliOptions{}).checkRemote(context.Background(), srv.URL, config.NewSecret("rk-bad")); !got.Rejected || got.Detail != "HTTP 401" {
		t.Errorf("checkRemote rejected = %+v", got)
	}
	if got := (cliOptions{}).checkRemote(context.Background(), "http://evil.example", config.NewSecret("rk-good")); got.Rejected || !strings.Contains(got.Detail, "must use https") {
		t.Errorf("checkRemote plain http = %+v", got)
	}
}

func TestInitCommandWithOptionalMemoryZone(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")
	t.Setenv("KODE_REMOTE_MODE", "")
	t.Setenv("KODE_REMOTE_URL", "")
	t.Setenv("KODE_REMOTE_API_KEY", "")

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "ollama\r")
		waitForLockedBuf(t, &outBuf, "Main model")
		_, _ = io.WriteString(inW, "\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone URL")
		_, _ = io.WriteString(inW, "https://zone.example\r")
		waitForLockedBuf(t, &outBuf, "Memory Zone API key for zone.example")
		_, _ = io.WriteString(inW, "rk-onboard-secret\r")
	}()

	keys := &fakeModelsEndpoint{accept: "rk-onboard-secret"}
	err := runApp(context.Background(), cliOptions{
		CWD:               repoDir,
		HomeDir:           homeDir,
		RunInit:           true,
		Terminal:          ui.Terminal(fakeAppTTY{}),
		KeyCheckTransport: keys,
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp kode init with memory-zone: %v", err)
	}
	if strings.Contains(outBuf.String(), "rk-onboard-secret") {
		t.Fatalf("terminal output leaked Memory Zone API key")
	}
	if !strings.Contains(outBuf.String(), "Memory Zone: zone.example") {
		t.Errorf("summary missing memory-zone host:\n%s", outBuf.String())
	}
	if got := keys.calls(); len(got) == 0 || got[len(got)-1] != "https://zone.example/projects" {
		t.Errorf("remote key check calls = %q, want https://zone.example/projects last", got)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfgBytes), "mode: sync") || !strings.Contains(string(cfgBytes), "https://zone.example") || strings.Contains(string(cfgBytes), "rk-onboard-secret") {
		t.Errorf("unexpected config.yaml:\n%s", cfgBytes)
	}
	envBytes, err := os.ReadFile(filepath.Join(homeDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "KODE_REMOTE_API_KEY=rk-onboard-secret") {
		t.Errorf(".env missing KODE_REMOTE_API_KEY:\n%s", envBytes)
	}
}

func TestSlashMemoryConnectAndDisconnectLiveReload(t *testing.T) {
	t.Setenv("KODE_API_KEY", "")
	t.Setenv("KODE_BASE_URL", "")
	t.Setenv("KODE_REMOTE_MODE", "")
	t.Setenv("KODE_REMOTE_URL", "")
	t.Setenv("KODE_REMOTE_API_KEY", "")

	zone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/projects" {
			if r.Header.Get("Authorization") != "Bearer rk-live" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(zone.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1/v1")

	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		steps := []struct{ wait, send string }{
			{"? for shortcuts", "/memory connect " + zone.URL + "\r"},
			{"API key for 127.0.0.1", "rk-live\r"},
			{"facts stay on this machine: this folder has no git origin or commit", "/memory sync\r"},
			{"memory sync: Memory Zone at " + zone.URL, "/memory disconnect\r"},
			{"disconnect from Memory Zone", "y"},
			{"Remove the key too", "\r"},
			{"memory graph sync stopped", "/memory sync\r"},
			{"memory sync: off", "/quit\r"},
		}
		for _, s := range steps {
			waitForLockedBuf(t, &outBuf, s.wait)
			_, _ = io.WriteString(inW, s.send)
		}
	}()

	err := runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp /memory connect/disconnect: %v", err)
	}
	if strings.Contains(outBuf.String(), "rk-live") {
		t.Fatalf("REPL output leaked Memory Zone API key")
	}
}

// Setup offers what /provider offers: a provider with a protocol of its own is
// saved with it, and with a model it lists.
func TestSetupOfAProviderWithItsOwnProtocol(t *testing.T) {
	for _, name := range []string{"KODE_API_KEY", "KODE_BASE_URL", "KODE_MAIN_MODEL"} {
		t.Setenv(name, "")
	}
	homeDir, repoDir := newTUITestRepo(t, "http://127.0.0.1:1", "")
	claude := &fakeClaude{t: t}
	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		for _, s := range []struct{ wait, send string }{
			{"Custom base URL", "anthropic\r"},
			{"API key for api.anthropic.com", "sk-ant-typed\r"},
			{"Choose the main model", "two\r"},
			{"Memory Zone URL", "\r"},
		} {
			waitForLockedBuf(t, &outBuf, s.wait)
			_, _ = io.WriteString(inW, s.send)
		}
	}()
	if err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, RunInit: true, Terminal: ui.Terminal(fakeAppTTY{}), KeyCheckTransport: claude,
	}, inR, &outBuf, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(homeDir, "config.yaml")), config.WithDotEnvPath(filepath.Join(homeDir, ".env")),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["default"]
	if p.Protocol != config.ProtocolAnthropic || p.BaseURL != "https://api.anthropic.com" || p.APIKey.Value() != "sk-ant-typed" {
		t.Errorf("provider = %s %s, key set %v", p.Protocol, p.BaseURL, !p.APIKey.IsEmpty())
	}
	if cfg.Models.Main.Model != "claude-two" {
		t.Errorf("model = %q", cfg.Models.Main.Model)
	}
	if strings.Contains(outBuf.String(), "sk-ant-typed") {
		t.Error("the key is on the screen")
	}
}

// fakeClaude lists two models to the holder of the key.
type fakeClaude struct{ t *testing.T }

func (f *fakeClaude) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.anthropic.com" || r.URL.Path != "/v1/models" || r.Header.Get("X-Api-Key") != "sk-ant-typed" {
		f.t.Errorf("asked %s", r.URL)
	}
	body := `{"data":[{"id":"claude-one","type":"model"},{"id":"claude-two","type":"model"}]}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// The first run can start with a ChatGPT plan: it shows the address of the
// sign-in, and Ctrl+C there leaves nothing behind.
func TestFirstRunSignInCanBeGivenUp(t *testing.T) {
	for _, name := range []string{"KODE_API_KEY", "KODE_BASE_URL", "KODE_MAIN_MODEL", "PATH"} {
		t.Setenv(name, "") // without PATH no browser opens
	}
	_, repoDir := newTUITestRepo(t, "http://127.0.0.1:1", "")
	homeDir := filepath.Join(t.TempDir(), "fresh")
	inR, inW := io.Pipe()
	interrupt := make(chan os.Signal, 1)
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitForLockedBuf(t, &outBuf, "Custom base URL")
		_, _ = io.WriteString(inW, "chatgpt\r")
		waitForLockedBuf(t, &outBuf, "https://auth.openai.com/")
		interrupt <- os.Interrupt
	}()
	if err := runApp(context.Background(), cliOptions{
		CWD: repoDir, HomeDir: homeDir, Terminal: ui.Terminal(fakeAppTTY{}), InterruptCh: interrupt,
	}, inR, &outBuf, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outBuf.String(), "setup cancelled") {
		t.Errorf("output:\n%s", outBuf.String())
	}
	if _, err := os.Stat(filepath.Join(homeDir, "config.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("config.yaml: %v, want none", err)
	}
}
