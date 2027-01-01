package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const importBase = "# mine\nproviders:\n  default:\n    base_url: https://api.example.com/v1\n    api_key_env: KODE_API_KEY\nmodels:\n  main:\n    provider: default\n    model: m\n    context_window: 100000\n"

// importAndLoad does what /import does with each server of text and loads the result as the next start does.
func importAndLoad(t *testing.T, text, env string) (servers []ForeignServer, yamlText, envText string, cfg Config, loadErr error) {
	t.Helper()
	home := t.TempDir()
	theirs := filepath.Join(home, "theirs.json")
	for p, s := range map[string]string{theirs: text, filepath.Join(home, "config.yaml"): importBase, filepath.Join(home, ".env"): "KODE_API_KEY=first\n" + env} {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	servers, err := ReadForeignServers(theirs, nil, home, neverAKey)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := SaveForeignServers(home, servers); err != nil {
		t.Fatalf("save: %v", err)
	}
	y, _ := os.ReadFile(filepath.Join(home, "config.yaml"))
	e, _ := os.ReadFile(filepath.Join(home, ".env"))
	cfg, loadErr = Load(WithGlobalConfigPath(filepath.Join(home, "config.yaml")), WithDotEnvPath(filepath.Join(home, ".env")), WithEnvLookup(func(string) (string, bool) { return "", false }))
	return servers, string(y), string(e), cfg, loadErr
}

func TestKodeStartsAfterAnImport(t *testing.T) {
	for name, entry := range map[string]string{
		"lan-http-with-bearer": `{"type":"http","url":"http://homeassistant.local:8123/api/mcp","headers":{"Authorization":"Bearer hunter"}}`,
		"lan-http-no-key":      `{"type":"http","url":"http://homeassistant.local:8123/api/mcp"}`,
		"url-with-userinfo":    `{"type":"http","url":"https://me:hunter@mcp.example.com/mcp"}`,
		"lan-http-with-key":    `{"type":"http","url":"http://10.1.2.3:8000/mcp?api_key=hunter"}`,
		"control-plain":        `{"type":"http","url":"https://mcp.example.com/mcp","headers":{"Authorization":"Bearer hunter"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, y, _, _, err := importAndLoad(t, `{"mcpServers":{"ha":`+entry+`}}`, "")
			if strings.Contains(y, "ha:") && err != nil {
				t.Errorf("imported, and kode no longer starts: %v", err)
			}
		})
	}
}

func TestAnImportAfterOneWithAnOldKey(t *testing.T) {
	entry := `{"mcpServers":{"remote":{"type":"http","url":"https://mcp.example.com/s/a1b2c3d4e5f6a7b8c9d0/mcp?key=second!","headers":{}}}}`
	_, y, e, cfg, err := importAndLoad(t, entry, "KODE_MCP_REMOTE_URL=rotated-away\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MCP.Servers["remote"].Filled().URL; got != "https://mcp.example.com/s/a1b2c3d4e5f6a7b8c9d0/mcp?key=second!" {
		t.Errorf("connects to %s\n%s\n%s", got, y[strings.Index(y, "mcp:"):], e)
	}
	entry = `{"mcpServers":{"db":{"command":"x","args":["--header","X-Api-Key: one1","--header","X-Api-Key: two2"]}}}`
	_, _, _, cfg, err = importAndLoad(t, entry, "KODE_MCP_DB_X_API_KEY=rotated-away\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MCP.Servers["db"].Filled().Args; !slices.Equal(got, []string{"--header", "X-Api-Key: one1", "--header", "X-Api-Key: two2"}) {
		t.Errorf("args are %q", got)
	}
}

// What ran there runs here: every value survives, or the server is left out with a reason.
func TestImportedValuesAreWhatTheyWere(t *testing.T) {
	for _, v := range []string{`a#b`, `a #b`, `#x1`, `it's1`, `"q1"`, `a"b1`, `'x`, ` lead1`, `trail1 `, `back\slash1`, `$HOME1`, `$5!`, `a${`, `%41!`, `mật khẩu 1`, ``, `yes`, `null`, `0x1F`, `1e3`, `~`, `{"Authorization":"Bearer x1","Notion-Version":"2022-06-28"}`, `a=b=c1`, `export X=1`, "tab\t1", "\u202e1", "\u00a01", `\n1`, `a: b`, `- a`, `007`, `1_000`, `2020-01-01`, `"`, `a\"b1`, `Bearer  two1`, `bearer x!`} {
		q := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`).Replace(v)
		for _, kind := range []string{"env", "arg", "header", "secretarg"} {
			entry := `{"command":"x","env":{"THING":"` + q + `"}}`
			switch kind {
			case "arg":
				entry = `{"command":"x","args":["` + q + `"]}`
			case "secretarg":
				entry = `{"command":"x","args":["--token","` + q + `","--api-key=` + q + `"]}`
			case "header":
				entry = `{"url":"https://e.example.com/","headers":{"X-Thing":"` + q + `"}}`
			}
			s, _, _, cfg, err := importAndLoad(t, `{"mcpServers":{"a":`+entry+`}}`, "")
			if err != nil {
				t.Errorf("%s %q: load: %v", kind, v, err)
				continue
			}
			if s[0].Why != "" {
				continue
			}
			f := cfg.MCP.Servers["a"].Filled()
			got := f.SetEnv["THING"].Value()
			switch kind {
			case "arg":
				got = f.Args[0]
			case "secretarg":
				got = f.Args[1]
				if f.Args[2] != "--api-key="+v {
					t.Errorf("%s %q became %q", kind, v, f.Args[2])
				}
			case "header":
				got = f.Headers["X-Thing"].Value()
			}
			if got != v {
				t.Errorf("%s %q became %q", kind, v, got)
			}
		}
	}
}

// After the import the key has to count as a secret, or errors of the connection show it.
func TestMovedKeysCountAsSecrets(t *testing.T) {
	_, _, _, cfg, err := importAndLoad(t, `{"mcpServers":{"remote":{"type":"http","url":"https://mcp.example.com/s/a1b2c3d4e5f6a7b8c9d0/mcp"},"pos":{"command":"x","args":["a1b2c3d4e5f6a7b8c9d0e1"]},"note":{"command":"x","env":{"NOTION_HEADERS":"{\"Authorization\":\"hunter\"}"}}}}`, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"remote": "a1b2c3d4e5f6a7b8c9d0", "pos": "a1b2c3d4e5f6a7b8c9d0e1", "note": `{"Authorization":"hunter"}`} {
		if !slices.ContainsFunc(cfg.MCP.Servers[name].Secrets(), func(s Secret) bool { return s.Value() == key }) {
			t.Errorf("%s: the moved key is not among Secrets(), so nothing hides it", name)
		}
	}
}

func TestForeignFoldersAndOddEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.json")
	read := func(text string, dirs ...string) ([]ForeignServer, error) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return ReadForeignServers(path, dirs, "", neverAKey)
	}
	s, err := read(`{"mcpServers":{"good":{"command":"x"}},"projects":{"/elsewhere":{"mcpServers":[]}}}`)
	if err != nil {
		t.Errorf("one odd folder that nobody asked about hides all servers: %d, %v", len(s), err)
	}
	s, err = read(`{"mcpServers":{"a":null,"b":[],"c":"hunter","d":{"command":["hunter"]},"e":{"command":"x","env":{"P":3000}}}}`)
	if err != nil || len(s) != 5 {
		t.Errorf("odd entries: %d, %v", len(s), err)
	}
	for _, one := range s {
		if one.Why == "" || strings.Contains(one.Why, "hunter") {
			t.Errorf("odd entry %s: %q", one.Name, one.Why)
		}
	}
	if s, err = read(`{"mcpServers":null,"projects":null}`); err != nil || len(s) != 0 {
		t.Errorf("without servers: %d, %v", len(s), err)
	}
	for what, text := range map[string]string{"deep": strings.Repeat(`{"a":`, 200000), "too large": `{"x":"` + strings.Repeat("a", 65<<20) + `"}`} {
		if _, err = read(text); err == nil || len(err.Error()) > 200 {
			t.Errorf("%s: %v", what, err)
		}
	}
	if s, err = read(`{"projects":{"/w":{"mcpServers":{"gh":{"command":"folder"}}}},"mcpServers":{"gh":{"command":"global"}}}`, "/w"); err != nil || len(s) != 1 || s[0].Entry.Command != "folder" {
		t.Errorf("that of the folder counts there: %+v, %v", s, err)
	}
}

func TestAServerWithAFolderOfItsOwnIsLeftOut(t *testing.T) {
	s, y, _, _, _ := importAndLoad(t, `{"mcpServers":{"a":{"command":"node","args":["server.js"],"cwd":"/srv/app","envFile":"/x"}}}`, "")
	if s[0].Why == "" && !strings.Contains(y, "/srv/app") {
		t.Errorf("cwd is dropped without a word; config.yaml:\n%s", y[strings.Index(y, "mcp:"):])
	}
}

func TestConfigYAMLHoldsNoImportedKey(t *testing.T) {
	for i, entry := range []string{
		`{"command":"x","env":{"accessToken":"hunter"}}`,
		`{"command":"x","env":{"PIN":"482913"}}`,
		`{"command":"x","env":{"DB_LOGIN":"hunter"}}`,
		`{"command":"x","env":{"API_KEY":"${API_KEY:-hunter}"}}`,
		`{"command":"x","env":{"API_KEY":"${PREFIX}hunter2!"}}`,
		`{"url":"https://e.example.com/","headers":{"X-AccessToken":"hunter"}}`,
		`{"url":"https://e.example.com/mcp?code=hunter"}`,
		`{"url":"https://e.example.com/","headers":{"Authorization":"Bearer ${T:-hunter}"}}`,
	} {
		_, y, _, _, err := importAndLoad(t, fmt.Sprintf(`{"mcpServers":{"a":%s}}`, entry), "")
		if err != nil {
			t.Error(err)
		}
		if strings.Contains(y, "hunter") || strings.Contains(y, "482913") {
			t.Errorf("%d in config.yaml: %s", i, entry)
		}
	}
}

func TestAFailedImportLeavesBothFiles(t *testing.T) {
	home, far := t.TempDir(), filepath.Join(t.TempDir(), "far")
	if err := os.Mkdir(far, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(far, "config.yaml"), []byte(importBase), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(far, "config.yaml"), filepath.Join(home, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	const env = "A=1\r\nB=2"
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(home, "t.json")
	_ = os.WriteFile(theirs, []byte(`{"mcpServers":{"a":{"command":"x","args":["--token","hunter","--api-key","hunter2"]}}}`), 0o600)
	s, err := ReadForeignServers(theirs, nil, home, neverAKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(far, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(far, 0o700) }()
	_, err = SaveForeignServers(home, s)
	after, _ := os.ReadFile(filepath.Join(home, ".env"))
	if err == nil || string(after) != env {
		t.Errorf("err=%v, .env=%q", err, after)
	}
	if err != nil && strings.Contains(err.Error(), "hunter") {
		t.Error("error repeats a key")
	}
}

func TestOddKindsOfForeignFiles(t *testing.T) {
	dir := t.TempDir()
	fifo, shut, null := filepath.Join(dir, "fifo"), filepath.Join(dir, "shut"), filepath.Join(dir, "null")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shut, []byte("{}"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/zero", null); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, shut, null, dir} {
		if _, err := ReadForeignServers(p, nil, "", neverAKey); err == nil {
			t.Errorf("%s was read", filepath.Base(p))
		}
	}
}
