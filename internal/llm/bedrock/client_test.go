package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

func withKey(o *Options) { o.APIKey = config.NewSecret(testKey) }

func TestWhereAndHowARequestGoes(t *testing.T) {
	t.Parallel()
	const (
		arn     = "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc"
		arnPath = "/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A111122223333%3Aapplication-inference-profile%2Fabc/converse-stream"
		signed  = "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/bedrock/aws4_request, SignedHeaders=accept;content-type;host;x-amz-date"
	)
	for _, tc := range []struct {
		name, model, base, wantPath, wantAuth, wantToken string
		change                                           func(*Options)
	}{
		{name: "signed", model: sonnet4, wantPath: "/model/anthropic.claude-sonnet-4-5-20250929-v1%3A0/converse-stream", wantAuth: signed + ", Signature="},
		{name: "signed ARN", model: arn, base: "/", wantPath: arnPath, wantAuth: signed + ", Signature="},
		{
			name: "temporary", model: opus, wantPath: "/model/" + opus + "/converse-stream",
			change:   func(o *Options) { o.AWS.SessionToken = config.NewSecret("session") },
			wantAuth: signed + ";x-amz-security-token, Signature=", wantToken: "session",
		},
		{name: "an API key wins", model: arn, change: withKey, wantPath: arnPath, wantAuth: "Bearer " + testKey},
		{name: "a gateway with a path", model: opus, base: "/bedrock/v1/", change: withKey, wantPath: "/bedrock/v1/model/" + opus + "/converse-stream", wantAuth: "Bearer " + testKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.RequestURI != tc.wantPath {
					t.Errorf("%s %s, want %s", r.Method, r.RequestURI, tc.wantPath)
				}
				if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, tc.wantAuth) {
					t.Errorf("Authorization = %s", got)
				}
				if r.Header.Get("X-Amz-Security-Token") != tc.wantToken || r.Header.Get("Accept") != eventStreamType || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("headers = %v", r.Header)
				}
				if tc.wantToken != "" || strings.HasPrefix(tc.wantAuth, signed) {
					checkSignature(t, r)
				}
				respond(w, ok...)
			}, func(o *Options) {
				o.BaseURL += tc.base
				if tc.change != nil {
					tc.change(o)
				}
			})
			if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: tc.model}, nil); err != nil {
				t.Error(err)
			}
		})
	}
}

// checkSignature signs what arrived as AWS does, from the bytes on the wire.
func checkSignature(t *testing.T, r *http.Request) {
	t.Helper()
	body, _ := io.ReadAll(r.Body)
	again, err := http.NewRequestWithContext(t.Context(), r.Method, "http://"+r.Host+r.RequestURI, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Accept", "Content-Type"} {
		again.Header.Set(name, r.Header.Get(name))
	}
	creds := testCredentials
	creds.SessionToken = config.NewSecret(r.Header.Get("X-Amz-Security-Token"))
	sign(again, body, creds, "us-east-1", "bedrock", signingTime)
	if want := again.Header.Get("Authorization"); r.Header.Get("Authorization") != want {
		t.Errorf("Authorization = %s, want %s", r.Header.Get("Authorization"), want)
	}
}

// AWS refuses a signature that is five minutes old, so each try gets its own.
func TestEveryTryIsSignedAnew(t *testing.T) {
	t.Parallel()
	var dates []string
	now := signingTime
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		dates = append(dates, r.Header.Get("X-Amz-Date"))
		if len(dates) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		respond(w, ok...)
	}, func(o *Options) {
		o.Now = func() time.Time { now = now.Add(time.Minute); return now }
	})
	if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"20150830T123700Z", "20150830T123800Z"}; !slices.Equal(dates, want) {
		t.Errorf("signed at %q, want %q", dates, want)
	}
}

func TestMissingCredentials(t *testing.T) {
	t.Parallel()
	client := NewClient(Options{
		Endpoint: stream.Endpoint{Protocol: config.ProtocolBedrock, BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com", APIKeyEnv: "MY_BEDROCK_KEY"},
		Region:   "us-east-1",
	})
	_, chatErr := client.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil)
	_, embedErr := client.Embed(context.Background(), "amazon.titan-embed-text-v2:0", []string{"x"})
	_, listErr := client.ListModels(context.Background())
	for _, err := range []error{chatErr, embedErr, listErr} {
		if !errors.Is(err, llm.ErrNoAPIKey) {
			t.Fatalf("err = %v", err)
		}
		for _, want := range []string{"MY_BEDROCK_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "aws configure export-credentials --format env"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, without %s", err, want)
			}
		}
	}
	// A gateway on this machine may have credentials of its own.
	local := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("headers = %v", r.Header)
		}
		respond(w, ok...)
	}, func(o *Options) { o.AWS = config.AWSCredentials{} })
	if _, err := local.StreamChat(context.Background(), llm.ChatRequest{Model: opus}, nil); err != nil {
		t.Error(err)
	}
}

// The words of the refusals are those AWS answers with; the errors are listed at
// https://docs.aws.amazon.com/bedrock/latest/userguide/troubleshooting-api-error-codes.html.
func TestRefusals(t *testing.T) {
	t.Parallel()
	const token = "IQoJb3JpZ2luX2VjEXAMPLE//token=="
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantTries int
		want      string
	}{
		{"expired", 403, `{"message":"The security token included in the request is expired"}`, 1, "get new ones"},
		{"expired key", 403, `{"Message":"Bearer Token has expired"}`, 1, "get new ones"},
		{"access", 403, `{"Message":"User is not authorized to perform: bedrock:InvokeModelWithResponseStream"}`, 1, "API 403: User is not authorized"},
		{"signature", 403, `{"message":"The request signature we calculated does not match. The Canonical String for this request should have been 'POST x-amz-security-token:` + token + ` '"}`, 1, "does not match"},
		{"all of them", 403, `{"message":"no access for ` + testCredentials.AccessKeyID.Value() + " with " + testCredentials.SecretAccessKey.Value() + " and " + token + `"}`, 1, "no access for [REDACTED] with [REDACTED] and [REDACTED]"},
		{"validation", 400, `{"message":"The provided model identifier is invalid."}`, 1, "API 400: The provided model identifier is invalid."},
		{"throttled", 429, `{"message":"Too many requests, please wait before trying again."}`, 10, "API 429: Too many requests"},
		{"not ready", 429, `{"message":"Model is not ready for inference."}`, 10, "Model is not ready"},
		{"unavailable", 503, `{"message":"Bedrock is unable to process your request."}`, 10, "unable to process"},
		{"the model failed", 424, `{"message":"The system encountered an unexpected error.","originalStatusCode":500}`, 10, "API 424: The system encountered"},
		{"the model timed out", 408, `{"message":"The request took too long to process."}`, 10, "API 408: The request took too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tries := 0
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				tries++
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, func(o *Options) { o.AWS.SessionToken = config.NewSecret(token) })
			core, logs := observer.New(zap.WarnLevel)
			ctx := logging.WithLogger(context.Background(), zap.New(core))
			_, err := client.StreamChat(ctx, llm.ChatRequest{Model: opus}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "{") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if api, ok := errors.AsType[*llm.APIError](err); !ok || api.StatusCode != tc.status {
				t.Errorf("err = %#v", err)
			}
			if tries != tc.wantTries {
				t.Errorf("%d tries, want %d", tries, tc.wantTries)
			}
			logged, _ := json.Marshal(logs.All())
			for _, secret := range []string{token, testCredentials.AccessKeyID.Value(), testCredentials.SecretAccessKey.Value()} {
				if strings.Contains(err.Error(), secret) || strings.Contains(string(logged), secret) {
					t.Errorf("a secret is in %v or in %s", err, logged)
				}
			}
		})
	}
}

// Newer Claude models refuse reasoning once anything before it changed, which
// kode does when it prunes old tool results. Whatever happens, the session goes
// on, now and after it is loaded again.
func TestASessionIsNeverStuckOnRefusedReasoning(t *testing.T) {
	t.Parallel()
	// From https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-thinking-block-binding.html.
	const refusal = "{\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. Remove the block, or set " +
		"`thinking.block_binding.prefix_mismatch_behavior` to \\\"drop_block\\\". Content before this block differs from when it was created, first at `messages.0.content.0`.\"}"
	thought := func(signature string) []byte {
		return event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"`+signature+`"}}}`)
	}
	text := event("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"x"}}`)
	var bodies []string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		bodies = append(bodies, body)
		// It stands for the check of Bedrock: "old" was made before the edit.
		if strings.Contains(body, `"old"`) && strings.Contains(body, "[pruned]") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, refusal)
			return
		}
		switch len(bodies) {
		case 1:
			respond(w, thought("old"), text, ok[0], ok[1])
		case 4: // the answer to the request without the reasoning thinks of nothing
			respond(w, text, ok[0], ok[1])
		default:
			respond(w, thought("new"), text, ok[0], ok[1])
		}
	}, nil)
	req := llm.ChatRequest{Model: opus, Messages: []llm.Message{{Role: llm.RoleUser, Content: "long"}}}
	step := func(wantRequests int) {
		t.Helper()
		before := len(bodies)
		resp, err := client.StreamChat(context.Background(), req, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(bodies) - before; got != wantRequests {
			t.Fatalf("%d requests, want %d", got, wantRequests)
		}
		saved, _ := json.Marshal(resp.Message)
		var loaded llm.Message
		if err := json.Unmarshal(saved, &loaded); err != nil {
			t.Fatal(err)
		}
		req.Messages = append(req.Messages, loaded, llm.Message{Role: llm.RoleUser, Content: "next"})
	}
	step(1)
	step(1)
	if !strings.Contains(bodies[1], `"signature":"old"`) {
		t.Errorf("the reasoning is not sent back: %s", bodies[1])
	}
	req.Messages[0].Content = "[pruned]"
	step(2) // refused, then again without the reasoning
	step(1) // and never refused again
	step(1)
	if last := bodies[len(bodies)-1]; strings.Contains(last, `"old"`) || strings.Count(last, `"signature":"new"`) != 1 {
		t.Errorf("after the refusal: %s", last)
	}
	resent, _, _ := strings.Cut(bodies[3], `],"inferenceConfig"`)
	if !strings.HasPrefix(bodies[4], resent) {
		t.Errorf("the next request does not repeat the one that was accepted:\n%s\n%s", bodies[3], bodies[4])
	}

	// Another Claude gets the reasoning too.
	req.Model = "global.anthropic.claude-sonnet-5"
	step(1)
	if last := bodies[len(bodies)-1]; strings.Count(last, `"signature":"new"`) != 2 {
		t.Errorf("to another Claude: %s", last)
	}

	// A refusal that has nothing to do with reasoning ends the same way.
	tries := 0
	refusing := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		tries++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"Input is too long for requested model."}`)
	}, nil)
	if _, err := refusing.StreamChat(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "too long") || tries != 2 {
		t.Errorf("%d tries, err = %v", tries, err)
	}
}

func TestListModels(t *testing.T) {
	t.Parallel()
	// The fields are those of API_FoundationModelSummary and API_InferenceProfileSummary.
	lists := map[string]string{
		"/foundation-models?byOutputModality=TEXT": `{"modelSummaries":[
			{"modelId":"anthropic.claude-opus-5-6","modelArn":"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5-6","inputModalities":["TEXT","IMAGE"],"inferenceTypesSupported":["INFERENCE_PROFILE"],"responseStreamingSupported":true},
			{"modelId":"amazon.nova-micro-v1:0","modelArn":"arn:aws:bedrock:us-east-1::foundation-model/amazon.nova-micro-v1:0","inputModalities":["TEXT"],"inferenceTypesSupported":["ON_DEMAND","INFERENCE_PROFILE"],"responseStreamingSupported":true},
			{"modelId":"no.streaming","inferenceTypesSupported":["ON_DEMAND"]}]}`,
		"/inference-profiles?maxResults=1000": `{"inferenceProfileSummaries":[
			{"inferenceProfileId":"us.anthropic.claude-opus-5-6","models":[{"modelArn":"arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-opus-5-6"}],"status":"ACTIVE"},
			{"inferenceProfileId":"us.stability.stable-image","models":[{"modelArn":"arn:aws:bedrock:us-west-2::foundation-model/stability.stable-image"}]}]}`,
	}
	client := NewClient(Options{
		Endpoint: stream.Endpoint{
			BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com",
			HTTPClient: httpclient.New(httpclient.WithTransport(roundTripper(func(r *http.Request) *http.Response {
				if r.URL.Host != "bedrock.us-east-1.amazonaws.com" || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/bedrock/aws4_request") {
					t.Errorf("%s with %v", r.URL, r.Header)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(lists[r.URL.RequestURI()]))}
			}))),
		},
		AWS: testCredentials, Region: "us-east-1",
	})
	got, err := client.ListModels(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("models = %+v, err = %v", got, err)
	}
	if got[0].ID != "amazon.nova-micro-v1:0" || got[0].Vision || !got[0].VisionKnown || got[0].Efforts != nil {
		t.Errorf("model = %+v", got[0])
	}
	if got[1].ID != "us.anthropic.claude-opus-5-6" || !got[1].Vision || !slices.Equal(got[1].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Errorf("profile = %+v", got[1])
	}
	gateway := newTestClient(t, nil, nil)
	if _, err := gateway.ListModels(context.Background()); err == nil || !strings.Contains(err.Error(), "only Amazon's own endpoint") {
		t.Errorf("behind a gateway: err = %v", err)
	}
}

type roundTripper func(*http.Request) *http.Response

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

// The bodies are those of model-parameters-titan-embed-text.html,
// model-parameters-embed-v3.html and model-parameters-embed-v4.html in the user
// guide of Bedrock.
func TestEmbed(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 2000)
	for _, tc := range []struct {
		model, answer string
		wantBodies    []string
		wantTokens    int
	}{
		{
			"amazon.titan-embed-text-v2:0", `{"embedding":[1,2],"inputTextTokenCount":5,"embeddingsByType":{"float":[1,2]}}`,
			[]string{`{"inputText":"a"}`, `{"inputText":"` + long + `"}`}, 10,
		},
		{
			"cohere.embed-english-v3", `{"embeddings":[[1,2],[1,2]],"id":"i","response_type":"embeddings_floats","texts":["a","b"]}`,
			[]string{`{"input_type":"search_document","texts":["a","` + long[:2048] + `"]}`}, 0,
		},
		{
			"cohere.embed-v4:0", `{"id":"i","embeddings":{"float":[[1,2],[1,2]]},"response_type":"embeddings_by_type"}`,
			[]string{`{"embedding_types":["float"],"input_type":"search_document","texts":["a","` + long + `"]}`}, 0,
		},
		{
			"us.cohere.embed-v4:0", `{"id":"i","embeddings":{"float":[[1,2],[1,2]]},"response_type":"embeddings_by_type"}`,
			[]string{`{"embedding_types":["float"],"input_type":"search_document","texts":["a","` + long + `"]}`}, 0,
		},
	} {
		var bodies []string
		client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if want := "/model/" + escape(tc.model) + "/invoke"; r.RequestURI != want {
				t.Errorf("path = %s, want %s", r.RequestURI, want)
			}
			body, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(body))
			_, _ = io.WriteString(w, tc.answer)
		}, nil)
		vecs, usage, err := client.EmbedWithUsage(context.Background(), tc.model, []string{"a", long})
		if err != nil || len(vecs) != 2 || !slices.Equal(vecs[1], []float32{1, 2}) || usage.InputTokens != tc.wantTokens {
			t.Errorf("%s: %v, %+v, err = %v", tc.model, vecs, usage, err)
		}
		if !slices.Equal(bodies, tc.wantBodies) {
			t.Errorf("%s: bodies = %.200q, want %.200q", tc.model, bodies, tc.wantBodies)
		}
		if _, err := client.Embed(context.Background(), tc.model, []string{"a", "b", "c"}); (err == nil) != strings.HasPrefix(tc.model, "amazon.") {
			t.Errorf("%s: two vectors for three texts: err = %v", tc.model, err)
		}
	}
	none := newTestClient(t, func(http.ResponseWriter, *http.Request) { t.Error("a request") }, nil)
	if _, err := none.Embed(context.Background(), opus, []string{"a"}); err == nil || !strings.Contains(err.Error(), "Titan") {
		t.Errorf("err = %v", err)
	}
	if vecs, err := none.Embed(context.Background(), opus, nil); err != nil || len(vecs) != 0 {
		t.Errorf("no input: %v, %v", vecs, err)
	}
}
