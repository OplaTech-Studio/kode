package llm_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// retiredModelBody is the 410 a provider sent for a retired model. kode
// printed it cut at 256 runes; the message tail past the visible part is
// filled in.
const retiredModelBody = `{"error":{"message":"Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead, or list the available models with GET /v1/models.","type":"invalid_request_error","param":"model","code":"model_not_found"}}`

func TestAPIErrorShowsTheProviderMessageOnOneLine(t *testing.T) {
	t.Parallel()
	err := llm.NewAPIError(&httpclient.StatusError{StatusCode: 410, Body: retiredModelBody}, "muse-spark-1.2-contributor")
	want := "API 410: Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead, or list the available models with GET /v1/models."
	if err.Error() != want {
		t.Fatalf("Error() = %q\nwant      %q", err.Error(), want)
	}
	if !err.ModelUnavailable || err.Model != "muse-spark-1.2-contributor" {
		t.Fatalf("a retired model must be flagged with its name, got %+v", err)
	}
	if !httpclient.IsRetryableError(&llm.APIError{Status: &httpclient.StatusError{StatusCode: 503}, StatusCode: 503}) {
		t.Fatal("APIError must unwrap to its StatusError for retry classification")
	}
}

func TestParseAPIErrorBody(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("word ", 100)
	for _, tc := range []struct {
		name, body, wantMsg, wantParam, wantCode string
	}{
		{name: "openai shape", body: retiredModelBody, wantMsg: "Muse Spark 1.2 Contributor is retired and is no longer available. Use meta/muse-spark-1.2 instead, or list the available models with GET /v1/models.", wantParam: "model", wantCode: "model_not_found"},
		{name: "numeric code", body: `{"error":{"message":"slow down","code":429}}`, wantMsg: "slow down", wantCode: "429"},
		{name: "error string", body: `{"error":"bad key"}`, wantMsg: "bad key"},
		{name: "top-level message", body: `{"message":"quota exhausted"}`, wantMsg: "quota exhausted"},
		{name: "detail", body: `{"detail":"Not Found"}`, wantMsg: "Not Found"},
		{name: "a list of one, from Google", body: "[{\n  \"error\": {\"code\": 429, \"message\": \"Quota exceeded\"}\n}\n]", wantMsg: "Quota exceeded", wantCode: "429"},
		{name: "a text in brackets", body: "[proxy] no route [eu]", wantMsg: "[proxy] no route [eu]"},
		{name: "whitespace collapsed", body: "{\"error\":{\"message\":\"line one\\n\\n  line\\ttwo\"}}", wantMsg: "line one line two"},
		{name: "a page of a gateway", body: "<html><head><title>502 Bad Gateway</title></head><body><center><h1>502 Bad Gateway</h1></center></body></html>", wantMsg: "Bad Gateway"},
		{name: "a page with a style", body: "<!DOCTYPE html>\n<html lang=\"en\"><head><style>h1 {color: red}</style><TITLE>api.example.com | 524: A timeout &amp; more</TITLE></head></html>", wantMsg: "api.example.com | 524: A timeout & more"},
		{name: "a page without a title", body: "  <html>\n<body>502 Bad Gateway</body>\n</html>\n", wantMsg: "Bad Gateway"},
		{name: "other markup", body: "<Error><Message>no such key</Message></Error>", wantMsg: "<Error><Message>no such key</Message></Error>"},
		{name: "cut json", body: `{"error":{"message":"retired","co`, wantMsg: `{"error":{"message":"retired","co`},
		{name: "json without a message", body: `{"error":{"type":"x"}}`, wantMsg: `{"error":{"type":"x"}}`},
		{name: "empty", body: "", wantMsg: ""},
		{name: "long", body: `{"message":"` + long + `"}`, wantMsg: strings.TrimSpace(strings.Repeat("word ", 60)) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg, param, code := llm.ParseAPIErrorBody(tc.body)
			if msg != tc.wantMsg || param != tc.wantParam || code != tc.wantCode {
				t.Fatalf("got (%q, %q, %q)\nwant (%q, %q, %q)", msg, param, code, tc.wantMsg, tc.wantParam, tc.wantCode)
			}
			if n := utf8.RuneCountInString(msg); n > 301 {
				t.Fatalf("message has %d runes, want at most about 300", n)
			}
		})
	}
}

func TestModelUnavailableOnlyForModelErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{404, `{"error":{"message":"no such route"}}`, true},
		{410, "gone", true},
		{400, `{"error":{"message":"unknown model","param":"model"}}`, true},
		{400, `{"error":{"message":"unknown model","code":"model_not_found"}}`, true},
		{400, `{"error":{"message":"max_tokens too large","param":"max_tokens"}}`, false},
		{401, `{"error":{"message":"invalid api key"}}`, false},
		{429, `{"error":{"message":"rate limited"}}`, false},
	} {
		got := llm.NewAPIError(&httpclient.StatusError{StatusCode: tc.status, Body: tc.body}, "m").ModelUnavailable
		if got != tc.want {
			t.Errorf("%d %s: ModelUnavailable = %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestIsTooLong(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 208310 tokens > 200000 maximum"}}`, true},
		{400, `{"error":{"message":"Your input exceeds the context window of this model.","code":"context_length_exceeded"}}`, true},
		{400, `{"error":{"message":"This model's maximum context length is 8192 tokens. However, you requested 9000 tokens"}}`, true},
		{400, `{"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`, true},
		{400, `{"message":"Input is too long for requested model."}`, true},
		{400, `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it"}}`, true},
		{413, `{"error":{"message":"Prompt is too long"}}`, true},
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"input length and ` + "`max_tokens`" + ` exceed context limit: 188240 + 21333 > 200000, decrease input length or ` + "`max_tokens`" + ` and try again"}}`, true},
		{400, `{"error":{"code":"1261","message":"Prompt too long"}}`, true},                                                                                          // Z.ai
		{400, `{"error":{"code":"1261","message":"Prompt exceeds max length"}}`, true},                                                                                // in China
		{400, `{"error":{"message":"Invalid request: Your request exceeded model token limit: 262144 (requested: 270000)","type":"invalid_request_error"}}`, true},    // Kimi
		{400, `{"code":"Client specified an invalid argument","error":"This model's maximum prompt length is 131072 but the request contains 537812 tokens."}`, true}, // xAI
		{400, `{"message":"Input Tokens Exceeded: Number of input tokens exceeds maximum length. Please update the input to try again."}`, true},                      // Nova
		{400, `{"error":{"message":"Please reduce the length of the messages or completion."}}`, true},                                                                // Groq
		{413, `{"error":{"message":"Request too large for model in organization on tokens per minute (TPM): Limit 8000, Requested 9000, please reduce your message size and try again.","code":"rate_limit_exceeded"}}`, true},
		{400, `{"error":{"message":"<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 129024]"}}`, true}, // Qwen
		{400, `{"error":{"message":"messages.1: tool_use ids must be unique"}}`, false},
		{413, `<html>Request Entity Too Large</html>`, false},
		{429, `{"error":{"message":"prompt is too long for your quota"}}`, false},
		{429, `{"error":{"message":"Request too large for gpt-6.2 in organization org-1 on tokens per min (TPM): Limit 30000, Requested 43236. The input or output tokens must be reduced in order to run successfully.","type":"tokens","code":"rate_limit_exceeded"}}`, true},
		{429, `{"error":{"message":"Rate limit reached for gpt-6.2 on tokens per min (TPM): Limit 30000, Used 29000, Requested 4000. Please try again in 6s."}}`, false},
	} {
		if got := llm.IsTooLong(llm.NewAPIError(&httpclient.StatusError{StatusCode: tc.status, Body: tc.body}, "m")); got != tc.want {
			t.Errorf("IsTooLong(%d %s) = %v", tc.status, tc.body, got)
		}
	}
	if llm.IsTooLong(nil) {
		t.Error("no error is not too long")
	}
}
