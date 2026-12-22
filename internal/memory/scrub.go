package memory

import (
	"regexp"
	"strings"
)

const redacted = "[redacted]"

// Pieces of the credential patterns. secretWord is the part of a name that says
// it holds a secret; vagueWord also takes "key" and "auth", which count only
// when a value is assigned to them directly. The text before the word needs no
// match: it is kept anyway.
const (
	secretWord = `(?:passw(?:or)?d|passphrase|pwd|secret|credentials?|token(?:\b|[_.-])|` +
		`(?:api|access|private|signing|encryption|master|auth|session|license|client|service|account|shared|storage)[_.-]?key|` +
		`(?:\b|[_.-]|(?-i:[a-z0-9]P))(?-i:[Pp]?)ass\b)[a-z0-9_.-]*`
	vagueWord = `(?:key|auth|token|` + secretWord + `)[a-z0-9_.-]*`
	quoted    = "(?:\"(?:[^\"\\\\\n]|\\\\.)+\"|'(?:[^'\\\\\n]|\\\\.)+'|`[^`\n]+`)"
	bare      = `[^\s"'&;,=<>][^\s"'&;,<]*`
	noQuote   = "(?:[^\n\"'`]|&'[a-z_]+)"
)

const (
	keyBegin = `-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	keyEnd   = `-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
)

// privateKeyRe matches a PEM or PGP private key block; without its END line it
// runs to the end of the text.
var (
	privateKeyRe = regexp.MustCompile(`(?s)` + keyBegin + `.*?(?:` + keyEnd + `|\z)`)
	keyBeginRe   = regexp.MustCompile(keyBegin)
	keyEndRe     = regexp.MustCompile(keyEnd)
	// keyMaterialRe matches a line, or a line of an escaped string, that
	// starts with a long run of base64, as the body of a key does whatever
	// quotes, list marker or comment sign surround it.
	keyMaterialRe = regexp.MustCompile(`(?m)(?:^|\\[rn])[^A-Za-z0-9\n]*[A-Za-z0-9+/]{32}`)
)

// secretPairRes match NAME=value and NAME: value (env files, YAML, JSON and
// prose). Group 1, the name and separator, stays, so the text still says what
// was there.
var secretPairRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(` + vagueWord + `\s*=\s*)(?:` + quoted + `|` + bare + `)`),
	regexp.MustCompile(`(?i)(` + secretWord + `["']?\s*:\s*)(?:` + quoted + `|` + bare + `)`),
}

// codeSecretRes match the other ways source code and config files give a
// secret its value; group 1 stays.
var codeSecretRes = []*regexp.Regexp{
	// A whole line NAME: value or NAME=value, whatever the value holds.
	regexp.MustCompile(`(?im)^([ \t]*(?:-[ \t]+|export[ \t]+)?["']?[a-z0-9_.-]*` + secretWord + `["']?[ \t]*[:=][ \t]*)[^\s=>\[{(][^\n]*$`),
	// user, password := "a", "b"
	regexp.MustCompile(`(?i)(` + secretWord + noQuote + `{0,60}=\s*)` + quoted + `(?:\s*,\s*` + quoted + `)+`),
	// The first quoted text after the name on its line: a type before the
	// value, a call, a comparison, SQL.
	regexp.MustCompile(`(?i)(` + secretWord + "[\"'`]?" + noQuote + `{0,60})` + quoted),
	// key := value, "auth" => value, <token>value</token>
	regexp.MustCompile(`(?i)(` + vagueWord + `(?:["']?\s*(?::=|=>|[:=])\s*|>))(?:` + quoted + `|` + bare + `)`),
	// Kubernetes env: name: DB_PASSWORD, then value: on the next line.
	regexp.MustCompile(`(?i)(` + secretWord + `["']?,?[ \t]*\n[ \t]*["']?value["']?[ \t]*:[ \t]*)[^\n]+`),
	// --password value
	regexp.MustCompile(`(?i)(--[a-z0-9-]*` + secretWord + `[ \t]+)[^\s"'-][^\s"']*`),
}

// secretHintRe matches wherever one of codeSecretRes can.
var secretHintRe = regexp.MustCompile(`(?i)key|auth|pass|pwd|secret|credential|token`)

// urlPasswordRe matches the password of scheme://user:password@host.
var urlPasswordRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s/?#:@"'<>\\]*:)[^\s/?#"'<>\\]+@`)

// secretTokenRes match well-known credential shapes anywhere in the text.
var secretTokenRes = []*regexp.Regexp{
	privateKeyRe,
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}`),
	regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`),
	regexp.MustCompile(`\bA(?:KI|SI)A[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
}

// RedactPrivateKeys replaces private key blocks with [redacted] and keeps the
// number of lines, for text that is cut into pieces afterwards: a piece from
// the middle of a key carries nothing to recognize it by. A BEGIN line with no
// END line and no key material after it is only a mention, in documentation or
// a parser: it stays, so the text after it can still be found, and whatever
// scrubs one of the pieces takes it from there.
func RedactPrivateKeys(s string) string {
	return privateKeyRe.ReplaceAllStringFunc(s, func(block string) string {
		body := block[len(keyBeginRe.FindString(block)):]
		if !keyEndRe.MatchString(body) && !keyMaterialRe.MatchString(body) {
			return block
		}
		// The marker goes after the block's newlines, so that a key at the end
		// of the text still leaves the same number of lines.
		trimmed := strings.TrimRight(block, " \t\n")
		return strings.Repeat("\n", strings.Count(trimmed, "\n")) + redacted + block[len(trimmed):]
	})
}

// ScrubSecretTokens replaces only well-known credential shapes (sk- and Stripe
// keys, GitHub, GitLab, npm, Google, AWS and Slack tokens, JWTs, bearer
// tokens, private key blocks), not NAME=value pairs: for prose such as model
// output, where API_KEY=$TOKEN is an example, not a secret.
func ScrubSecretTokens(s string) string {
	for _, re := range secretTokenRes {
		s = re.ReplaceAllString(s, redacted)
	}
	return s
}

// ScrubSecrets replaces credentials in text bound for kode server or recalled
// unasked with [redacted]: NAME=value and NAME: value pairs whose name looks
// like a key, token, secret or password, the password in a URL, and the shapes
// of ScrubSecretTokens.
// ponytail: pattern list, not entropy detection; add shapes here as they show up.
func ScrubSecrets(s string) string {
	// Key blocks first, so their base64 body is not half-matched by later rules.
	s = privateKeyRe.ReplaceAllString(s, redacted)
	s = urlPasswordRe.ReplaceAllString(s, "${1}"+redacted+"@")
	for _, re := range secretPairRes {
		s = re.ReplaceAllString(s, "${1}"+redacted)
	}
	return ScrubSecretTokens(s)
}

// ScrubCode is ScrubSecrets for source code and config files, where it also
// takes the literal given to a secret name in the languages the index parses.
// It redacts more than prose could lose.
func ScrubCode(s string) string {
	s = privateKeyRe.ReplaceAllString(s, redacted)
	// ponytail: these rules run at well under 1 MB/s on text that names a
	// secret, so a foreground upload of 256 KB can spend a second here; one
	// tokenizing pass, or running them only near a hint, is the upgrade.
	if secretHintRe.MatchString(s) {
		for _, re := range codeSecretRes {
			s = re.ReplaceAllString(s, "${1}"+redacted)
		}
	}
	return ScrubSecrets(s)
}
