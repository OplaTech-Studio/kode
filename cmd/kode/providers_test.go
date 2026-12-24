package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// A protocol either has a client or is refused at start, never at the first
// request.
func TestEveryProtocolHasAClientOrIsRefusedAtStart(t *testing.T) {
	t.Parallel()
	for protocol, settings := range map[string]string{
		config.ProtocolOpenAI:    "",
		config.ProtocolAzure:     "",
		config.ProtocolAnthropic: "",
		config.ProtocolResponses: "",
		config.ProtocolGemini:    "",
		config.ProtocolVertex:    ", project: p, location: global",
		config.ProtocolBedrock:   ", region: us-east-1",
	} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			repoDir, homeDir := newSpacingRepo(t, "http://127.0.0.1:1")
			path := filepath.Join(homeDir, "config.yaml")
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			other := "providers:\n  other: {protocol: " + protocol + ", base_url: 'https://x.example', api_key_env: K" + settings + "}\n"
			if err := os.WriteFile(path, []byte(strings.Replace(string(src), "providers:\n", other, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newApp(cliOptions{HomeDir: homeDir, CWD: repoDir})
			if _, spoken := protocolClients[protocol]; !spoken {
				if err == nil || !strings.Contains(err.Error(), "providers.other.protocol: this version of kode does not speak "+protocol+" yet, only ") {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The key typed in /setup is checked with the protocol it will be used with.
func TestSetupProvider(t *testing.T) {
	t.Parallel()
	current := config.ProviderConfig{Protocol: config.ProtocolAzure, BaseURL: "https://r.openai.azure.com/", APIVersion: "2024-10-21"}
	key := config.NewSecret("sk-other")
	kept := current
	kept.APIKey = key
	if got := setupProvider(current, "https://r.openai.azure.com", key); got != kept {
		t.Errorf("the current Azure provider: %+v", got)
	}
	want := config.ProviderConfig{Protocol: config.ProtocolOpenAI, BaseURL: "https://api.openai.com/v1", APIKey: key}
	if got := setupProvider(current, "https://api.openai.com/v1", key); got != want {
		t.Errorf("a new provider: %+v", got)
	}
}

// The endpoint marks the state of its answers with the protocol, so that a
// provider never gets that of another.
func TestProviderEndpointKnowsItsProtocol(t *testing.T) {
	t.Parallel()
	p := config.ProviderConfig{
		Protocol: config.ProtocolGemini, BaseURL: "https://x.example", APIKey: config.NewSecret("k"), APIKeyEnv: "K", IdleTimeout: config.Duration(time.Second),
	}
	want := stream.Endpoint{Protocol: config.ProtocolGemini, BaseURL: "https://x.example", APIKey: config.NewSecret("k"), APIKeyEnv: "K", IdleTimeout: time.Second}
	if got := providerEndpoint(p, nil); got != want {
		t.Errorf("endpoint = %+v, want %+v", got, want)
	}
}

// A provider with a sign-in sends the access token of the plan, and nothing at
// all while the user is not signed in.
func TestChatGPTPlanServesARequest(t *testing.T) {
	t.Parallel()
	var auth []string // one request at a time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"from the plan"}`+"\n\n"+
			`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n")
	}))
	t.Cleanup(srv.Close)
	e := &printEnv{}
	e.homeDir, e.repoDir = newTUITestRepo(t, srv.URL, "")
	path := filepath.Join(e.homeDir, "config.yaml")
	src := "providers:\n  default: {protocol: openai-responses, sign_in: chatgpt, base_url: '" + srv.URL + "/v1'}\nmodels:\n  main: {model: gpt-6.2-sol, context_window: 128000}\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	got := e.run(t, nil, "-p", "hello")
	if got.err == nil || !strings.Contains(got.err.Error(), "not signed in with ChatGPT; /provider signs you in") || len(auth) != 0 {
		t.Fatalf("signed out: err = %v, requests = %d", got.err, len(auth))
	}
	if err := config.SaveSignIn(filepath.Join(e.homeDir, "chatgpt.yaml"), config.SignIn{
		TokenURL: "https://auth.openai.com/t", Resource: config.OpenAIBaseURL, ClientID: "c",
		AccessToken: config.NewSecret("plan-access-token"), RefreshToken: config.NewSecret("r"),
	}); err != nil {
		t.Fatal(err)
	}
	got = e.run(t, nil, "-p", "hello")
	if got.err != nil || strings.TrimSpace(got.stdout) != "from the plan" || !slices.Equal(auth, []string{"/v1/responses Bearer plan-access-token"}) {
		t.Fatalf("stdout = %q, err = %v, requests = %q", got.stdout, got.err, auth)
	}
}

// A session on Bedrock from the config to the answer, with the credentials that
// aws configure export-credentials prints and with the tools of every pack.
func TestSessionOnBedrock(t *testing.T) {
	frame := func(kind, payload string) []byte {
		var headers []byte
		for _, kv := range [][2]string{{":message-type", "event"}, {":event-type", kind}} {
			headers = append(append(headers, byte(len(kv[0]))), kv[0]...)
			headers = append(binary.BigEndian.AppendUint16(append(headers, 7), uint16(len(kv[1]))), kv[1]...)
		}
		out := binary.BigEndian.AppendUint32(nil, uint32(16+len(headers)+len(payload)))
		out = binary.BigEndian.AppendUint32(out, uint32(len(headers)))
		out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
		out = append(append(out, headers...), payload...)
		return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
	}
	answers := [][][]byte{{
		frame("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"I read it."}}}`),
		frame("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"c2ln"}}}`),
		frame("contentBlockStart", `{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"tooluse_1","name":"read_file"}}}`),
		frame("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"path\":\"a.txt\"}"}}}`),
		frame("messageStop", `{"stopReason":"tool_use"}`),
		frame("metadata", `{"usage":{"inputTokens":10,"outputTokens":5}}`),
	}, {
		frame("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"It says hello."}}`),
		frame("messageStop", `{"stopReason":"end_turn"}`),
		frame("metadata", `{"usage":{"inputTokens":10,"outputTokens":5}}`),
	}}
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/model/us.anthropic.claude-opus-5-6/converse-stream" ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=ASIAX/") || r.Header.Get("X-Amz-Security-Token") != "aws-token" {
			t.Errorf("%s with %v", r.RequestURI, r.Header)
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		if len(bodies) < len(answers) {
			_, _ = w.Write(bytes.Join(answers[len(bodies)], nil))
		}
		bodies = append(bodies, string(body))
	}))
	defer srv.Close()

	base := t.TempDir()
	home, repo := filepath.Join(base, "home"), filepath.Join(base, "repo")
	files := map[string]string{
		filepath.Join(repo, "."+"git", "HEAD"): "ref: refs/heads/main\n",
		filepath.Join(repo, "a.txt"):           "hello\n",
		filepath.Join(home, ".env"):            "export AWS_ACCESS_KEY_ID=ASIAX\nexport AWS_SECRET_ACCESS_KEY=aws-secret\nexport AWS_SESSION_TOKEN=aws-token\n",
		filepath.Join(home, "config.yaml"): "providers:\n  aws: {protocol: bedrock, region: us-east-1, base_url: '" + srv.URL + "', cache_mode: ephemeral_blocks}\n" +
			"models:\n  main: {provider: aws, model: us.anthropic.claude-opus-5-6, context_window: 1000000}\n" +
			"tools:\n  packs: [web, browser, debug, artifacts]\nweb:\n  search: {provider: searxng, url: 'http://127.0.0.1:1'}\n",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"} {
		t.Setenv(name, "")
	}

	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repo, HomeDir: home, PrintPrompt: "what does a.txt say?"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "It says hello.") || len(bodies) != 2 {
		t.Fatalf("%d requests, output %q", len(bodies), stdout.String())
	}
	for _, want := range []string{
		`{"reasoningContent":{"reasoningText":{"text":"I read it.","signature":"c2ln"}}},{"toolUse":{"toolUseId":"tooluse_1","name":"read_file","input":{"path":"a.txt"}}}`,
		`{"toolResult":{"toolUseId":"tooluse_1"`,
	} {
		if !strings.Contains(bodies[1], want) {
			t.Errorf("the second request is without %s", want)
		}
	}
	checkBedrockTools(t, bodies[0])
}

// checkBedrockTools holds the tools of a request to what all models of Bedrock
// take. Nova takes nothing but type, properties and required in the top level of
// a schema, and Claude refuses oneOf, anyOf and allOf there. What is dropped for
// Nova must not matter.
func checkBedrockTools(t *testing.T, body string) {
	t.Helper()
	var sent struct {
		ToolConfig struct {
			Tools []struct {
				ToolSpec *struct {
					Name, Description string
					InputSchema       struct{ JSON map[string]any }
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	validName := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	tools := 0
	for _, tool := range sent.ToolConfig.Tools {
		spec := tool.ToolSpec
		if spec == nil {
			continue
		}
		tools++
		for key := range spec.InputSchema.JSON {
			switch key {
			case "type", "properties", "required", "additionalProperties":
			default:
				t.Errorf("the schema of %s has %q in its top level", spec.Name, key)
			}
		}
		if !validName.MatchString(spec.Name) || spec.Description == "" || spec.InputSchema.JSON["type"] != "object" {
			t.Errorf("tool %q: %+v", spec.Name, spec)
		}
	}
	if tools < 30 {
		t.Errorf("only %d tools were sent", tools)
	}
}

func TestStructuredOutputNeverHasTheAWSCredentials(t *testing.T) {
	t.Parallel()
	scrubber := newEventScrubber(config.Config{Providers: map[string]config.ProviderConfig{"aws": {AWS: config.AWSCredentials{
		AccessKeyID: config.NewSecret("ASIAX"), SecretAccessKey: config.NewSecret("aws/secret+value"), SessionToken: config.NewSecret("aws-session-token"),
	}}}})
	if got := scrubber.Clean("a aws/secret+value b aws-session-token c"); strings.Contains(got, "secret+value") || strings.Contains(got, "session-token") {
		t.Errorf("Clean = %q", got)
	}
}
