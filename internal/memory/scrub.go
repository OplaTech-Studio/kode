package memory

import (
	"regexp"
	"strings"
)

const redacted = "[redacted]"

// secretAssignRe matches NAME=value where NAME looks like a key, token, secret
// or password; the name is kept so the text still says what was there.
var secretAssignRe = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|passw(?:or)?d|pwd|credentials?|auth)[a-z0-9_.-]*)(\s*=\s*)("[^"\n]*"|'[^'\n]*'|[^\s"'&;,]+)`)

const (
	keyBegin = `-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	keyEnd   = `-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	// The lines that may follow a BEGIN line: base64 body, a short last line
	// of it, and a blank line or armor header before it.
	keyBody   = `[^\n]*[A-Za-z0-9+/]{40}[^\n]*`
	keyTail   = `[ \t]*=?[A-Za-z0-9+/]+={0,2}[ \t]*(?m:$)`
	keyHeader = `[ \t]*(?:(?:Proc-Type|DEK-Info|Version|Comment|Charset|MessageID|Hash):[^\n]*)?`
)

// privateKeyRe matches a PEM or PGP private key block; without its END line it
// runs to the end of the text. keyBlockRe is its form for a whole file, where
// an unfinished block ends with its last line of key material, so that one
// mention of a BEGIN line does not take the rest of the file with it.
var (
	privateKeyRe = regexp.MustCompile(`(?s)` + keyBegin + `.*?(?:` + keyEnd + `|\z)`)
	keyBlockRe   = regexp.MustCompile(keyBegin + `(?:(?s:.*?)` + keyEnd +
		`|[^\n]*(?:\n(?:` + keyBody + `|` + keyTail + `|` + keyHeader + `))*)`)
)

// secretTokenRes match well-known credential shapes anywhere in the text.
var secretTokenRes = []*regexp.Regexp{
	privateKeyRe,
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
}

// RedactPrivateKeys replaces private key blocks with [redacted] and keeps the
// number of lines, for text that is cut into pieces afterwards: a piece from
// the middle of a key carries nothing to recognize it by.
func RedactPrivateKeys(s string) string {
	return keyBlockRe.ReplaceAllStringFunc(s, func(m string) string {
		// The marker goes after the block's newlines, so that a key at the end
		// of the text still leaves the same number of lines.
		block := strings.TrimRight(m, " \t\n")
		return strings.Repeat("\n", strings.Count(block, "\n")) + redacted + m[len(block):]
	})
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
	// Key blocks first, so their base64 body is not half-matched by later rules.
	s = privateKeyRe.ReplaceAllString(s, redacted)
	s = secretAssignRe.ReplaceAllString(s, "${1}${2}"+redacted)
	for _, re := range secretTokenRes[1:] {
		s = re.ReplaceAllString(s, redacted)
	}
	return s
}
