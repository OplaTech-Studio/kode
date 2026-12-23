package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The linter config is compared as a whole: every setting is one string, so no
// key, known or not, changes unseen. Only the changes that can do nothing but
// tighten pass without an allow entry. An entry holds the setting itself, so
// it is no licence for the next change to it.

// lintLeaves is a linter config flattened to one string per setting:
// "path=value" for a scalar, "path[]=value" for a list element.
type lintLeaves map[string]bool

func readLintLeaves(raw []byte) (lintLeaves, error) {
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	leaves := lintLeaves{}
	return leaves, leaves.add("", cfg)
}

func jsonText(v any) string {
	raw, err := json.Marshal(v) // sorts map keys
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// add records the settings under one path. An empty map or list is a setting
// too: it can take the place of a default. golangci-lint ignores the case of a
// key and splits it on its dots, so a key that is not written the way it is
// read is an error, not a second setting.
func (l lintLeaves) add(path string, v any) error {
	switch v := v.(type) {
	case map[string]any:
		if len(v) == 0 {
			l[path+"={}"] = true
		}
		for k, child := range v {
			if k != strings.ToLower(k) || strings.Contains(k, ".") {
				return fmt.Errorf("key %q under %q: golangci-lint ignores case and splits on dots, "+
					"so write it lower-case and nested", k, path)
			}
			if err := l.add(strings.TrimPrefix(path+"."+k, "."), child); err != nil {
				return err
			}
		}
	case []any:
		if len(v) == 0 {
			l[path+"=[]"] = true
		}
		for _, e := range v {
			l[path+"[]="+jsonText(e)] = true
		}
	default:
		l[path+"="+jsonText(v)] = true
	}
	return nil
}

var (
	// Adding to these lists can only report more.
	lintTightensWhenAdded = regexp.MustCompile(`^(linters\.enable|formatters\.enable|` +
		`linters\.settings\.forbidigo\.forbid|linters\.settings\.depguard\.rules\.[^.]+\.deny)\[\]=`)
	// Removing from these lists, down to empty, can only report more.
	lintTightensWhenRemoved = regexp.MustCompile(`^(linters\.disable|(linters|formatters)\.exclusions\.(paths|presets|rules))(\[\]=|=\[\]$)`)
)

const (
	lintDepguardRules  = "linters.settings.depguard.rules."
	lintExclusionRules = "linters.exclusions.rules[]="
)

// newImportRule reports a setting of a depguard rule the base does not have:
// every rule is applied on its own, so a new one only denies more.
func newImportRule(leaf string, base lintLeaves) bool {
	rest, ok := strings.CutPrefix(leaf, lintDepguardRules)
	name, _, found := strings.Cut(rest, ".")
	if !ok || !found {
		return false
	}
	for b := range base {
		if strings.HasPrefix(b, lintDepguardRules+name+".") {
			return false
		}
	}
	return true
}

func exclusionRule(leaf string) (map[string]any, bool) {
	raw, ok := strings.CutPrefix(leaf, lintExclusionRules)
	if !ok {
		return nil, false
	}
	var rule map[string]any
	return rule, json.Unmarshal([]byte(raw), &rule) == nil
}

// narrows reports whether head keeps every condition of base and so matches no
// more: golangci-lint ANDs the conditions, and a rule without linters covers
// all of them.
func narrows(head, base map[string]any) bool {
	for k := range head {
		if !slices.Contains([]string{"path", "path-except", "text", "source", "linters"}, k) {
			return false
		}
	}
	for k, want := range base {
		got, ok := head[k]
		if !ok {
			return false
		}
		if k != "linters" {
			if !reflect.DeepEqual(got, want) {
				return false
			}
			continue
		}
		few, ok := got.([]any)
		many, _ := want.([]any)
		if !ok || len(few) == 0 || slices.ContainsFunc(few, func(l any) bool { return !slices.Contains(many, l) }) {
			return false
		}
	}
	return true
}

func narrowsBaseRule(leaf string, base lintLeaves) bool {
	head, ok := exclusionRule(leaf)
	if !ok {
		return false
	}
	for b := range base {
		if rule, ok := exclusionRule(b); ok && narrows(head, rule) {
			return true
		}
	}
	return false
}

// stillMade reports whether the change an allow entry names is in head.
func stillMade(key string, head lintLeaves) bool {
	sign, leaf, _ := strings.Cut(key, " ")
	switch sign {
	case "+":
		return head[leaf]
	case "-":
		return !head[leaf]
	}
	return false
}

// addingTightens reports whether a setting base does not have can only make
// the linters report more.
func addingTightens(leaf string, base lintLeaves) bool {
	emptied := lintTightensWhenRemoved.MatchString(leaf) && strings.HasSuffix(leaf, "=[]")
	return lintTightensWhenAdded.MatchString(leaf) || emptied || newImportRule(leaf, base) || narrowsBaseRule(leaf, base)
}

// judgeLintRatchet returns every change from base to head that could loosen
// the linters and has no allow entry, and every allow entry for a change that
// is not there.
func judgeLintRatchet(base, head lintLeaves, allow []qualityEntry) []string {
	allowed := map[string]bool{}
	var out []string
	for _, e := range allow {
		if e.Rule != ruleLintConfig {
			continue
		}
		allowed[e.Key] = true
		if !stillMade(e.Key, head) {
			out = append(out, fmt.Sprintf("[%s] the allow entry %s matches nothing: remove it", ruleLintConfig, jsonText(e.Key)))
		}
	}
	report := func(key string) {
		if !allowed[key] {
			out = append(out, fmt.Sprintf("[%s] %s may loosen %s: undo it, or add an allow entry with this rule and the key %s",
				ruleLintConfig, key, golangciConfigPath, jsonText(key)))
		}
	}
	for leaf := range head {
		if !base[leaf] && !addingTightens(leaf, base) {
			report("+ " + leaf)
		}
	}
	for leaf := range base {
		if !head[leaf] && !lintTightensWhenRemoved.MatchString(leaf) {
			report("- " + leaf)
		}
	}
	slices.Sort(out)
	return out
}

// lintChange is what the ratchet says about one change of the linter config.
func lintChange(t *testing.T, base, head string, allow []qualityEntry) string {
	t.Helper()
	read := func(raw string) lintLeaves {
		leaves, err := readLintLeaves([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return leaves
	}
	return strings.Join(judgeLintRatchet(read(base), read(head), allow), "\n")
}

const lintFixture = `version: "2"
linters:
  enable:
    - noctx
    - unparam
  disable:
    - lll
  settings:
    forbidigo:
      forbid:
        - pattern: '^os\.Getenv$'
          msg: "only internal/config may read environment variables"
    depguard:
      rules:
        pure:
          files:
            - "**/x/*.go"
          deny:
            - pkg: a
              desc: b
  exclusions:
    warn-unused: true
    paths:
      - generated
    rules:
      - path: ^cmd/
        linters:
          - forbidigo
formatters:
  enable:
    - gofmt
`

func TestRatchetRejectsLooserLinterConfig(t *testing.T) {
	t.Parallel()

	allow := func(rule, key string) []qualityEntry {
		return []qualityEntry{{rule, key, 0, "accepted", "2027-01-01"}}
	}
	const testsOff = `+ run.tests=false`
	for _, tc := range []struct {
		name     string
		old, new string // the edit made to the base config
		allow    []qualityEntry
		want     string // "" when the change needs no entry
	}{
		{"findings stop failing the run", "linters:\n", "run:\n  issues-exit-code: 0\nlinters:\n", nil, "+ run.issues-exit-code=0"},
		{"default linters switched off", "  enable:\n    - noctx", "  default: none\n  enable:\n    - noctx", nil, `+ linters.default="none"`},
		{"linter removed", "    - noctx\n", "", nil, `- linters.enable[]="noctx"`},
		{"default linter disabled", "    - lll\n", "    - lll\n    - errcheck\n", nil, `+ linters.disable[]="errcheck"`},
		{"forbidden pattern removed", "        - pattern: '^os\\.Getenv$'\n          msg: \"only internal/config may read environment variables\"\n",
			"        - pattern: '^os\\.LookupEnv$'\n", nil, `- linters.settings.forbidigo.forbid[]=`},
		{"forbidden message reworded", "may read environment variables", "should read the environment", nil, `- linters.settings.forbidigo.forbid[]=`},
		{"only new findings reported", "linters:\n", "issues:\n  new-from-rev: HEAD\nlinters:\n", nil, `+ issues.new-from-rev="HEAD"`},
		{"formatter exclusion", "    - gofmt\n", "    - gofmt\n  exclusions:\n    paths:\n      - internal/x\n", nil, "+ formatters.exclusions.paths[]="},
		{"tests left out", "linters:\n", "run:\n  tests: false\nlinters:\n", nil, testsOff},
		{"laxer generated-file detection", "    warn-unused: true\n", "    warn-unused: true\n    generated: lax\n", nil, `+ linters.exclusions.generated="lax"`},
		{"file left out of an import rule", "            - \"**/x/*.go\"\n", "            - \"**/x/*.go\"\n            - \"!**/x/y.go\"\n", nil,
			`+ linters.settings.depguard.rules.pure.files[]=`},
		{"path excluded", "      - generated\n", "      - generated\n      - internal/ui\n", nil, "+ linters.exclusions.paths[]="},
		{"exclusion rule added", "      - path: ^cmd/\n", "      - text: unused\n        linters: [unparam]\n      - path: ^cmd/\n", nil, "+ linters.exclusions.rules[]="},
		{"exclusion widened to more linters", "          - forbidigo\n", "          - forbidigo\n          - unparam\n", nil, "+ linters.exclusions.rules[]="},
		{"exclusion that drops a condition", "      - path: ^cmd/\n", "      - text: unused\n", nil, "+ linters.exclusions.rules[]="},
		{"entry for another setting", "linters:\n", "run:\n  tests: false\nlinters:\n", allow(ruleLintConfig, "+ run.tests=true"), testsOff},
		{"entry of another rule", "linters:\n", "run:\n  tests: false\nlinters:\n", allow(ruleClone, testsOff), testsOff},
		{"entry for the setting", "linters:\n", "run:\n  tests: false\nlinters:\n", allow(ruleLintConfig, testsOff), ""},
		{"entry that matches nothing", "", "", allow(ruleLintConfig, testsOff), "matches nothing"},
		{"linter enabled", "    - noctx\n", "    - noctx\n    - bodyclose\n", nil, ""},
		{"formatter enabled", "    - gofmt\n", "    - gofmt\n    - goimports\n", nil, ""},
		{"forbidden pattern added", "      forbid:\n", "      forbid:\n        - pattern: '^os\\.Setenv$'\n", nil, ""},
		{"import denied", "          deny:\n", "          deny:\n            - pkg: c\n", nil, ""},
		{"import rule added", "      rules:\n        pure:", "      rules:\n        strict:\n          list-mode: strict\n          allow: [$gostd]\n        pure:", nil, ""},
		{"exclusion narrowed", "      - path: ^cmd/\n", "      - path: ^cmd/\n        text: only\n", nil, ""},
		{"exclusion removed", "    paths:\n      - generated\n", "    paths: []\n", nil, ""},
		{"linter no longer disabled", "  disable:\n    - lll\n", "", nil, ""},
		{"reordered and re-indented", "    - noctx\n    - unparam\n", "      - unparam\n      - noctx\n", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !strings.Contains(lintFixture, tc.old) {
				t.Fatalf("the fixture has no %q", tc.old)
			}
			got := lintChange(t, lintFixture, strings.Replace(lintFixture, tc.old, tc.new, 1), tc.allow)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("judged %q, want %q", got, tc.want)
			}
		})
	}
}

// golangci-lint splits a key on its dots and ignores its case, so such a key
// takes the place of a setting that the ratchet goes on reading as unchanged.
func TestRatchetRejectsKeysTheLinterReadsDifferently(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string][2]string{
		"dotted key at the top": {"formatters:\n", "\"linters.enable\": [noctx]\nformatters:\n"},
		"dotted key inside":     {"  disable:\n", "  \"settings.unparam\": {check-exported: false}\n  disable:\n"},
		"rule name in capitals": {"      rules:\n", "      rules:\n        Pure: {files: [\"**/y/*.go\"]}\n"},
		"section in capitals":   {"linters:\n  enable:", "Linters:\n  Enable: []\nlinters:\n  enable:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !strings.Contains(lintFixture, edit[0]) {
				t.Fatalf("the fixture has no %q", edit[0])
			}
			if _, err := readLintLeaves([]byte(strings.Replace(lintFixture, edit[0], edit[1], 1))); err == nil {
				t.Error("read without complaint")
			}
		})
	}
}
