package memory

import "regexp"

const redacted = "[redacted]"

// secretAssignRe matches NAME=value where NAME looks like a key, token, secret
// or password; the name is kept so the text still says what was there.
var secretAssignRe = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|passw(?:or)?d|pwd|credentials?|auth)[a-z0-9_.-]*)(\s*=\s*)("[^"\n]*"|'[^'\n]*'|[^\s"'&;,]+)`)

// secretTokenRes match well-known credential shapes anywhere in the text.
var secretTokenRes = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
}

// ScrubSecretTokens replaces only well-known credential shapes (sk- keys,
// GitHub, AWS and Slack tokens, JWTs, bearer tokens, PEM private keys), not
// NAME=value pairs: for prose such as model output, where API_KEY=$TOKEN is
// an example, not a secret.
func ScrubSecretTokens(s string) string {
	for _, re := range secretTokenRes {
		s = re.ReplaceAllString(s, redacted)
	}
	return s
}

// ScrubSecrets replaces credentials in text bound for kode server with
// [redacted]: NAME=value pairs whose name looks like a key, token, secret or
// password, OpenAI-style sk- keys, GitHub tokens, AWS access key IDs, Slack
// tokens, JWTs, bearer tokens and PEM private key blocks.
// ponytail: pattern list, not entropy detection; add shapes here as they show up.
func ScrubSecrets(s string) string {
	// PEM blocks first, so their base64 body is not half-matched by later rules.
	s = secretTokenRes[0].ReplaceAllString(s, redacted)
	s = secretAssignRe.ReplaceAllString(s, "${1}${2}"+redacted)
	for _, re := range secretTokenRes[1:] {
		s = re.ReplaceAllString(s, redacted)
	}
	return s
}
