package memory

import (
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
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
	header   *textutil.LazyRegexp // group 1 is the indent the block is deeper than
	items    []func(line string) string
	atHeader bool // list items may sit at the header's indent
	text     bool // the block is one string, with no headers inside it
}

const (
	// secretsPlural names several secrets; secretsName also takes the two
	// names that hold several without saying so. "storage keys" is left out:
	// web code names the entries of its local storage so.
	secretsPlural = `(?:(?:passw(?:or)?d|passphrase|pwd|secret|(?:api|access|secret|private|signing|encryption|master|license|client|shared)[_.-]?key|` +
		qualifiedToken + `)s|credentials)`
	secretsName = `(?:` + secretsPlural + `|credential|secret)`
	// bracketOpens follows a header's name: = [, : {, = map[string]string{
	// and = new Map([ with the types and calls they come with.
	bracketOpens = `["']?\]?[ \t]*(?::[^=\n]*?)?(?::=|=>|=|:)[ \t]*&?(?:(?:new[ \t]+)?[a-z0-9_.]*(?:\[[^\]\n]*\][a-z0-9_.*\[\]]*|<[^\n]*>)?)?[ \t]*[\[({]+[ \t\r]*(?://.*|#.*)?$`
	// bracketName starts the header of a bracketed list or map.
	bracketName = `(?i)^([ \t]*)(?:[a-z0-9_<>\[\]]+[ \t]+){0,4}["'$@]?[a-z0-9_.-]*?`
	// mappingHeader ends the header of a YAML map or list.
	mappingHeader = `["']?[ \t]*:[ \t\r]*(?:#.*)?$`
)

var blockRules = []blockRule{
	// password: | and the lines of the block.
	{header: blockHeaderRe, items: []func(string) string{redactWholeLine}, text: true},
	// secrets = {, apiTokens := map[string]string{ and the entries inside.
	{header: textutil.Lazily(bracketName + secretsName + bracketOpens),
		items: []func(string) string{redactStringLine, redactMapEntry}},
	// API_TOKEN = [, SECRET_KEY = (, and the strings inside. A singular name
	// can be a form field, whose other settings stay.
	{header: textutil.Lazily(bracketName + `(?:` + secretKeyName + `|` + qualifiedToken + `)` + bracketOpens),
		items: []func(string) string{redactStringLine}},
	// passwords: and the list or map below it. A plain "secrets:" lists names.
	{header: textutil.Lazily(`(?i)` + yamlKey + `(?:(?:passw(?:or)?d|passphrase|pwd|` + qualifiedToken +
		`|(?:api|secret|access|private|signing|encryption|master|license|client|shared|storage)[_.-]?key)s|(?:passw(?:or)?d|token)[_.-]?list)` +
		mappingHeader),
		items: []func(string) string{redactListItem, redactMapEntry}, atHeader: true},
	// secrets: and the entries of its map.
	{header: textutil.Lazily(`(?i)` + yamlKey + secretsName + mappingHeader),
		items: []func(string) string{redactDefault, redactMapEntry}},
	// DBPassword: with its Type and Default, as CloudFormation writes it.
	{header: textutil.Lazily(`(?i)` + yamlKey + `(?:` + secretKeyName + `|` + qualifiedToken + `)` + mappingHeader),
		items: []func(string) string{redactDefault}},
}

var (
	// flowRe matches a list or map of secrets written on one line; group 2 is
	// what is between its brackets.
	flowRe = textutil.Lazily(`(?i)((?:` + secretsPlural + `|` + secretKeyName + `|` + qualifiedToken + `)["']?[ \t]*[:=][ \t]*[\[{])([^\[\]{}\n]*)([\]}])`)
	// flowOpenings are how every match of flowRe opens, squeezed as for
	// gatedRe.
	flowOpenings = []string{":[", ":{", "=[", "={"}
	// flowItemRe splits an item of flowRe into its key, value and the space
	// after it.
	flowItemRe = textutil.Lazily(`^([ \t]*(?:["']?([A-Za-z0-9_.-]+)["']?[ \t]*[:=][ \t]*)?)(.*?)([ \t]*)$`)
	// tripleQuoteRe matches password = """; group 1 is the closing quotes.
	tripleQuoteRe = textutil.Lazily(`(?i)(?:` + secretKeyName + `|` + qualifiedToken + `|credentials?)s?["']?[ \t]*(?::[^=\n]*)?=[ \t]*[rbfu]{0,2}("""|''')`)

	// heredocRe matches password = <<EOT; group 1 is the closing word, which
	// a placeholder such as <<YOUR_KEY>> or << parameters.key >> does not end.
	heredocRe = textutil.Lazily(`(?i)` + secretWord + `["']?[ \t]*=[ \t]*<<[-~]?[ \t]*["']?([a-z_][a-z0-9_]*)["']?[ \t\r]*(?:[;)#,|].*)?$`)

	stringLineRe = textutil.Lazily("^([ \\t]*[\"'`])([^\"'`\\n]*)([\"'`][ \\t]*,?[ \\t]*(?:[\\])}]+[;,]?)?[ \\t]*(?://.*|#.*)?)$")
	listItemRe   = textutil.Lazily(`^([ \t]*-[ \t]+["']?)([^\s"'\[\]{}#&*!<|>:]+)(["']?[ \t]*(?:#.*)?)$`)
	defaultRe    = textutil.Lazily(`^([ \t]*[Dd]efault[ \t]*:[ \t]*)[^\s#|>].*$`)
	// mapEntryRe matches key: value, key = value and 'key' => value; group 2
	// is the key and group 3 the value.
	mapEntryRe = textutil.Lazily("(?i)^([ \\t]*(?:-[ \\t]+)?[\"'`]?([a-z0-9_.-]+)[\"'`]?[ \\t]*(?::|=>|=)[ \\t]*)(" +
		quoted + "|" + bare + ")([ \\t\\r]*[,;]?[ \\t\\r]*(?://.*|#.*)?)$")
	// describingKeyRe names an entry that says where a secret is or how it is
	// handled, not what it is.
	describingKeyRe = textutil.Lazily(`(?i)(?:name|file|path|dir|directory|ref|from|type|kind|class|provider|driver|namespace|version|store|engine|` +
		`url|uri|endpoint|region|format|encoding|mode|source|target|id|pattern|ttl|expir(?:y|es|ation)|expires[_-]?(?:in|at)|` +
		`lifetime|length|algorithm|alg|mechanism|rotation|timeout|interval|age|label|description|title|placeholder|autocomplete|` +
		`hint|example)$`)
	// shortNumberRe matches a number too short to be a secret: a port, a mode
	// or a count.
	shortNumberRe = textutil.Lazily(`^[0-9]{1,5}$`)
	// referenceRe matches an unquoted value that reads it from elsewhere: a
	// variable, a template or a name or call in code.
	referenceRe = textutil.Lazily(`(?i)^(?:\$|\{\{|~$|arn:|[a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)+$|[a-z_][a-z0-9_.]*[(\[])`)

	// A Kubernetes Secret holds nothing but secrets under data and stringData,
	// which sit in the column of its "kind", in YAML, JSON or a List.
	secretKindRe = textutil.Lazily(`(?m)^([ \t]*(?:-[ \t]+)?)["']?kind["']?[ \t]*:[ \t]*["']?Secret["']?[ \t\r]*,?[ \t\r]*$`)
	secretDataRe = textutil.Lazily(`^([ \t]*(?:-[ \t]+)?)["']?(?:data|stringData)["']?[ \t]*:[ \t]*\{?[ \t\r]*(?:#.*)?$`)
	secretPairRe = textutil.Lazily(`^([ \t]*["']?[A-Za-z0-9_./-]+["']?[ \t]*:[ \t]*)(.*)$`)
	documentRe   = textutil.Lazily(`(?m)^---`)

	// <string name="api_key">value</string>, and <key>ApiSecret</key> with its
	// <string> below; group 1 stays.
	markupSecretRes = []*textutil.LazyRegexp{
		textutil.Lazily(`(?i)(<[a-z][a-z0-9-]*[ \t][^<>\n]*(?:name|key)=["'][a-z0-9_.-]*?` + secretWord + `["'][^<>\n]*>)([^<\n]+)`),
		textutil.Lazily(`(?i)(<key>[^<\n]*?` + secretWord + `</key>\s*<string>)([^<\n]+)`),
	}
)

// looksSecret tells a value from a label such as "Password" or a name such as
// DATABASE_URL: it has no space and holds what neither does.
func looksSecret(v string) bool {
	return !strings.ContainsAny(v, " \t") && secretShapeRe.Get().MatchString(v)
}

func redactWholeLine(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))] + redacted
}

// redactShaped redacts group 2 of re in line when it looks like a secret.
func redactShaped(re *textutil.LazyRegexp, line string) string {
	m := re.Get().FindStringSubmatch(line)
	if m == nil || !looksSecret(m[2]) {
		return line
	}
	return m[1] + redacted + m[3]
}

func redactStringLine(line string) string { return redactShaped(stringLineRe, line) }

func redactListItem(line string) string { return redactShaped(listItemRe, line) }

// redactMapEntry redacts the value of an entry of a map of secrets.
func redactMapEntry(line string) string {
	m := mapEntryRe.Get().FindStringSubmatch(line)
	if m == nil || !secretEntry(m[2], m[3]) {
		return line
	}
	return m[1] + redacted + m[4]
}

// secretEntry reports that the entry of a map of secrets, or an item of a list
// with the key "", holds a secret.
func secretEntry(key, raw string) bool {
	value := strings.Trim(raw, "\"'`")
	return !describingKeyRe.Get().MatchString(key) && looksSecret(value) && !shortNumberRe.Get().MatchString(value) && !describes(value) &&
		(value != raw || !referenceRe.Get().MatchString(value))
}

// redactFlow redacts the secrets of lists and maps written on one line.
func redactFlow(s string) string {
	if !containsAny(squeezer.Replace(strings.ToLower(s)), flowOpenings) {
		return s
	}
	return flowRe.Get().ReplaceAllStringFunc(s, func(match string) string {
		m := flowRe.Get().FindStringSubmatch(match)
		items := strings.Split(m[2], ",")
		for i, item := range items {
			if p := flowItemRe.Get().FindStringSubmatch(item); p != nil && secretEntry(p[2], p[3]) {
				items[i] = p[1] + redacted + p[4]
			}
		}
		return m[1] + strings.Join(items, ",") + m[3]
	})
}

func redactDefault(line string) string {
	return defaultRe.Get().ReplaceAllString(line, "${1}"+redacted)
}

func redactSecretData(line string) string {
	m := secretPairRe.Get().FindStringSubmatch(line)
	switch {
	case m == nil: // a line of a block value
		return redactWholeLine(line)
	case m[2] == "" || strings.ContainsRune("|>#", rune(m[2][0])):
		return line
	}
	return m[1] + redacted
}

// secretColumns gives, for each line of s, the columns at which its YAML
// document says "kind: Secret".
func secretColumns(s string) [][]int {
	if !strings.Contains(s, "Secret") || !secretKindRe.Get().MatchString(s) {
		return nil
	}
	var lines [][]int
	for i, doc := range documentRe.Get().Split(s, -1) {
		var columns []int
		for _, m := range secretKindRe.Get().FindAllStringSubmatch(doc, -1) {
			columns = append(columns, len(m[1]))
		}
		n := strings.Count(doc, "\n")
		if i == 0 {
			n++
		}
		for range n {
			lines = append(lines, columns)
		}
	}
	return lines
}

// openBlock returns the rule whose block line opens, and that block's indent.
func openBlock(line string, secretAt [][]int, i int) (*blockRule, int) {
	if i < len(secretAt) {
		if m := secretDataRe.Get().FindStringSubmatch(line); m != nil && slices.Contains(secretAt[i], len(m[1])) {
			return &blockRule{items: []func(string) string{redactSecretData}}, len(m[1])
		}
	}
	if !mayOpenBlock(line) || !namesSecret(line) {
		return nil, 0
	}
	for i := range blockRules {
		if m := blockRules[i].header.Get().FindStringSubmatch(line); m != nil {
			return &blockRules[i], len(m[1])
		}
	}
	return nil, 0
}

// mayOpenBlock reports that line ends the way every header does, or holds a
// comment that could hide its end.
func mayOpenBlock(line string) bool {
	end := strings.TrimRight(line, " \t\r0123456789+-")
	return end != "" && strings.IndexByte("|>[({:", end[len(end)-1]) >= 0 ||
		strings.Contains(line, "#") || strings.Contains(line, "//")
}

type openedBlock struct {
	rule   *blockRule
	indent int
}

func (b openedBlock) holds(line string) bool {
	text := strings.TrimLeft(line, " \t")
	depth := len(line) - len(text)
	return text == "" || depth > b.indent || b.rule.atHeader && depth == b.indent && strings.HasPrefix(text, "- ")
}

// textMarks are what opens a here-document or a triple-quoted string.
var textMarks = []string{"<<", `"""`, "'''"}

// textOpens reports the here-document or triple-quoted string that line opens
// for a secret: what ends it, and line without what it holds of the string.
// Without an end below it is neither, and taking it for one would redact the
// rest of the file.
func textOpens(line string, below []string) (kept, until string) {
	if !containsAny(line, textMarks) || !namesSecret(line) {
		return line, ""
	}
	if m := heredocRe.Get().FindStringSubmatch(line); m != nil &&
		slices.ContainsFunc(below, func(l string) bool { return strings.TrimSpace(l) == m[1] }) {
		return line, m[1]
	}
	m := tripleQuoteRe.Get().FindStringSubmatchIndex(line)
	if m == nil {
		return line, ""
	}
	quotes, rest := line[m[2]:m[3]], line[m[3]:]
	if strings.Contains(rest, quotes) || !slices.ContainsFunc(below, func(l string) bool { return strings.Contains(l, quotes) }) {
		return line, ""
	}
	if strings.TrimSpace(rest) != "" {
		line = line[:m[3]] + redacted
	}
	return line, quotes
}

// textCloses redacts a line of the string that until ends, and reports whether
// it is the last one.
func textCloses(line, until string) (string, bool) {
	if until != `"""` && until != `'''` {
		if strings.TrimSpace(line) == until {
			return line, true
		}
		return redactWholeLine(line), false
	}
	before, after, found := strings.Cut(line, until)
	if !found {
		return redactWholeLine(line), false
	}
	if strings.TrimSpace(before) != "" {
		before = redactWholeLine(before)
	}
	return before + until + after, true
}

// redactBlocks redacts, line by line, the values a header gives to a secret:
// YAML blocks, lists and maps, bracketed lists and maps, parameter defaults,
// Secret manifests, here-documents and triple-quoted strings. Blocks nest. The
// number of lines stays.
func redactBlocks(s string) string {
	lines := strings.Split(s, "\n")
	secretAt := secretColumns(s)
	var open []openedBlock
	until := ""
	for i, line := range lines {
		if until != "" {
			var closed bool
			if lines[i], closed = textCloses(line, until); closed {
				until = ""
			}
			continue
		}
		open = slices.DeleteFunc(open, func(b openedBlock) bool { return !b.holds(line) })
		if n := len(open); n == 0 || !open[n-1].rule.text {
			if lines[i], until = textOpens(line, lines[i+1:]); until != "" {
				continue
			}
			// The patterns are slow, so only a line that could hold one is matched.
			if rule, indent := openBlock(line, secretAt, i); rule != nil {
				open = append(open, openedBlock{rule, indent})
				continue
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		for _, b := range open {
			for _, item := range b.rule.items {
				lines[i] = item(lines[i])
			}
		}
	}
	return strings.Join(lines, "\n")
}

// redactMarkup redacts the element text that XML and plist files give a secret.
func redactMarkup(s string) string {
	if !strings.Contains(s, "</") || !namesSecret(s) {
		return s
	}
	for _, re := range markupSecretRes {
		s = re.Get().ReplaceAllStringFunc(s, func(match string) string {
			m := re.Get().FindStringSubmatch(match)
			if !looksSecret(m[2]) {
				return match
			}
			return m[1] + redacted
		})
	}
	return s
}

// commandSecretRes match the secrets that command lines, server configs,
// connection strings and READMEs give with no name=value around them; group 1
// stays. A variable or placeholder stays too.
var commandSecretRes = []gatedRe{
	{[]string{"requirepass", "masterauth"}, textutil.Lazily(`(?m)((?:^[ \t]*|[ \t]--)(?:requirepass|masterauth)(?:[ \t]+|=)["']?)[^\s"'$<{][^\s"']*`)},
	{[]string{"dockerlogin"}, textutil.Lazily(`(docker[ \t]+login\b[^\n]*?[ \t](?:-p|--password)(?:[ \t]+|=)["']?)[^\s"'$<{-][^\s"']*`)},
	// --token value. A word without a digit is one of a sentence about the option.
	{[]string{"--"}, textutil.Lazily(`(?i)([ \t]--(?:[a-z0-9]+[-_])*(?:token|passw(?:or)?d|passphrase|secret|api[-_]?key|access[-_]?key)[ \t]+)(?:"[^"\n$]+"|'[^'\n$]+'|[^\s"'$<{-][^\s"']*[0-9][^\s"']{2,})`)},
	// curl -u user:password, also after a line continuation.
	{[]string{"curl"}, textutil.Lazily(`(curl\b(?:[^\n]|\\\r?\n)*?[ \t](?:-u|--user)(?:[ \t]+|=)["']?[^\s:"'$<{]+:)[^\s"'$<{][^\s"']*`)},
	{[]string{"sshpass"}, textutil.Lazily(`(\bsshpass[ \t]+-p[ \t]*["']?)[^\s"'$<{][^\s"']*`)},
	{[]string{"mysql", "mariadb"}, textutil.Lazily(`(\b(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump)\b[^\n]*?[ \t]-p["']?)[^\s"'$<{][^\s"']*`)},
	// SQL: IDENTIFIED BY, in capitals or after CREATE, ALTER or GRANT, as
	// prose says "identified by" too.
	{[]string{"identified"}, textutil.Lazily(`((?:\bIDENTIFIED(?:[ \t]+WITH[ \t]+\S+)?[ \t]+BY|(?i:\b(?:create|alter|grant)\b[^\n]*?\bidentified(?:[ \t]+with[ \t]+\S+)?[ \t]+by))[ \t]+)` +
		`(?:'[^'\n%$<{][^'\n]*'|"[^"\n%$<{][^"\n]*")`)},
	// user:password@tcp(host), as the Go MySQL driver writes it.
	{[]string{"@tcp(", "@udp(", "@unix("}, textutil.Lazily("([A-Za-z0-9_.-]+:)(?:[^\\s\"'`%$<{/]|/[^\\s\"'`/])[^\\s\"'`]*(@(?:tcp|udp|unix)\\()")},
	{[]string{"auth("}, textutil.Lazily("(?i)(\\b(?:set|http)?basic_?auth\\([^,\n]*,[ \t]*)(?:\"[^\"\n]+\"|'[^'\n]+')")},
	// - **Password**: value
	{[]string{"**"}, textutil.Lazily("(?im)^([ \t]*(?:[-*+][ \t]+)?\\*\\*[^*\n]*(?:" + secretWord + "|(?:api|access|secret)[ \t]key)[^*\n]*(?::\\*\\*|\\*\\*[ \t]*:)[ \t]*)" +
		"(?:`[^`\n]+`|\"[^\"\n]+\"|[^\\s\"'`*\\[<(]\\S*)([ \t]*(?:\\([^)\n]*\\))?[ \t\r]*$)")},
}

func redactCommands(s string) string {
	return keepingGroups(applicable(commandSecretRes, s))(s)
}
