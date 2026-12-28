package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestMCPConfigAndRuleHelpers(t *testing.T) {
	t.Parallel()

	if !(config.MCPConfig{}).IsEmpty() || (config.MCPConfig{Servers: map[string]config.MCPServerConfig{"a": {}}}).IsEmpty() {
		t.Error("MCPConfig.IsEmpty is wrong")
	}
	if got := (config.MCPServerConfig{}).EffectiveTimeout(); got != 30*time.Second {
		t.Errorf("default EffectiveTimeout = %v, want 30s", got)
	}
	if got := (config.MCPServerConfig{Timeout: config.Duration(7 * time.Second)}).EffectiveTimeout(); got != 7*time.Second {
		t.Errorf("configured EffectiveTimeout = %v, want 7s", got)
	}
	if !config.MCPToolRuleCovers("mcp__github__get_*", "mcp__github__get_issue") || config.MCPToolRuleCovers("mcp__github__get_*", "mcp__github__list") {
		t.Error("MCPToolRuleCovers does not apply the pattern")
	}
	ws := config.WorkspacePaths{ProjectStateDir: "/state", TrustFilePath: "/trust/trust.yaml", HomeDir: "/home"}
	if got := config.MCPTrustPath(ws); got != filepath.Join("/state", "mcp-trust.yaml") {
		t.Errorf("MCPTrustPath = %q, want the project state dir", got)
	}
	if got := config.MCPTrustPath(config.WorkspacePaths{TrustFilePath: "/trust/trust.yaml"}); got != filepath.Join("/trust", "mcp-trust.yaml") {
		t.Errorf("MCPTrustPath without state dir = %q", got)
	}
	if got := config.MCPTrustPath(config.WorkspacePaths{}); got != "" {
		t.Errorf("MCPTrustPath without any dir = %q, want empty", got)
	}
	if got := config.GlobalMCPTrustPath(ws); got != filepath.Join("/home", "mcp-trust.yaml") {
		t.Errorf("GlobalMCPTrustPath = %q", got)
	}
	if got := config.GlobalMCPTrustPath(config.WorkspacePaths{}); got != "" {
		t.Errorf("GlobalMCPTrustPath without home = %q, want empty", got)
	}

	rule, err := config.NormalizeMCPToolRule(" mcp__github__get_* ")
	if err != nil || rule != "mcp__github__get_*" {
		t.Errorf("NormalizeMCPToolRule wildcard = %q, %v", rule, err)
	}
	rule, err = config.NormalizeMCPToolRule("mcp__github__list")
	if err != nil || rule != "mcp__github__list" {
		t.Errorf("NormalizeMCPToolRule exact = %q, %v", rule, err)
	}
	if _, err := config.NormalizeMCPToolRule("mcp__*__list"); err == nil || !strings.Contains(err.Error(), "must name its server") {
		t.Errorf("wildcard server error = %v", err)
	}
	if _, err := config.NormalizeMCPToolRule("mcp__github__bad tool*"); err == nil {
		t.Error("wildcard rule with a space was accepted")
	}
}

func TestMCPServerTakesKeyByProtocolAndSignIn(t *testing.T) {
	t.Parallel()

	if !(config.ProviderConfig{Protocol: config.ProtocolOpenAI}).TakesKey() {
		t.Error("plain API key provider should take a key")
	}
	if (config.ProviderConfig{SignIn: "chatgpt"}).TakesKey() {
		t.Error("sign-in provider must not ask for a typed key")
	}
	if (config.ProviderConfig{Protocol: config.ProtocolVertex}).TakesKey() {
		t.Error("Vertex provider uses a credentials file, not a typed key")
	}
}

func TestSameOriginComparesSchemeHostAndPort(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://api.example.com/v1", " https://API.example.com/other ", true},
		{"https://api.example.com/v1", "http://api.example.com/v1", false},
		{"https://api.example.com:443/a", "https://api.example.com/b", false},
		{"https://api.example.com", "", false},
		{"://bad", "https://api.example.com", false},
	} {
		if got := config.SameOrigin(tc.a, tc.b); got != tc.want {
			t.Errorf("SameOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestSaveShareAllWritesOnlyTheRemoteShareSetting(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte("# keep\nui:\n  tui: classic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveShareAll(home); err != nil {
		t.Fatalf("SaveShareAll: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# keep") || !strings.Contains(string(raw), "share: all") {
		t.Fatalf("config after SaveShareAll = %q", raw)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil || cfg.Remote.Share != config.ShareAll || cfg.UI.TUI != config.TUIClassic {
		t.Fatalf("reloaded config = share %q tui %q, err %v", cfg.Remote.Share, cfg.UI.TUI, err)
	}
	missing := filepath.Join(home, "missing")
	if err := config.SaveShareAll(missing); err != nil {
		t.Errorf("SaveShareAll without a config: %v", err)
	}
	if _, err := os.Stat(filepath.Join(missing, "config.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("SaveShareAll created a config for an unconfigured home: %v", err)
	}
}

func TestSavePromptSuggestionsKeepsOtherSettingsAndRefusesUnknownModes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("ui:\n  tui: classic # stay\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if saved, err := config.SavePromptSuggestions(path, "sometimes"); err == nil || saved {
		t.Fatalf("SavePromptSuggestions(sometimes) = %v, %v; want refusal", saved, err)
	}
	saved, err := config.SavePromptSuggestions(path, "on")
	if err != nil || !saved {
		t.Fatalf("SavePromptSuggestions(on) = %v, %v", saved, err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil || cfg.UI.PromptSuggestions != config.SuggestionsOn || cfg.UI.TUI != config.TUIClassic {
		t.Fatalf("reloaded UI = %+v, %v", cfg.UI, err)
	}
	if saved, err := config.SavePromptSuggestions(filepath.Join(dir, "absent.yaml"), "off"); err != nil || saved {
		t.Fatalf("SavePromptSuggestions on missing file = %v, %v; want false, nil", saved, err)
	}
}

func TestSignInRoundTripAndRefusals(t *testing.T) {
	t.Parallel()

	if got := config.MCPTokensPath("", "github"); got != "" {
		t.Errorf("MCPTokensPath without trust path = %q, want empty", got)
	}
	trust := filepath.Join(t.TempDir(), "state", "mcp-trust.yaml")
	tokens := config.MCPTokensPath(trust, "github")
	if tokens != filepath.Join(filepath.Dir(trust), "mcp-oauth", "github.yaml") {
		t.Fatalf("MCPTokensPath = %q", tokens)
	}
	want := config.SignIn{
		DefinitionSHA256: "def-1",
		TokenURL:         "https://auth.example.com/token",
		Resource:         "https://api.example.com",
		ClientID:         "client",
		ClientSecret:     config.NewSecret("secret-value"),
		AccessToken:      config.NewSecret("access-value"),
		RefreshToken:     config.NewSecret("refresh-value"),
	}
	if err := os.MkdirAll(filepath.Dir(tokens), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSignIn(tokens, want); err != nil {
		t.Fatalf("SaveSignIn: %v", err)
	}
	info, err := os.Stat(tokens)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("sign-in file mode = %v, %v", info.Mode().Perm(), err)
	}
	got, err := config.LoadSignIn(tokens, "def-1")
	if err != nil || got.TokenURL != want.TokenURL || got.AccessToken.Value() != "access-value" ||
		got.ClientSecret.Value() != "secret-value" || got.RefreshToken.Value() != "refresh-value" {
		t.Fatalf("LoadSignIn = %+v, %v", got, err)
	}
	if other, err := config.LoadSignIn(tokens, "def-2"); err != nil || other.TokenURL != "" || other.AccessToken.Value() != "" {
		t.Fatalf("LoadSignIn for another definition = %+v, %v; want empty", other, err)
	}
	if none, err := config.LoadSignIn(tokens+".missing", "def-1"); err != nil || none.TokenURL != "" {
		t.Fatalf("LoadSignIn missing = %+v, %v; want empty", none, err)
	}
	if none, err := config.LoadSignIn("", "def-1"); err != nil || none.TokenURL != "" {
		t.Fatalf("LoadSignIn empty path = %+v, %v", none, err)
	}
	if err := os.WriteFile(tokens, []byte("token_url: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadSignIn(tokens, "def-1"); err == nil || !strings.Contains(err.Error(), "damaged") || strings.Contains(err.Error(), "broken") {
		t.Fatalf("damaged LoadSignIn error = %v, want damaged without echoing content", err)
	}
	if err := config.SaveSignIn(filepath.Join(filepath.Dir(tokens), "no-such-dir", "x.yaml"), want); err == nil {
		t.Error("SaveSignIn into a directory it cannot create succeeded")
	}
}

func TestLoadMCPTrustMissingAndEmptyPaths(t *testing.T) {
	t.Parallel()

	if tf, err := config.LoadMCPTrust(" "); err != nil || tf.ProjectTrusted {
		t.Errorf("LoadMCPTrust blank = %+v, %v", tf, err)
	}
	if tf, err := config.LoadMCPTrust(filepath.Join(t.TempDir(), "missing.yaml")); err != nil || tf.ProjectTrusted {
		t.Errorf("LoadMCPTrust missing = %+v, %v", tf, err)
	}
	if err := config.SaveMCPTrust("", config.MCPTrustFile{}); err == nil {
		t.Error("SaveMCPTrust with empty path succeeded")
	}
	badDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(badDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMCPTrust(filepath.Join(badDir, "trust.yaml"), config.MCPTrustFile{}); err == nil {
		t.Error("SaveMCPTrust under a regular file succeeded")
	}
}

func TestSecretMarshalYAMLReturnsPlaceholder(t *testing.T) {
	t.Parallel()

	raw := "sk-yaml-secret"
	out, err := config.NewSecret(raw).MarshalYAML()
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := out.(string); !ok || s == raw || strings.Contains(s, raw) {
		t.Fatalf("MarshalYAML = %#v, want the redacted placeholder", out)
	}
}

func TestSaveGlobalMCPEnabledNeedsAPathAndValidName(t *testing.T) {
	t.Parallel()

	if saved, err := config.SaveGlobalMCPEnabled("", "github", true); saved || err != nil {
		t.Errorf("SaveGlobalMCPEnabled without path = %v, %v; want false, nil", saved, err)
	}
	if saved, err := config.SaveGlobalMCPEnabled("/tmp/config.yaml", "bad__name", true); saved || err == nil {
		t.Errorf("SaveGlobalMCPEnabled with invalid server name = %v, %v; want refusal", saved, err)
	}
}

func TestDefaultHomeDirHonoursKodeHome(t *testing.T) {
	t.Setenv("KODE_HOME", "relative/kode")

	home, err := config.DefaultHomeDir()
	if err != nil {
		t.Fatalf("DefaultHomeDir: %v", err)
	}
	if !filepath.IsAbs(home) || !strings.HasSuffix(home, filepath.Join("relative", "kode")) {
		t.Errorf("DefaultHomeDir = %q, want an absolute relative/kode", home)
	}

	t.Setenv("HOME", t.TempDir())
	if err := os.Unsetenv("KODE_HOME"); err != nil {
		t.Fatal(err)
	}
	home, err = config.DefaultHomeDir()
	if err != nil || filepath.Base(home) != ".kode" {
		t.Errorf("DefaultHomeDir without KODE_HOME = %q, %v; want ~/.kode", home, err)
	}
}

func TestSaveGlobalMCPEnabledTogglesADefinedServer(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("mcp:\n  servers:\n    github:\n      command: gh-mcp\n      enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := config.SaveGlobalMCPEnabled(path, "github", false)
	if err != nil || !saved {
		t.Fatalf("SaveGlobalMCPEnabled = %v, %v", saved, err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	if srv := cfg.MCP.Servers["github"]; srv.IsEnabled() {
		t.Fatal("github stayed enabled after saving enabled: false")
	}
	if saved, err := config.SaveGlobalMCPEnabled(path, "absent", true); err == nil || saved {
		t.Fatalf("SaveGlobalMCPEnabled(absent) = %v, %v; want refusal", saved, err)
	}
}

func TestDurationMarshalsAsGoDurationText(t *testing.T) {
	t.Parallel()

	raw, err := yaml.Marshal(config.Duration(90 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != "1m30s" {
		t.Fatalf("yaml.Marshal(Duration) = %q, want 1m30s", raw)
	}
}
