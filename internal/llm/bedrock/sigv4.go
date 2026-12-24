package bedrock

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const signingAlgorithm = "AWS4-HMAC-SHA256"

// sign adds the headers of AWS Signature Version 4 to req:
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html.
// All headers that req has by then are signed.
func sign(req *http.Request, payload []byte, creds config.AWSCredentials, region, service string, now time.Time) {
	at := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", at)
	if !creds.SessionToken.IsEmpty() {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken.Value())
	}

	headers := map[string]string{"host": req.Host}
	for name := range req.Header {
		headers[strings.ToLower(name)] = strings.Join(strings.Fields(req.Header.Get(name)), " ")
	}
	names := slices.Sorted(maps.Keys(headers))
	signedHeaders := strings.Join(names, ";")
	canonical := []string{
		req.Method,
		escapePath(req.URL.EscapedPath()),
		strings.ReplaceAll(req.URL.Query().Encode(), "+", "%20"),
	}
	for _, name := range names {
		canonical = append(canonical, name+":"+headers[name])
	}
	canonical = append(canonical, "", signedHeaders, fmt.Sprintf("%x", sha256.Sum256(payload)))

	scope := []string{at[:8], region, service, "aws4_request"}
	key := []byte("AWS4" + creds.SecretAccessKey.Value())
	for _, part := range scope {
		key = hmacSHA256(key, part)
	}
	credentialScope := strings.Join(scope, "/")
	signature := hmacSHA256(key, strings.Join([]string{
		signingAlgorithm, at, credentialScope, fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(canonical, "\n")))),
	}, "\n"))
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%x",
		signingAlgorithm, creds.AccessKeyID.Value(), credentialScope, signedHeaders, signature))
}

func hmacSHA256(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}

// escape escapes all but the unreserved characters of RFC 3986, as AWS wants
// it. url.PathEscape would leave the colon of a model ID as it is.
func escape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func escapePath(path string) string {
	return strings.ReplaceAll(escape(path), "%2F", "/")
}
