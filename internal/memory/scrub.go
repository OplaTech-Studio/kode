package memory

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/textutil"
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
	// A value is not a list marker or a comment sign before a space, nor the
	// bracket that opens a list, and "<" ends it only where it opens a closing tag.
	bare = `(?:[^\s"'&;,=<>#\[({-]|[#\[({-][^\s"'&;,<\])}])(?:[^\s"'&;,<]|<(?:[^/\s"'&;,]|(?m:$)))*`
	// A value on a later line stands alone there and does not end in ":",
	// which would make it the next key.
	// Nor does it hold "=" inside, which would make it the next assignment.
	belowValue = `(?:` + quoted + `|[^\s"'&;,=<>#\[({-](?:[^\s"'&;,<=]*[^\s"'&;,<:=])?=*)`
	endsLine   = `([ \t\r]*(?:$|[,;#)}\]]))`
	// quotedSpan runs from the first quote on a line to the last one.
	quotedSpan = "[\"'`][^\n]*[\"'`]"
)

const (
	keyBegin = `-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	keyEnd   = `-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
)

// privateKeyRe matches a PEM or PGP private key block; without its END line it
// runs to the end of the text.
var (
	privateKeyRe = textutil.Lazily(`(?s)` + keyBegin + `.*?(?:` + keyEnd + `|\z)`)
	keyBeginRe   = textutil.Lazily(keyBegin)
	keyEndRe     = textutil.Lazily(keyEnd)
	// keyMaterialRe matches a line, or a line of an escaped string, that
	// starts with a long run of base64, as the body of a key does whatever
	// quotes, list marker or comment sign surround it.
	keyMaterialRe = textutil.Lazily(`(?m)(?:^|\\[rn])[^A-Za-z0-9\n]*[A-Za-z0-9+/]{32}`)
)

// authSchemeRe matches the credentials of an Authorization header; group 1
// stays. It runs before the pair rules, which would take "Basic" or "Token" for
// the value.
var authSchemeRe = textutil.Lazily("(?i)(authorization[\"'`]?(?:[ \t]*[:=,][ \t]*[\"'`]?|[ \t]+[\"'`])(?:basic|token|apikey|api-key)[ \t]+)[a-z0-9+/_.~-]{8,}={0,2}")

// assignRe and colonPairRe match NAME=value and NAME: value (env files, YAML,
// JSON and prose), pairBelowRe the same with the value on a later line. Group
// 1, the name and separator, stays, so the text still says what was there.
var (
	assignRe     = textutil.Lazily(`(?i)(` + vagueWord + `[ \t]*=[ \t]*)(?:` + quoted + `|` + bare + `)`)
	colonPairRe  = textutil.Lazily(`(?i)(` + secretWord + `["']?[ \t]*:[ \t]*)(?:` + quoted + `|` + bare + `)`)
	pairBelowRe  = textutil.Lazily(`(?im)((?:` + vagueWord + `[ \t]*=|` + secretWord + `["']?[ \t]*:)[ \t\r]*\n\s*)` + belowValue + endsLine)
	tokenCountRe = textutil.Lazily(`(?i)tokens[ \t]*=\s*$`)
	numberRe     = textutil.Lazily(`^(?:[0-9]{1,9}|[0-9]{1,3}(?:_[0-9]{3})+)[.:)]?$`)
	// inCodeRe matches a bare value that code holds and no password is: the
	// placeholder of a query, a constant, a call, and an exported field that is
	// named as a secret itself, such as opts.Remote.APIKey.
	inCodeRe = textutil.Lazily(`^(?:\?|(?i:true|false|nil|null|none|undefined)|[A-Za-z][A-Za-z_]*(?:\.[A-Za-z_]+)*\(.*|` +
		`[a-z][A-Za-z]*(?:\.[A-Za-z]+)*\.(?:[A-Z][A-Za-z]*)?(?:Key|Token|Secret|Auth|Password|Credential)[A-Za-z]*)$`)
	// authorRe matches the name of who wrote something, which begins as "auth" does.
	authorRe = textutil.Lazily(`(?i)authors?(?:_?(?:name|id))?["']?[ \t]*:?[=:][ \t]*$`)
	// plainWordRe matches a word, a number or a duration such as 30-day.
	plainWordRe = textutil.Lazily(`^(?:[A-Za-z]+|[0-9]+(?:-[a-z]+|[a-z])?)$`)
	// isPairRe matches "password is value" and "with password value": group 1
	// stays, group 2 is a quoted value, group 3 a bare one that ends its
	// clause.
	isPairRe = textutil.Lazily(`(?im)((?:` + secretWord + `[ \t]+(?:is|was)|\b(?:with|using|via)[ \t]+(?:(?:the|a)[ \t]+)?(?:` + secretWord +
		`|api[ \t]key))[ \t]+)(?:(` + quoted + `)|(` + bare + `)([ \t]*(?:$|[.,;)\]}"'])))`)
	// secretShapeRe matches what a password holds and an identifier does not.
	secretShapeRe = textutil.Lazily(`[-0-9!@#$%^&*+~]`)
	// describesRe matches a value that holds a digit or a hyphen and still
	// says something about a secret: a duration, an algorithm or a compound
	// such as short-lived.
	describesRe = textutil.Lazily(`(?i)^(?:[0-9]+-?(?:ms|[smhdwy]|mo|sec|second|min|minute|hour|day|week|month|year)s?|` +
		`(?:aes|rsa|sha|hs|rs|es|ps|md|pbkdf|hmac)-?[0-9]+(?:-?(?:gcm|cbc))?|argon2(?:id?|d)?|bcrypt|scrypt|ed25519|x509|oauth2|` +
		`(?:auto|self|per|non|pre|post|short|long|single|multi|one|read|write|case)-[a-z]+|` +
		`[a-z]+-(?:lived|generated|based|only|side|time|specific|bound|encoded|signed|managed|protected|encrypted|rotated|issued|` +
		`scoped|wide|safe|like|style|level|free|ready|aware|backed|sensitive|dependent|independent|defined|provided|configured|` +
		`derived|prefixed|enabled|disabled|optional|required))$`)
	// goTestRe matches what "--- PASS:" of go test names. A digit right after
	// "Test" would fit a password better.
	goTestRe = textutil.Lazily(`^(?:Test|Benchmark|Fuzz|Example)[A-Z_]`)
	// listedRe matches two more things after the first of a list, each in words, as
	// in "the tests pass: nesting, alias bombs, wide maps".
	listedRe = textutil.Lazily(`^(?:,[ \t]+[a-z][a-z-]*(?:[ \t]+[a-z-]+)*){2,}[ \t]*(?:[,.;"'\n]|$)`)
	// pluralNameRe matches the name of a kind of secret, as in "secrets:".
	pluralNameRe = textutil.Lazily(`(?i)(?:secrets|credentials|passwords|tokens|keys)["']?[ \t]*:`)
)

// describes reports that value, quoted or with the punctuation that ends a
// sentence, says something about a secret instead of being one.
func describes(value string) bool {
	return describesRe.Get().MatchString(strings.Trim(value, "\"'`.,;:!?()[]{}"))
}

var (
	// namedValueRe matches a relation that names its object as the secret
	// itself, as in "has_password", "api keys" or "password_for_admin"; group
	// 1 is set for a plural, which can also name a kind of thing, as in
	// "manages_secrets Vault".
	namedValueRe = textutil.Lazily(`(?i)(?:passw(?:or)?d|passphrase|pwd|secret|credential|token|` +
		`(?:api|access|secret|private|signing|encryption|master|auth|session|license|client|service|account|shared|storage)[_ .-]?key|` +
		`(?:\b|[_ .-])pass)(s)?(?:[_ -](?:is|value))?(?:[_ -](?:for|of|on|at|to)(?:[_ -].*)?)?$`)
	copulaRe = textutil.Lazily(`(?i)^(?:is|equals|=|value|set[_ ]to)$`)
	// handlingRe starts a relation whose object says where or how a secret is
	// handled, as in "stores_secret Vault".
	handlingRe = textutil.Lazily(`(?i)^(?:stores|mounts|hashes|reads|manages|rotates|encrypts|validates|requires|needs|generates|` +
		`issues|signs|checks|verifies|loads|fetches|protects|supports)(?:[_ -]|$)`)
	// mentioningRe starts one whose object can be the secret or a kind of it,
	// as in "uses_token JWT", so only the shape of the value tells.
	mentioningRe = textutil.Lazily(`(?i)^(?:uses|accepts|expects|sends|takes|returns|provides)(?:[_ -]|$)`)
	// statesRe matches an object that names a state or a variable.
	statesRe = textutil.Lazily(`^(?:\$.*|[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+|(?i:optional|required|none|no|yes|true|false|` +
		`disabled|enabled|unset|empty|missing|rotated|expired|unused|random|temporary))$`)
)

// ScrubFactObject returns a stored fact's object as it may be shared: redacted
// when the relation, or the subject of "X is Y", names it as a secret. The
// sentence the fact makes has only a space between the name and the value,
// which ScrubSecrets cannot read. Of an object of several words, only a first
// word shaped like a secret is one; the rest describes it.
func ScrubFactObject(subject, relation, object string) string {
	name := strings.TrimSpace(relation)
	if copulaRe.Get().MatchString(name) {
		name = strings.TrimSpace(subject)
	}
	m := namedValueRe.Get().FindStringSubmatch(name)
	words := strings.Fields(object)
	if m == nil || len(words) == 0 || handlingRe.Get().MatchString(name) {
		return object
	}
	value := strings.TrimRight(words[0], ".,;:)")
	wordCanBeKind := len(words) > 1 || m[1] != "" || mentioningRe.Get().MatchString(name)
	if statesRe.Get().MatchString(value) || wordCanBeKind && !shapedLikeSecret(value) {
		return object
	}
	return strings.Replace(object, value, redacted, 1)
}

// shapedLikeSecret reports that value holds what a password does and a word, a
// number or a duration does not.
func shapedLikeSecret(value string) bool {
	return secretShapeRe.Get().MatchString(value) && !plainWordRe.Get().MatchString(value) && !describes(value)
}

func redactPairs(s string) string {
	s = replaceValues(assignRe, s, countsTokens)
	s = replaceValues(colonPairRe, s, saysAbout)
	s = replaceValues(pairBelowRe, s, countsTokens)
	return isPairRe.Get().ReplaceAllStringFunc(s, redactStatedValue)
}

// redactStatedValue redacts the value of an isPairRe match when it is quoted
// or shaped like a secret, not like the next word of a sentence or a name in
// code.
func redactStatedValue(match string) string {
	m := isPairRe.Get().FindStringSubmatch(match)
	if m[2] != "" && !describes(m[2]) {
		return m[1] + redacted
	}
	value := strings.TrimRight(m[3], ".:!?)]}")
	if !shapedLikeSecret(value) || strings.ContainsAny(value, ".()[]{}") {
		return match
	}
	return m[1] + redacted + m[3][len(value):] + m[4]
}

// saysAbout reports that value, after "name:", describes the secret, is a test
// that passed or the first of a list of what passes, or is the first word of a sentence, as in "db password: read from Vault" and, after a
// plural name, "secrets: Vault, never in env files".
// ponytail: a password that is one plain word with words after it reads as
// prose too; only a dictionary could tell them apart.
func saysAbout(name, value, rest string) bool {
	if describes(value) || strings.TrimSpace(name) == "PASS:" && goTestRe.Get().MatchString(value) {
		return true
	}
	if !plainWordRe.Get().MatchString(value) {
		return false
	}
	next := strings.TrimLeft(rest, " \t")
	r, _ := utf8.DecodeRuneInString(next)
	if next != rest && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '`') {
		return true
	}
	return strings.HasPrefix(rest, ",") && pluralNameRe.Get().MatchString(name) ||
		strings.TrimSpace(name) == "pass:" && listedRe.Get().MatchString(rest)
}

// mappingKey starts a line that gives a YAML or JSON key; "case x.Token:" and
// "if not password:" are not one.
const mappingKey = `^[ \t]*(?:-[ \t]+)?["']?[a-z0-9_.-]*`

// gatedRe is a pattern with words of which every match holds one. They are
// looked for in the text in lower case with no blanks, backslashes or quotes,
// which is far cheaper than running the pattern.
type gatedRe struct {
	words []string
	re    *textutil.LazyRegexp
}

var squeezer = strings.NewReplacer(" ", "", "\t", "", "\r", "", `\`, "", `"`, "", "'", "")

// applicable returns the patterns of rules that could match s.
func applicable(rules []gatedRe, s string) []*textutil.LazyRegexp {
	text := squeezer.Replace(strings.ToLower(s))
	var res []*textutil.LazyRegexp
	for _, r := range rules {
		if containsAny(text, r.words) {
			res = append(res, r.re)
		}
	}
	return res
}

func containsAny(s string, words []string) bool {
	return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(s, w) })
}

// valueBelowRes match a value given to a secret on a later line, which a piece
// of a file can hold without the name; the groups stay. They also run over the
// local index, so each asks for more than a secret's name at the end of a line.
var valueBelowRes = []gatedRe{
	// Kubernetes env: name: DB_PASSWORD, then value: on the next line.
	{[]string{"value:"}, textutil.Lazily(`(?i)((?:name|key)["']?[ \t]*:[ \t]*["']?[a-z0-9_.-]*?` + secretWord + `["']?,?[ \t]*(?:#[^\n]*)?\n(?:[ \t]*#[^\n]*\n)*[ \t]*["']?value["']?[ \t]*:[ \t]*)[^\n]+`)},
	// key =, or key: Type =, then the quoted value.
	{[]string{"=\n", "=>\n"}, textutil.Lazily("(?i)(" + vagueWord + "[\"']?[ \t]*(?::[^=\n\"'`]*)?(?::=|=>|=)[ \t]*\\\\?\n\\s*)" + quoted)},
	// secret || or secret ??, then the quoted fallback alone on its line.
	{[]string{"||\n", "??\n"}, textutil.Lazily("(?im)(" + secretWord + "[\"'\\]]*[^\"'`\n]*(?:\\|\\||\\?\\?)[ \t\r]*\n\\s*)" + quoted + "([ \t\r]*(?:$|[;,)\\]}]))")},
	// INSERT ... (password), then the VALUES.
	{[]string{"values"}, textutil.Lazily("(?i)(" + secretWord + "[^\n]*\\)[ \t\r]*\n[ \t]*values\\b[^\"'\n]*\n?[^\"'\n]*)" + quotedSpan)},
	// key:, then the quoted value.
	{[]string{":\n"}, textutil.Lazily(`(?im)(` + mappingKey + vagueWord + `["']?[ \t]*:[ \t]*\n\s*)` + quoted)},
	// Setenv("DB_PASSWORD", then the value.
	{[]string{",\n"}, textutil.Lazily("(?i)(\\(\\s*[\"'`][a-z0-9_.-]*?" + secretWord + "[\"'`][ \t]*,[ \t]*\n\\s*)" + quoted)},
	// WithPassword(, then the value as the only argument.
	{[]string{"(\n"}, textutil.Lazily(`(?i)(` + secretWord + `[ \t]*\([ \t]*\n\s*)` + quoted + `([ \t]*,?\s*\))`)},
	// password:, then a YAML scalar alone on its line.
	{[]string{":\n", ":#"}, textutil.Lazily(`(?im)(` + mappingKey + secretWord + `["']?[ \t]*:[ \t]*(?:#[^\n]*)?\n[ \t]+)[^\s"'\[\]{}#|>&*!<-][^\s:(]*([ \t]*)$`)},
}

// terraformDefaultRe matches the default of a Terraform variable named for a
// secret, any number of lines below the name; group 1 stays.
var terraformDefaultRe = textutil.Lazily(`(?i)(variable[ \t]+"[a-z0-9_.-]*` + secretWord + `"[ \t]*\{[^}]*?\bdefault[ \t]*=[ \t]*)` + quoted)

// blockHeaderRe matches the line that gives a secret a YAML block value; group
// 1 is what comes before the name, which the block is indented beyond.
var blockHeaderRe = textutil.Lazily(`(?i)^([ \t]*(?:-[ \t]+)?)["']?[a-z0-9_.-]*` + secretWord + `["']?[ \t]*:[ \t]*[|>][0-9+-]*[ \t]*(?:#.*)?$`)

// codeSecretRes match the other ways source code and config files give a
// secret its value; group 1 stays.
var codeSecretRes = []*textutil.LazyRegexp{
	// Everything quoted after the name on its line: a type before the value, a
	// call and its arguments, a comparison, SQL, a JSON name and value.
	textutil.Lazily("(?i)(" + secretWord + "[\"'`]?[^\"'`\n]*)" + quotedSpan),
	// The same after a vaguer name that is given a value.
	textutil.Lazily("(?i)(" + vagueWord + "[\"']?[ \t]*(?::=|=>|[:=])[^\"'`\n]*)" + quotedSpan),
	// A whole line NAME: value or NAME=value, whatever the value holds.
	textutil.Lazily(`(?im)^([ \t]*(?:-[ \t]+|export[ \t]+)?["']?[a-z0-9_.-]*` + secretWord + `["']?[ \t]*[:=][ \t]*)(?:[^\s=>\[{(#<]|<[^<\n]|#[^ \t\n])[^\n]*$`),
	// key := value, "auth" => value, <token>value</token>, and the value on a
	// later line.
	textutil.Lazily(`(?i)(` + vagueWord + `(?:["']?[ \t]*(?::=|=>|[:=])[ \t]*|>))(?:` + quoted + `|` + bare + `)`),
	textutil.Lazily(`(?im)(` + vagueWord + `["']?[ \t]*(?::=|=>|[:=])[ \t\r]*\\?\n\s*)` + belowValue + endsLine),
	// Dockerfile: ENV DB_PASSWORD value
	textutil.Lazily(`(?im)^([ \t]*(?:ENV|ARG)[ \t]+[a-z0-9_.-]*` + secretWord + `[ \t]+)[^\s=][^\n]*`),
	// --password value
	textutil.Lazily(`(?i)(--[a-z0-9-]*` + secretWord + `[ \t]+)[^\s"'-][^\s"']*`),
}

// secretHints are the words of which every secret name holds one.
var secretHints = []string{"key", "auth", "pass", "pwd", "secret", "credential", "token"}

func namesSecret(line string) bool {
	return containsAny(strings.ToLower(line), secretHints)
}

// opensBlockRe matches what stands where a value would but only opens one: a
// YAML "|", or the bracket of a list, map, type or call.
var opensBlockRe = textutil.Lazily(`^(?:[|>][0-9+-]*|(?:&|new )?(?:[A-Za-z_][\w.]*)?(?:\[[^\]\n]*\][\w.*\[\]]*|<[^\n]*>)?[\[({]+)[ \t\r]*$`)

// opensBlock reports that value, followed by rest, is no value: it opens a
// block, or a list or map that closes on the same line, whose entries are
// redacted one by one.
func opensBlock(value, rest string) bool {
	if opensBlockRe.Get().MatchString(value) {
		return true
	}
	line, _, _ := strings.Cut(rest, "\n")
	return value != "" && (value[0] == '[' && strings.Contains(line, "]") || value[0] == '{' && strings.Contains(line, "}"))
}

// replaceValues redacts, in each match of re, what is between group 1, which
// starts it, and group 2 or else its end. It leaves what only opens a block, what
// only code holds, and what keep, when given, reports.
func replaceValues(re *textutil.LazyRegexp, s string, keep func(name, value, rest string) bool) string {
	var out strings.Builder
	done := 0
	for _, m := range re.Get().FindAllStringSubmatchIndex(s, -1) {
		end := m[1]
		if len(m) > 4 && m[4] >= 0 {
			end = m[4]
		}
		value, rest := s[m[3]:end], s[end:]
		name := s[m[0]:m[3]]
		if opensBlock(value, rest) || inCodeRe.Get().MatchString(value) || authorRe.Get().MatchString(name) || keep != nil && keep(name, value, rest) {
			continue
		}
		out.WriteString(s[done:m[3]] + redacted)
		done = end
	}
	out.WriteString(s[done:])
	return out.String()
}

// countsTokens reports that a pair is a number of tokens, such as
// "max_tokens = 4096". The name of a secret is in the singular.
func countsTokens(name, value, _ string) bool {
	return tokenCountRe.Get().MatchString(name) && numberRe.Get().MatchString(value)
}

// keepingGroups applies res in turn, each keeping its groups.
func keepingGroups(res []*textutil.LazyRegexp) func(string) string {
	return func(s string) string {
		for _, re := range res {
			s = replaceValues(re, s, nil)
		}
		return s
	}
}

// redactNearNames applies redact to every line that names a secret and the two
// below it, which is as far as these rules reach. Their patterns are too slow to
// run over text that names no secret, which is most source code.
func redactNearNames(s string, redact func(string) string) string {
	lines := strings.SplitAfter(s, "\n")
	var out strings.Builder
	done := 0 // lines written
	for i := 0; i < len(lines); i++ {
		if !namesSecret(lines[i]) {
			continue
		}
		end := i + 3
		for j := i + 1; j < min(end, len(lines)); j++ {
			if namesSecret(lines[j]) {
				end = j + 3
			}
		}
		end = min(end, len(lines))
		out.WriteString(strings.Join(lines[done:i], "") + redact(strings.Join(lines[i:end], "")))
		done, i = end, end-1
	}
	out.WriteString(strings.Join(lines[done:], ""))
	return out.String()
}

// urlPasswordRe matches the password of scheme://user:password@host.
var urlPasswordRe = textutil.Lazily(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s/?#:@"'<>\\]*:)[^\s/?#"'<>\\]+@`)

// secretTokenRes match well-known credential shapes anywhere in the text.
var secretTokenRes = []*textutil.LazyRegexp{
	privateKeyRe,
	textutil.Lazily(`\bsk-[A-Za-z0-9_-]{16,}`),
	textutil.Lazily(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`),
	textutil.Lazily(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	textutil.Lazily(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	textutil.Lazily(`\bglpat-[A-Za-z0-9_-]{20,}`),
	textutil.Lazily(`\bnpm_[A-Za-z0-9]{36}`),
	textutil.Lazily(`\bAIza[A-Za-z0-9_-]{35}`),
	textutil.Lazily(`\bA(?:KI|SI)A[0-9A-Z]{16}\b`),
	textutil.Lazily(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	textutil.Lazily(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}`),
	textutil.Lazily(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`),
	textutil.Lazily(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
	// Hugging Face, Groq, Replicate, Supabase, Linear, Notion, DigitalOcean and Shopify, which use
	// letters and digits alone: a name in code that begins like one goes on with "_".
	textutil.Lazily(`\b(?:hf|gsk|r8|sbp|lin_api|ntn|do[opr]_v1|shp(?:at|ca|pa|ss))_[A-Za-z0-9]{30,}`),
	// Perplexity, xAI, NVIDIA, Tavily, Google's OAuth clients and access tokens, PyPI, Docker, Figma, Vault and age.
	textutil.Lazily(`\b(?:pplx-[A-Za-z0-9]{40,}|xai-[A-Za-z0-9]{60,}|nvapi-[A-Za-z0-9_-]{60,}|tvly-(?:dev-|prod-)?[A-Za-z0-9]{24,}|GOCSPX-[A-Za-z0-9_-]{24,}|ya29\.[A-Za-z0-9_-]{30,}|` +
		`pypi-AgE[A-Za-z0-9_-]{30,}|dckr_[op]at_[A-Za-z0-9_-]{20,}|figd_[A-Za-z0-9_-]{30,}|hvs\.[A-Za-z0-9_-]{24,}|AGE-SECRET-KEY-1[A-Z0-9]{50,})`),
	textutil.Lazily(`\bhooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9/_-]{20,}`),
}

// RedactAcrossLines redacts, in a whole file, the secrets that take more than
// one line: private key blocks and values given to a secret on a later line.
// Chunks are cut and scrubbed one by one, and a piece from the middle of such a
// secret carries nothing to recognize it by. The number of lines is kept.
func RedactAcrossLines(s string) string {
	// Blocks first: the other rules would take a header's "|" for the value.
	s = redactMarkup(redactBlocks(redactPrivateKeys(s)))
	s = terraformDefaultRe.Get().ReplaceAllString(s, "${1}"+redacted)
	return redactNearNames(redactNearNames(redactCommands(s), redactFlow), func(near string) string {
		return keepingGroups(applicable(valueBelowRes, near))(near)
	})
}

// redactPrivateKeys replaces private key blocks with [redacted]. A BEGIN line
// with no END line and no key material after it is only a mention, in
// documentation or a parser: it stays, so the text after it can still be found,
// and whatever scrubs one of the pieces takes it from there.
func redactPrivateKeys(s string) string {
	return privateKeyRe.Get().ReplaceAllStringFunc(s, func(block string) string {
		body := block[len(keyBeginRe.Get().FindString(block)):]
		if !keyEndRe.Get().MatchString(body) && !keyMaterialRe.Get().MatchString(body) {
			return block
		}
		// The marker goes after the block's newlines, so that a key at the end
		// of the text still leaves the same number of lines.
		trimmed := strings.TrimRight(block, " \t\n")
		return strings.Repeat("\n", strings.Count(trimmed, "\n")) + redacted + block[len(trimmed):]
	})
}

// ScrubSecretTokens replaces only well-known credential shapes (sk- and Stripe
// keys, GitHub, GitLab, npm, Google, AWS and Slack tokens and webhooks, JWTs,
// bearer tokens, private key blocks), not NAME=value pairs: for prose such as model
// output, where API_KEY=$TOKEN is an example, not a secret.
func ScrubSecretTokens(s string) string {
	for _, re := range secretTokenRes {
		s = re.Get().ReplaceAllString(s, redacted)
	}
	return s
}

// ScrubSecrets replaces credentials in text bound for kode server or recalled
// unasked with [redacted]: NAME=value and NAME: value pairs whose name looks
// like a key, token, secret or password, the password in a URL, and the shapes
// of ScrubSecretTokens.
// ponytail: pattern list, not entropy detection; add shapes here as they show up.
func ScrubSecrets(s string) string {
	// Blocks and lists first: the pair rules leave what only opens one.
	return scrubPairs(RedactAcrossLines(s))
}

func scrubPairs(s string) string {
	// Shapes first, key blocks among them: a pair rule would take the word
	// "Bearer" for the value and leave the token after it.
	s = ScrubSecretTokens(s)
	s = urlPasswordRe.Get().ReplaceAllString(s, "${1}"+redacted+"@")
	s = authSchemeRe.Get().ReplaceAllString(s, "${1}"+redacted)
	return redactNearNames(redactCommands(s), redactPairs)
}

// ScrubCode is ScrubSecrets for source code and config files, where it also
// takes the literal given to a secret name in the languages the index parses.
// It redacts more than prose could lose.
func ScrubCode(s string) string {
	s = ScrubSecretTokens(s)
	s = authSchemeRe.Get().ReplaceAllString(RedactAcrossLines(s), "${1}"+redacted)
	return scrubPairs(redactNearNames(s, keepingGroups(codeSecretRes)))
}
