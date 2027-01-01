package config

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// keyMover takes the credentials out of the entry of an MCP server. It knows what is
// harmless and moves all else, as keys have any shape and stand in any place: a value that
// did not have to go to .env does no harm there, and its name still says what it is.
type keyMover struct {
	*keyPatterns
	server string
	isKey  func(string) bool
	moved  []movedKey
	why    string // the entry cannot be taken over

	names   map[string]Secret // the variables that the entry sets, which an argument may name
	after   string            // the flag or name that the next word belongs to
	program bool              // the next word without a flag is the program that a runner starts
	beside  bool              // and it is a package that is installed beside that
	python  bool              // the program is Python, whose -m names another
}

// maxMovedKeys is how many values of one server may go to .env: with more of them nobody
// could tell what it does.
const maxMovedKeys = 24

// keyPatterns are made once they are needed: few starts of kode import anything.
type keyPatterns struct {
	plainFlag, plainName, plainSwitch, plainPackage, plainImage, plainFile, plainPath, plainHost, plainProgram, plainSource, commitHash, plainMedia, plainOwn, nixHash,
	plainCommand, webAddress, keyScheme, nameWord, letterRun, blanks, shellJoin, shellFlag, headerFlag, envName, pythonName, attached, hostKey, blankRef *regexp.Regexp
}

var patterns = sync.OnceValue(func() *keyPatterns {
	return &keyPatterns{
		plainFlag:   regexp.MustCompile(`^--?[A-Za-z][A-Za-z0-9]{0,19}(-[A-Za-z0-9]{1,15}){0,5}$`),
		plainName:   regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`),
		plainSwitch: regexp.MustCompile(`^([0-9]{1,5}|true|false|yes|no|on|off|none|null)$`),
		// A package, an image, a file or a place on the disk is shown: it says what runs.
		plainPackage: regexp.MustCompile(`^@[a-z0-9][a-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*(@[A-Za-z0-9.^~*-]{1,24})?$`),
		plainImage:   regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]{1,5})?(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9._-]{1,40})?(@sha256:[0-9a-f]{64})?$`),
		plainFile:    regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,60}\.(js|mjs|cjs|ts|py|rb|sh|jar|exe|json|ya?ml|toml|db|sqlite|txt|md)$`),
		plainPath:    regexp.MustCompile(`^((~|\.{1,2})?/|[A-Za-z]:\\)[^:@?&=;,"'\s]*$`),
		plainHost:    regexp.MustCompile(`^([A-Za-z0-9-]+\.)*[A-Za-z0-9-]+(:[0-9]{1,5})?$|^\[[0-9a-f:]+\](:[0-9]{1,5})?$`),
		// plainProgram is the name of a package or image that a runner gets without more around it.
		plainProgram: regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(\[[a-z0-9,-]{1,40}\])?([@:][A-Za-z0-9.^~*-]{1,24}|==[0-9][A-Za-z0-9.*-]{0,24})?$`),
		// plainSource is where a package comes from when that is a public repository.
		plainSource: regexp.MustCompile(`^((git\+)?https://(github\.com|gitlab\.com|bitbucket\.org|codeberg\.org)|github:|gitlab:|bitbucket:)(/?[A-Za-z0-9][A-Za-z0-9._-]*){2,4}([@#][A-Za-z0-9._/-]{1,40})?$`),
		commitHash:  regexp.MustCompile(`[@#][0-9a-f]{40}$`),
		plainMedia:  regexp.MustCompile(`^(application|text|image)/[a-z.+*-]+$`),
		// plainOwn names the part of a program that is the server, as in "codex mcp-server".
		plainOwn: regexp.MustCompile(`^[a-z-]*mcp[a-z-]*$`),
		// nixHash begins every program that Nix has installed, and is no secret.
		nixHash: regexp.MustCompile(`^/nix/store/[a-z0-9]{32}-`),
		// plainCommand is what a command may be: any place, and a name.
		plainCommand: regexp.MustCompile(`^[^=@?&;,"'\s]+$`),

		webAddress: regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`),
		keyScheme:  regexp.MustCompile(`(?i)^(Bearer|Basic|Token|Digest|ApiKey)$`),
		nameWord:   regexp.MustCompile(`[A-Z]?[a-z0-9]+|[A-Z0-9]+`),
		letterRun:  regexp.MustCompile(`[A-Za-z0-9]{16,}`),
		blanks:     regexp.MustCompile(`\s+`),
		shellJoin:  regexp.MustCompile(`(&&|\|\|?|;|&)$`), // another command comes behind it
		shellFlag:  regexp.MustCompile(`^(-[a-z]*c|/[ckCK]|--(stdio|cmd|command|exec))$`),
		headerFlag: regexp.MustCompile(`(?i)^(-H|--?[a-z-]*headers?)$`),
		envName:    regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`),
		pythonName: regexp.MustCompile(`^(python|pypy)[0-9.]*$`),
		// attached is a short flag with its value behind it, as in -psecret.
		attached: regexp.MustCompile(`^-([pkua].+|[A-Za-z].*[0-9].*)$`),
		hostKey:  regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-|^[a-z]*[0-9]+[a-z]+[0-9]+[a-z0-9]*$`),
		blankRef: regexp.MustCompile(`\$\{[^}]*\s[^}]*\}`),
	}
})

// plainWords are values and sub-commands that are no key.
var plainWords = strings.Fields("run exec start serve server servers stdio mcp sse http https stream streamable-http message messages rpc api v1 v2 v3 dlx x tool dev development production prod local main latest debug info warn warning error trace bridge host all auto ro rw read-only readonly bind volume tmpfs")

// secretWords in the name of a flag, a variable or a parameter say that its value is one.
var secretWords = strings.Fields("key keys apikey token tokens secret secrets password passwd passphrase pass pwd pin auth authorization bearer cookie session credential credentials cred creds login user username account sig pw passcode signature code otp jwt pat dsn k p u")

// shortFlags are long ones with a single dash, which k.attached would take for a short one.
var shortFlags = strings.Fields("-port -path -project -profile -proxy -prefix -print -public -private -user -username -url -uri -upstream -update -key -kubeconfig -keyfile -password -address -addr -api -all -allow -app -args")

// runners start the program that their arguments name, and the flags of theirs that take no
// value, or one that is harmless to read as the program.
var runners = strings.Fields("npx bunx pnpx uvx pipx uv pnpm yarn bun npm docker podman nerdctl deno env")

var runnerSwitches = strings.Fields("-y --yes -q --quiet --silent --no-install --prefer-offline --offline -i -t -it -ti --interactive --tty --rm --init -d --detach --from --with -p --package -m -- -A -N -R -W")

// besideFlags name a package, and the program comes after it.
var besideFlags = strings.Fields("--from --with -p --package")

// longRun reports whether text has a run of letters that no word of a language is: with
// digits among them, or so long that it changes between small and capital ones.
func longRun(text string) bool {
	return slices.ContainsFunc(patterns().letterRun.FindAllString(text, -1), func(run string) bool {
		digits := strings.ContainsAny(run, "0123456789") && strings.ContainsFunc(run, unicode.IsLetter)
		return digits || len(run) >= 24 && strings.ToLower(run) != run && strings.ToUpper(run) != run
	})
}

// take returns entry with a variable in the place of each value that may be a credential,
// or sets why.
func (k *keyMover) take(entry MCPServerConfig) MCPServerConfig {
	if command := strings.TrimSpace(entry.Command); command != "" && !k.onDisk(command) && (k.isKey(command) || !k.plainCommand.MatchString(command) || longRun(k.nixHash.ReplaceAllString(command, ""))) {
		k.why = "its command is more than the name of a program, and may hold a credential"
		return entry
	}
	_ = entry.mapTexts(func(text string, _ bool) string {
		if k.blankRef.MatchString(text) {
			k.why = "one of its variables has a default with k.blanks in it"
		}
		if strings.Contains(text, "${"+movedKeyPrefix) {
			k.why = "it refers to a variable with a name that kode gives to its own"
		}
		return text
	})
	if k.why != "" {
		return entry
	}
	entry.Args, k.names = slices.Clone(entry.Args), entry.SetEnv
	k.starts(entry.Command)
	for i, arg := range entry.Args {
		entry.Args[i] = k.arg(arg)
	}
	k.after, k.program = "", false
	if entry.URL != "" {
		if entry.URL = k.address(entry.URL); k.after != "" {
			k.why = "its address has a name and a password in it, which kode does not send"
		}
	}
	entry.SetEnv, entry.Headers = k.values(entry.SetEnv), k.values(entry.Headers)
	if len(k.moved) > maxMovedKeys {
		k.why = "it has too many values that may be credentials"
	}
	return entry
}

// starts notes the program that comes now, and whether it starts another one.
func (k *keyMover) starts(command string) {
	name := programName(command)
	k.program, k.python = slices.Contains(runners, name), k.pythonName.MatchString(name)
}

// onDisk reports whether text is the whole path of something that is there, which is no key even
// when it has k.blanks.
func (k *keyMover) onDisk(text string) bool {
	if !filepath.IsAbs(text) || k.isKey(text) {
		return false
	}
	_, err := os.Stat(text)
	return err == nil
}

func programName(command string) string {
	name := path.Base(strings.ReplaceAll(strings.TrimSpace(command), `\`, "/"))
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(name), ".exe"), ".cmd")
}

// secretName reports whether the value of what is called name is a credential.
func (k *keyMover) secretName(name string) bool {
	return !strings.HasPrefix(name, "--no-") && (looksLikeSecretEnv(strings.ReplaceAll(strings.TrimLeft(name, "-"), "-", "_"), "") ||
		slices.ContainsFunc(k.nameWord.FindAllString(name, -1), func(word string) bool { return slices.Contains(secretWords, strings.ToLower(word)) }))
}

// shape reports whether text is of one of the harmless shapes and holds no credential.
func (k *keyMover) shape(text string, shapes ...*regexp.Regexp) bool {
	return !k.isKey(text) && slices.ContainsFunc(shapes, func(shape *regexp.Regexp) bool {
		if !shape.MatchString(text) {
			return false
		}
		switch shape { // the digest of an image and the commit of a repository are long runs, and public
		case k.plainImage:
			text, _, _ = strings.Cut(text, "@sha256:")
		case k.plainSource:
			text = k.commitHash.ReplaceAllString(text, "")
		}
		return !longRun(text)
	})
}

// harmless reports whether text, a whole value, can be shown and stay in config.yaml.
func (k *keyMover) harmless(text string) bool {
	if slices.Contains(plainWords, strings.ToLower(text)) || k.shape(text, k.plainSwitch, k.plainPackage, k.plainFile, k.plainPath, k.plainMedia, k.plainOwn) || k.onDisk(text) {
		return true
	}
	if k.program && k.shape(text, k.plainImage) { // elsewhere it may be a name and a password
		return true
	}
	from, to, mount := strings.Cut(text, ":") // of a folder in a container
	to, _, _ = strings.Cut(to, ":")
	return mount && k.shape(from, k.plainPath) && k.shape(to, k.plainPath) && strings.Count(text, ":") < 3 && !strings.HasPrefix(to, "//")
}

// move puts a variable in the place of value.
func (k *keyMover) move(hint, value string) string {
	if dotEnvValue(formatDotEnvValue(value)) != value || strings.TrimSpace(value) != value || strings.ContainsFunc(value, unicode.IsControl) {
		k.why = "one of its values holds quotes or line breaks, which ~/.kode/.env cannot keep"
		return ""
	}
	name := notOfSlug.ReplaceAllString(k.server+"_"+strings.Trim(hint, "-: "), "_")
	name = movedKeyPrefix + strings.Trim(strings.ReplaceAll(strings.ToUpper(name), "-", "_"), "_")
	name = freeName(name, func(name string) bool {
		return slices.ContainsFunc(k.moved, func(m movedKey) bool { return m.variable == name })
	})
	k.moved = append(k.moved, movedKey{variable: name, value: NewSecret(value)})
	return "${" + name + "}"
}

// freeName is name, or that with a number when it is taken.
func freeName(name string, taken func(name string) bool) string {
	free := name
	for n := 2; taken(free); n++ {
		free = fmt.Sprintf("%s_%d", name, n)
	}
	return free
}

// arg is one argument. One with k.blanks, such as the script of a shell or a header, is taken
// word by word, so that the program in it still shows.
func (k *keyMover) arg(arg string) string {
	if !k.blanks.MatchString(arg) || k.secretName(k.after) && k.after != "" || k.onDisk(arg) {
		return k.word(arg)
	}
	script := k.shellFlag.MatchString(k.after)
	command := script // the next word is one
	if script {
		k.after = ""
	}
	var out strings.Builder
	at := 0
	gaps := k.blanks.FindAllStringIndex(arg, -1)
	if script {
		gaps = slices.DeleteFunc(gaps, func(gap []int) bool { return inQuotes(arg[:gap[0]]) })
	}
	for _, gap := range append(gaps, []int{len(arg), len(arg)}) {
		word, end := arg[at:gap[0]], ""
		if script {
			if joined := k.shellJoin.FindString(word); joined != "" {
				word, end = strings.TrimSuffix(word, joined), joined
			}
		}
		if command && word != "" && k.shape(word, k.plainCommand) && !strings.HasPrefix(word, "-") {
			k.starts(word)
			command = false
			out.WriteString(word)
		} else {
			out.WriteString(k.word(word))
		}
		between := arg[gap[0]:gap[1]]
		if script && (end != "" || strings.Contains(between, "\n")) {
			command, k.after = true, ""
		}
		out.WriteString(end + between)
		at = gap[1]
	}
	k.after = ""
	return out.String()
}

// inQuotes reports whether script ends within a quoted part, behind a backslash, or in a command
// whose output is a part of the word.
func inQuotes(script string) bool {
	var open, last rune
	escaped, commands := false, 0
	for _, c := range script {
		switch {
		case escaped:
			escaped = false
		case c == '\\' && open != '\'':
			escaped = true
		case open == 0 && (c == '"' || c == '\''):
			open = c
		case c == open:
			open = 0
		case open != '\'' && c == '(' && last == '$':
			commands++
		case open != '\'' && c == ')' && commands > 0:
			commands--
		}
		last = c
	}
	return open != 0 || escaped || commands > 0
}

// quoted has do change what stands between the quotes around text, if it has any.
func quoted(text string, do func(string) string) string {
	core := strings.Trim(text, `"'`)
	if core == "" {
		return do(text)
	}
	at := strings.Index(text, core)
	return text[:at] + do(core) + text[at+len(core):]
}

// mount is the value of --mount, such as type=bind,src=/data,dst=/data.
func (k *keyMover) mount(text string) string {
	parts := strings.Split(text, ",")
	for i, part := range parts {
		if name, value, pair := strings.Cut(part, "="); pair && k.shape(name, k.plainName) {
			parts[i] = name + "=" + k.value(name, value)
		} else {
			parts[i] = k.value("", part)
		}
	}
	return strings.Join(parts, ",")
}

// header is one that has no blank behind its name.
func (k *keyMover) header(text string) (out string, ok bool) {
	name, value, pair := strings.Cut(text, ":")
	if !pair || value == "" || strings.HasPrefix(value, "//") || !k.shape(name, k.plainName) {
		return "", false
	}
	if mcpVariable.MatchString(value) {
		return name + ":" + k.withVariables(value), true
	}
	return name + ":" + k.move(name, value), true
}

// word is one word of the arguments.
func (k *keyMover) word(word string) string {
	switch core := strings.Trim(word, `"'`); {
	case word == "":
		return word
	case core != word && core != "":
		return quoted(word, k.word)
	case k.blanks.MatchString(word) && !k.secretName(k.after) && !strings.Contains(word, "=") && !k.onDisk(word): // it stood in quotes
		return k.arg(word)
	}
	after := k.after
	if out, known := k.behind(after, word); known {
		return out
	}
	if out, known := k.flag(word); known {
		return out
	}
	if k.program && after == "" && !slices.Contains(plainWords, word) && k.shape(word, k.plainProgram, k.plainPackage, k.plainImage, k.plainPath, k.plainSource) {
		beside := k.beside
		k.starts(word) // as in "env A=b npx thing"
		k.program, k.beside = k.program || beside, false
		return word
	}
	k.after = ""
	return k.value(after, word)
}

// behind is a word behind a flag, after, that says what it is.
func (k *keyMover) behind(after, word string) (out string, known bool) {
	switch {
	case after == "":
		return "", false
	case after == "--mount":
		k.after = ""
		return k.mount(word), true
	case after == "-m" && k.python && k.shape(word, k.plainProgram):
		k.after, k.python = "", false
		return word, true
	case k.headerFlag.MatchString(after) && k.shape(strings.TrimSuffix(word, ":"), k.plainName) && strings.HasSuffix(word, ":"):
		k.after = word // its value comes behind a blank
		return word, true
	case k.headerFlag.MatchString(after):
		if out, known = k.header(word); known {
			k.after = ""
		}
		return out, known
	case !k.secretName(after):
		return "", false
	case k.keyScheme.MatchString(word):
		return word, true
	}
	k.after = "" // also for a word that looks like a flag
	return k.value(after, word), true
}

// flag is a word that is a flag, or a name with its value.
func (k *keyMover) flag(word string) (out string, known bool) {
	name, value, pair := strings.Cut(word, "=")
	switch {
	case k.attached.MatchString(word) && !slices.Contains(runnerSwitches, word) && !slices.Contains(shortFlags, name):
		k.after = ""
		return word[:2] + k.move(word[:2], word[2:]), true
	case k.shape(word, k.plainFlag):
		if k.after = word; k.program && slices.Contains(runnerSwitches, word) {
			k.after, k.beside = "", slices.Contains(besideFlags, word)
		}
		return word, true
	case !pair || !k.shape(name, k.plainFlag, k.plainName) || k.program && !k.secretName(name) && k.shape(word, k.plainProgram):
		return "", false
	}
	k.after = ""
	nested, rest, more := strings.Cut(value, "=")
	switch {
	case k.secretName(name):
	case name == "--mount":
		return name + "=" + k.mount(value), true
	case more && strings.Trim(rest, "=") != "" && k.shape(nested, k.envName): // --env=NAME=value
		return name + "=" + k.word(value), true
	case k.headerFlag.MatchString(name): // --header=Name: value
		k.after = name
		return name + "=" + k.word(value), true
	case k.program && slices.Contains(besideFlags, name) && k.shape(value, k.plainProgram, k.plainPackage, k.plainSource):
		return word, true
	}
	return name + "=" + quoted(value, func(value string) string { return k.value(name, value) }), true
}

// value is what stands under name, "" for none.
func (k *keyMover) value(name, value string) string {
	_, named := k.names[value]
	switch {
	case value == "" || named || !k.secretName(name) && k.harmless(value):
		return value
	case k.webAddress.MatchString(value):
		if address := k.address(value); k.after == "" {
			return address
		}
		k.after = ""
	case mcpVariable.MatchString(value):
		return k.withVariables(value)
	}
	if name == "" {
		name = "ARG"
	}
	return k.move(name, value)
}

// withVariables is a text that refers to variables of the user, as it was. What else is in
// it may be half of a credential, and so may a default.
func (k *keyMover) withVariables(text string) string {
	odd := slices.ContainsFunc(mcpVariable.FindAllStringSubmatch(text, -1), func(ref []string) bool {
		return ref[3] != "" && !k.harmless(ref[3]) && (!strings.Contains(ref[3], ".") || !k.shape(ref[3], k.plainHost))
	})
	if !odd && k.placeWithVariables(text) {
		return text
	}
	if rest := strings.Trim(mcpVariable.ReplaceAllString(text, ""), ":/@.,_- "); odd || rest != "" && !slices.Contains(plainWords, rest) {
		k.why = "it has a variable and what may be a credential in one value"
	}
	return text
}

// placeWithVariables reports whether text is a place on the disk, or a folder for a container, once
// each of its variables, which are whole steps of it, stands for a folder.
func (k *keyMover) placeWithVariables(text string) bool {
	for step := range strings.FieldsFuncSeq(text, func(c rune) bool { return c == '/' || c == ':' }) {
		if at := mcpVariable.FindString(step); at != "" && at != step || at == "" && strings.Contains(step, "$") {
			return false
		}
	}
	return strings.Contains(text, "/") && k.harmless(mcpVariable.ReplaceAllString(text, "/v"))
}

// address takes the credentials out of a web address, which many services have in its path
// or its parameters. With a name or a password in front of the host it gives up, which after
// says, as only all of it can be moved then.
func (k *keyMover) address(address string) string {
	scheme := k.webAddress.FindString(address)
	rest := address[len(scheme):]
	if scheme == "" || strings.Contains(mcpVariable.ReplaceAllString(rest, ""), "@") {
		k.after = "@"
		return address
	}
	part := func(text string, plain bool) string {
		switch {
		case text == "" || plain:
			return text
		case mcpVariable.MatchString(text):
			return k.withVariables(text)
		}
		return k.move("URL", text)
	}
	// A variable may have a slash in its default.
	var hidden []string
	rest = mcpVariable.ReplaceAllStringFunc(rest, func(ref string) string {
		hidden = append(hidden, ref)
		return "\x00"
	})
	back := func(text string) string {
		for strings.Contains(text, "\x00") {
			text, hidden = strings.Replace(text, "\x00", hidden[0], 1), hidden[1:]
		}
		return text
	}
	rest, fragment, hasFragment := strings.Cut(rest, "#")
	rest, query, hasQuery := strings.Cut(rest, "?")
	steps := strings.Split(rest, "/")
	for i, step := range steps {
		step = back(step)
		if i > 0 {
			steps[i] = part(step, slices.Contains(plainWords, strings.ToLower(step)))
			continue
		}
		if labels := strings.Split(step, "."); !mcpVariable.MatchString(step) && k.plainHost.MatchString(step) {
			for j, label := range labels {
				labels[j] = part(label, !longRun(label) && !k.isKey(label) && (len(label) < 12 || !k.hostKey.MatchString(label)))
			}
			steps[i] = strings.Join(labels, ".")
			continue
		}
		steps[i] = part(step, false)
	}
	out := scheme + strings.Join(steps, "/")
	if hasQuery {
		params := strings.Split(query, "&")
		for i, param := range params {
			param = back(param)
			name, value, pair := strings.Cut(param, "=")
			if !pair || !k.shape(name, k.plainName) {
				params[i] = part(param, false)
				continue
			}
			params[i] = name + "=" + part(value, !k.secretName(name) && (k.plainSwitch.MatchString(value) || slices.Contains(plainWords, value)))
		}
		out += "?" + strings.Join(params, "&")
	}
	if hasFragment {
		out += "#" + part(back(fragment), false)
	}
	return out
}

// values are those of env or headers. One that is not harmless as a whole goes to .env as a
// whole, but for the word in front of a key in a header.
func (k *keyMover) values(values map[string]Secret) map[string]Secret {
	out := maps.Clone(values)
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !k.shape(name, k.plainName) {
			k.why = "the name of one of its values looks like a credential"
			return nil
		}
		value := values[name].Value()
		try := &keyMover{keyPatterns: k.keyPatterns, server: k.server, isKey: k.isKey}
		if same := try.arg(value); !k.secretName(name) && same == value && try.why == "" && len(try.moved) == 0 {
			continue
		}
		scheme, key, found := strings.Cut(value, " ")
		switch {
		case value == "":
		case mcpVariable.MatchString(value):
			if found && k.keyScheme.MatchString(scheme) {
				k.withVariables(key)
				continue
			}
			k.withVariables(value)
		case found && k.keyScheme.MatchString(scheme):
			out[name] = NewSecret(scheme + " " + k.move(name, key))
		default:
			out[name] = NewSecret(k.move(name, value))
		}
	}
	return out
}
