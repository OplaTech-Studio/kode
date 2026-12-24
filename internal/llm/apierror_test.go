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
		{name: "not json", body: "  <html>\n<body>502 Bad Gateway</body>\n</html>\n", wantMsg: "<html> <body>502 Bad Gateway</body> </html>"},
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
