package memory

import (
	"regexp"
	"slices"
	"strings"
)

const (
	// secretKeyName is a name whose value is the secret itself.
	secretKeyName = `(?:passw(?:or)?d|passphrase|pwd|secret|` +
		`(?:api|access|secret|private|signing|encryption|master|license|client|shared|storage)[_.-]?key)`
	// qualifiedToken is a token that grants access, not a token of a parser.
	qualifiedToken = `(?:api|access|auth|bearer|bot|refresh|session|service|client|deploy|admin)[_.-]?token`
	// yamlKey starts a YAML or JSON key that may follow a list marker.
	yamlKey = `^([ \t]*(?:-[ \t]+)?)["']?[a-z0-9_.-]*?`
)

// blockRule redacts what a header line opens: the lines indented beyond it.
type blockRule struct {
	header   *regexp.Regexp // group 1 is the indent the block is deeper than
	item     func(line string) string
	atHeader bool // list items may sit at the header's indent
}

var blockRules = []blockRule{
	// password: | and the lines of the block.
	{header: blockHeaderRe, item: redactWholeLine},
	// API_TOKENS = [, SECRET_KEY = (, and the strings inside.
	{header: regexp.MustCompile(`(?i)^([ \t]*)(?:[a-z0-9_<>\[\]]+[ \t]+){0,4}["']?[a-z0-9_.-]*?(?:` +
		secretKeyName + `|` + qualifiedToken + `)s?["']?[ \t]*(?::[^=\n]*?)?(?::=|=|:)[ \t]*(?:\[[^\]\n]*\][a-z0-9_.]*)?[ \t]*[\[({][ \t]*(?://.*|#.*)?$`),
		item: redactStringLine},
	// passwords: and the list below it. A plain "secrets:" lists names.
	{header: regexp.MustCompile(`(?i)` + yamlKey + `(?:(?:passw(?:or)?d|passphrase|pwd|` + qualifiedToken +
		`|(?:api|secret|access|private|signing|encryption|master|license|client|shared|storage)[_.-]?key)s|(?:passw(?:or)?d|token)[_.-]?list)["']?[ \t]*:[ \t]*(?:#.*)?$`),
		item: redactListItem, atHeader: true},
	// DBPassword: with its Type and Default, as CloudFormation writes it.
	{header: regexp.MustCompile(`(?i)` + yamlKey + secretKeyName + `["']?[ \t]*:[ \t]*(?:#.*)?$`), item: redactDefault},
}

var (
	// heredocRe matches password = <<EOT; group 1 is the closing word, which
	// a placeholder such as <<YOUR_KEY>> or << parameters.key >> does not end.
	heredocRe = regexp.MustCompile(`(?i)` + secretWord + `["']?[ \t]*=[ \t]*<<[-~]?[ \t]*["']?([a-z_][a-z0-9_]*)["']?[ \t\r]*(?:[;)#,|].*)?$`)

	stringLineRe = regexp.MustCompile("^([ \\t]*[\"'`])([^\"'`\\n]*)([\"'`][ \\t]*,?[ \\t]*(?:[\\])}]+[;,]?)?[ \\t]*(?://.*|#.*)?)$")
	listItemRe   = regexp.MustCompile(`^([ \t]*-[ \t]+["']?)([^\s"'\[\]{}#&*!<|>:]+)(["']?[ \t]*(?:#.*)?)$`)
	defaultRe    = regexp.MustCompile(`^([ \t]*[Dd]efault[ \t]*:[ \t]*)[^\s#|>].*$`)

	// A Kubernetes Secret holds nothing but secrets under data and stringData.
	secretKindRe = regexp.MustCompile(`(?m)^kind:[ \t]*["']?Secret["']?[ \t]*$`)
	secretDataRe = regexp.MustCompile(`^([ \t]*)(?:data|stringData):[ \t]*(?:#.*)?$`)
	secretPairRe = regexp.MustCompile(`^([ \t]*[A-Za-z0-9_.-]+[ \t]*:[ \t]*)(.*)$`)
	documentRe   = regexp.MustCompile(`(?m)^---`)

	// <string name="api_key">value</string>, and <key>ApiSecret</key> with its
	// <string> below; group 1 stays.
	markupSecretRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(<[a-z][a-z0-9-]*[ \t][^<>\n]*(?:name|key)=["'][a-z0-9_.-]*?` + secretWord + `["'][^<>\n]*>)([^<\n]+)`),
		regexp.MustCompile(`(?i)(<key>[^<\n]*?` + secretWord + `</key>\s*<string>)([^<\n]+)`),
	}
)

// looksSecret tells a value from a label such as "Password" or a name such as
// DATABASE_URL: it has no space and holds what neither does.
func looksSecret(v string) bool {
	return !strings.ContainsAny(v, " \t") && secretShapeRe.MatchString(v)
}

func redactWholeLine(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))] + redacted
}

// redactShaped redacts group 2 of re in line when it looks like a secret.
func redactShaped(re *regexp.Regexp, line string) string {
	m := re.FindStringSubmatch(line)
	if m == nil || !looksSecret(m[2]) {
		return line
	}
	return m[1] + redacted + m[3]
}

func redactStringLine(line string) string { return redactShaped(stringLineRe, line) }

func redactListItem(line string) string { return redactShaped(listItemRe, line) }

func redactDefault(line string) string {
	return defaultRe.ReplaceAllString(line, "${1}"+redacted)
}

func redactSecretData(line string) string {
	m := secretPairRe.FindStringSubmatch(line)
	switch {
	case m == nil: // a line of a block value
		return redactWholeLine(line)
	case m[2] == "" || strings.ContainsRune("|>#", rune(m[2][0])):
		return line
	}
	return m[1] + redacted
}

// secretManifestLines marks the lines that belong to a Kubernetes Secret.
func secretManifestLines(s string) []bool {
	if !secretKindRe.MatchString(s) {
		return nil
	}
	var marked []bool
	for i, doc := range documentRe.Split(s, -1) {
		n := strings.Count(doc, "\n")
		if i == 0 {
			n++
		}
		secret := secretKindRe.MatchString(doc)
		for range n {
			marked = append(marked, secret)
		}
	}
	return marked
}

// openBlock returns the rule whose block line opens, and that block's indent.
func openBlock(line string, inSecret bool) (*blockRule, int) {
	if inSecret {
		if m := secretDataRe.FindStringSubmatch(line); m != nil {
			return &blockRule{item: redactSecretData}, len(m[1])
		}
	}
	if !namesSecret(line) {
		return nil, 0
	}
	for i := range blockRules {
		if m := blockRules[i].header.FindStringSubmatch(line); m != nil {
			return &blockRules[i], len(m[1])
		}
	}
	return nil, 0
}

func (b *blockRule) holds(line string, indent int) bool {
	text := strings.TrimLeft(line, " \t")
	depth := len(line) - len(text)
	return text == "" || depth > indent || b.atHeader && depth == indent && strings.HasPrefix(text, "- ")
}

// heredocWord returns the closing word of the here-document line opens for a
// secret, or "". Without that word below it is no here-document, and taking it
// for one would redact the rest of the file.
func heredocWord(line string, below []string) string {
	if !strings.Contains(line, "<<") || !namesSecret(line) {
		return ""
	}
	m := heredocRe.FindStringSubmatch(line)
	if m == nil || !slices.ContainsFunc(below, func(l string) bool { return strings.TrimSpace(l) == m[1] }) {
		return ""
	}
	return m[1]
}

// redactBlocks redacts, line by line, the values a header gives to a secret:
// YAML blocks and lists, bracketed lists, parameter defaults, Secret manifests
// and here-documents. The number of lines stays.
func redactBlocks(s string) string {
	lines := strings.Split(s, "\n")
	secretDoc := secretManifestLines(s)
	var open *blockRule
	indent, until := 0, ""
	for i, line := range lines {
		switch {
		case until != "":
			if strings.TrimSpace(line) == until {
				until = ""
			} else {
				lines[i] = redactWholeLine(line)
			}
			continue
		case open != nil && open.holds(line, indent):
			if strings.TrimSpace(line) != "" {
				lines[i] = open.item(line)
			}
			continue
		}
		// The patterns are slow, so only a line that could hold one is matched.
		if word := heredocWord(line, lines[i+1:]); word != "" {
			open, until = nil, word
			continue
		}
		open, indent = openBlock(line, i < len(secretDoc) && secretDoc[i])
	}
	return strings.Join(lines, "\n")
}

// redactMarkup redacts the element text that XML and plist files give a secret.
func redactMarkup(s string) string {
	if !strings.Contains(s, "</") || !namesSecret(s) {
		return s
	}
	for _, re := range markupSecretRes {
		s = re.ReplaceAllStringFunc(s, func(match string) string {
			m := re.FindStringSubmatch(match)
			if !looksSecret(m[2]) {
				return match
			}
			return m[1] + redacted
		})
	}
	return s
}

// commandSecretRes match the secrets command lines and server configs take with
// no name beside them; group 1 stays. A variable or placeholder stays too.
var commandSecretRes = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^([ \t]*(?:requirepass|masterauth)[ \t]+["']?)[^\s"'$<{][^\s"']*`),
	regexp.MustCompile(`(docker[ \t]+login\b[^\n]*?[ \t](?:-p|--password)(?:[ \t]+|=)["']?)[^\s"'$<{-][^\s"']*`),
	regexp.MustCompile(`(curl\b[^\n]*?[ \t](?:-u|--user)(?:[ \t]+|=)["']?[^\s:"'$<{]+:)[^\s"'$<{][^\s"']*`),
}

func redactCommands(s string) string {
	if !strings.Contains(s, "requirepass") && !strings.Contains(s, "masterauth") &&
		!strings.Contains(s, "docker") && !strings.Contains(s, "curl") {
		return s
	}
	return keepingGroups(commandSecretRes)(s)
}
