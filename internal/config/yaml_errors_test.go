package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Whoever breaks the configuration reads the line, the setting and what belongs there, and
// no word of the program that reads it.
func TestABrokenConfigurationIsExplained(t *testing.T) {
	t.Parallel()
	const provider = "providers: {a: {base_url: \"http://127.0.0.1:1/v1\", api_key_env: K}}\n"
	for name, tc := range map[string]struct{ text, want string }{
		"a setting with another name":  {"providers:\n  a:\n    api_key: x\n", `line 3: there is no setting "api_key" in providers.a; did you mean api_key_env?`},
		"a provider without a model":   {provider + "models: {main: {provider: a}}\n", `models.main.model is required: the name of the model, as provider "a" calls it`},
		"a slip of the finger":         {"memori: {}\n", `line 1: there is no setting "memori"; did you mean memory?`},
		"a setting that nothing has":   {provider + "ui: {colour: blue}\n", `line 2: there is no setting "colour" in ui; there are tui, `},
		"the wrong kind of value":      {provider + "models: {main: {provider: a, model: m, context_window: lots}}\n", `line 2: models.main.context_window is "lots", and should be a whole number`},
		"a long wrong value":           {provider + "models:\n  main:\n    context_window: as much as there is\n", `line 4: models.main.context_window is "as much as there is", and should be a whole number`},
		"a time that is none":          {"agents: {idle_exit: soon}\n", `line 1: agents.idle_exit is "soon", and should be a time such as 30s, 10m or 2h`},
		"a time without its unit":      {"agents:\n  idle_exit: 30\n", `line 2: agents.idle_exit is "30", and should be a time such as 30s, 10m or 2h`},
		"a hook without its group":     {"hooks: {post_edit: yes please}\n", `line 1: hooks.post_edit is "yes please", and should be a list`},
		"a hook with another name":     {"hooks:\n  post_edt: []\n", `line 2: there is no setting "post_edt" in hooks; did you mean post_edit?`},
		"a list for a group":           {"providers: [a, b]\n", `line 1: providers is a list, and should be a group of settings, each as "name: value"`},
		"no settings at all":           {"just text\n", `line 1: the file is "just text", and should be a group`},
		"an event that hooks lack":     {"hooks:\n  PreTool: []\n", `line 2: there is no setting "PreTool" in hooks; did you mean PreToolUse?`},
		"a hook of Claude Code":        {"ui: {}\nhooks:\n  PreToolUse:\n    - matcher: Bash\n      hooks: [{type: command, command: x}]\n", `line 5: there is no setting "hooks" in hooks.PreToolUse.1; there are name, matcher, command, timeout`},
		"a hook that is a command":     {"hooks:\n  Stop:\n    - command: make test\n", `line 3: hooks.Stop.1.command is "make test", and should be a list, as in [one, two]`},
		"hooks that are no list":       {"hooks:\n  post_edit: gofmt\n", `line 2: hooks.post_edit is "gofmt", and should be a list, as in [one, two]`},
		"an event in two spellings":    {"hooks:\n  Stop: []\n  stop: []\n", `line 3: hooks.stop duplicates hooks.Stop`},
		"a tab":                        {"providers:\n\ta: {}\n", "line 2: a tab stands before the text"},
		"an indent that fits nowhere":  {"providers:\n  a:\n    base_url: http://x/v1\n   api_key_env: K\n", "line 4: this is not YAML any more"},
		"a bracket that is never shut": {provider + "models: {main: {provider: a}\nui: {}\n", "line 2: this is not YAML any more"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := config.Load(config.WithGlobalConfigPath(path))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.HasPrefix(tc.want, "line") && !strings.Contains(err.Error(), "config.yaml cannot be used:\n  "+tc.want) {
				t.Fatalf("the person reads: %v\nwant: %s", err, tc.want)
			}
			for _, word := range []string{"unmarshal", "config.", "!!", "type "} {
				if strings.Contains(strings.ReplaceAll(err.Error(), "config.yaml", ""), word) {
					t.Errorf("%q is a word of the decoder: %v", word, err)
				}
			}
		})
	}
}

// The .kode.yaml of a repository is read before anybody is asked about it. 11 KiB of mistakes
// held up the start for seconds, and ten times as many for ten minutes.
func TestAThousandMistakesDoNotHoldUpTheStart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".kode.yaml")
	if err := os.WriteFile(path, []byte("permissions: {ask_commands: ["+strings.Repeat("[],", 100_000)+"]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(config.WithProjectConfigPath(path))
	if err == nil || !strings.Contains(err.Error(), "\n  and 99990 more\n") || len(err.Error()) > 2000 {
		t.Errorf("error = %.2000v", err)
	}
}

func TestABrokenHeaderNamesTheLineOfTheFile(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"---\nname: [broken\ndescription: d\n---\nBody\n": "frontmatter: line 2: this is not YAML any more",
		"\n---\nname: a\nread_only: maybe\n---\nBody\n":   `frontmatter: line 4: read_only is "maybe", and should be true or false`,
		"---\nname: a\n\tdescription: d\n---\nBody\n":     "frontmatter: line 3: a tab stands before the text",
	} {
		header, _, err := textutil.CutFrontmatter(text)
		if err != nil {
			t.Fatal(err)
		}
		header = config.PadHeader(text, header)
		var fields struct {
			ReadOnly bool `yaml:"read_only"`
		}
		if err = yaml.Unmarshal([]byte(header), &fields); err == nil {
			t.Fatalf("%q can be read", text)
		}
		if err = config.HeaderError(header, err); !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %v, want %s", text, err, want)
		}
	}
}

func TestABrokenMCPFileNamesTheLine(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"{ this is not json\n":                 "line 1, column 3: this is not valid JSON · it should look like {",
		"{\n \"mcpServers\": {\n  \"a\": {}\n": "it ends too early: a bracket or a quote is not closed · ",
		"{\"mcpServers\":\n []}":               "line 2: a group {...} belongs here",
		"{}":                                   "it has no \"mcpServers\" · it should look like {",
		"{\"mcpServers\": {}} and more":        "line 1, column 20: this is not valid JSON",
	} {
		if _, _, err := config.ParseAndResolveProjectMCPJSON([]byte(text), config.Config{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", text, err, want)
		}
	}
}

// Who has cloned a project with a broken .kode.yaml does not look for the mistake in their
// own configuration.
func TestABrokenProjectFileIsNamed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	own, project := filepath.Join(dir, "config.yaml"), filepath.Join(dir, ".kode.yaml")
	for name, tc := range map[string]struct{ own, want string }{
		"the project alone": {"ui: {}\n", "the .kode.yaml of this project cannot be used:\nhooks.post_edit[0].name is required\nhooks.Stop[0].command"},
		"both":              {"hooks: {Stop: [{command: []}]}\n", "config.yaml cannot be used:\nhooks.Stop[0].command"},
	} {
		for path, text := range map[string]string{own: tc.own, project: "hooks: {post_edit: [{glob: a, command: [b]}], Stop: [{command: []}]}\n"} {
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := config.Load(config.WithGlobalConfigPath(own), config.WithProjectConfigPath(project))
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: %v\nwant %s", name, err, tc.want)
		}
	}
}
