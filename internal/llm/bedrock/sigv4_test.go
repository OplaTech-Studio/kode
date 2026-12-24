package bedrock

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

// signingTime is that of AWS's signing test suite, and testCredentials are its
// keys, which open nothing.
var (
	signingTime     = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	testCredentials = config.AWSCredentials{
		AccessKeyID:     config.NewSecret("AKIDEXAMPLE"),
		SecretAccessKey: config.NewSecret("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"),
	}
)

// The cases are from AWS's signing test suite, as published in
// github.com/awslabs/aws-c-auth/tests/aws-signing-test-suite/v4.
func TestSignMatchesTheTestSuiteOfAWS(t *testing.T) {
	t.Parallel()
	const formHash = "9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e"
	for _, tc := range []struct {
		name, method, target, body, token string
		header                            http.Header
		signed, signature                 string
	}{
		{
			name: "get-vanilla", method: "GET", target: "/",
			signed: "host;x-amz-date", signature: "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31",
		},
		{
			name: "get-vanilla-query-order-key-case", method: "GET", target: "/?Param2=value2&Param1=value1",
			signed: "host;x-amz-date", signature: "b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500",
		},
		{
			name: "get-unreserved", method: "GET", target: "/-._~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz",
			signed: "host;x-amz-date", signature: "07ef7494c76fa4850883e2b006601f940f8a34d404d0cfa977f52a65bbf5f24f",
		},
		{
			name: "get-header-value-trim", method: "GET", target: "/",
			header: http.Header{"My-Header1": {" value1"}, "My-Header2": {` "a   b   c"`}},
			signed: "host;my-header1;my-header2;x-amz-date", signature: "acc3ed3afb60bb290fc8d2dd0098b9911fcaa05412b367055dee359757a9c736",
		},
		{
			name: "get-vanilla-with-session-token", method: "GET", target: "/",
			token:  "6e86291e8372ff2a2260956d9b8aae1d763fbf315fa00fa31553b73ebf194267",
			signed: "host;x-amz-date;x-amz-security-token", signature: "07ec1639c89043aa0e3e2de82b96708f198cceab042d4a97044c66dd9f74e7f8",
		},
		{
			name: "post-sts-header-before", method: "POST", target: "/",
			token:  "AQoDYXdzEPT//////////wEXAMPLEtc764bNrC9SAPBSM22wDOk4x4HIZ8j4FZTwdQWLWsKWHGBuFqwAeMicRXmxfpSPfIeoIYRqTflfKD8YUuwthAx7mSEI/qkPpKPi/kMcGdQrmGdeehM4IC1NtBmUpp2wUE8phUZampKsburEDy0KPkyQDYwT7WZ0wq5VSXDvp75YU9HFvlRd8Tx6q6fE8YQcHNVXAkiY9q6d+xo0rKwT38xVqr7ZD0u0iPPkUL64lIZbqBAz+scqKmlzm8FDrypNC9Yjc8fPOLn9FX9KSYvKTr4rvx3iSIlTJabIQwj2ICCR/oLxBA==",
			signed: "host;x-amz-date;x-amz-security-token", signature: "85d96828115b5dc0cfc3bd16ad9e210dd772bbebba041836c64533a82be05ead",
		},
		{
			name: "post-x-www-form-urlencoded", method: "POST", target: "/", body: "Param1=value1",
			header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Content-Length": {"13"}, "X-Amz-Content-Sha256": {formHash}},
			signed: "content-length;content-type;host;x-amz-content-sha256;x-amz-date", signature: "d3875051da38690788ef43de4db0d8f280229d82040bfac253562e56c3f20e0b",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), tc.method, "https://example.amazonaws.com"+tc.target, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.header != nil {
				req.Header = tc.header
			}
			creds := testCredentials
			creds.SessionToken = config.NewSecret(tc.token)
			sign(req, []byte(tc.body), creds, "us-east-1", "service", signingTime)
			want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=" + tc.signed + ", Signature=" + tc.signature
			if got := req.Header.Get("Authorization"); got != want {
				t.Errorf("Authorization = %s\nwant            %s", got, want)
			}
			if got := req.Header.Get("X-Amz-Security-Token"); got != tc.token {
				t.Errorf("token = %q", got)
			}
		})
	}
}

// The signatures are those that botocore 2.0.0dev155 of the AWS CLI makes for the
// same requests. A path is sent escaped and signed escaped once more, as every
// AWS service but S3 wants it, which is where a model ID with a colon or a slash
// goes wrong.
func TestModelIDsAreSignedAsTheAWSCLIDoes(t *testing.T) {
	t.Parallel()
	creds := testCredentials
	creds.SessionToken = config.NewSecret("session/token==")
	client := NewClient(Options{
		Endpoint: stream.Endpoint{BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com/"},
		AWS:      creds, Region: "us-east-1", Now: func() time.Time { return signingTime },
	})
	for _, tc := range []struct{ model, path, signature string }{
		{
			"anthropic.claude-sonnet-4-5-20250929-v1:0", "/model/anthropic.claude-sonnet-4-5-20250929-v1%3A0/converse-stream",
			"41ff1ded700abbb67a7f0f8057c61411e8f6736fba8d712b544464f32cb28dc1",
		},
		{
			"arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc123",
			"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A111122223333%3Aapplication-inference-profile%2Fabc123/converse-stream",
			"189ae0055c368c5e0af092edd712527bbe7d6bf5db34ab5c2bcc02bea5b79172",
		},
	} {
		req, err := client.post(context.Background(), tc.model, "converse-stream", eventStreamType, map[string][]int{"messages": {}})
		if err != nil {
			t.Fatal(err)
		}
		if got := req.URL.RequestURI(); got != tc.path {
			t.Errorf("path = %s, want %s", got, tc.path)
		}
		if _, got, _ := strings.Cut(req.Header.Get("Authorization"), "Signature="); got != tc.signature {
			t.Errorf("%s: signature = %s, want %s", tc.model, got, tc.signature)
		}
	}
}
