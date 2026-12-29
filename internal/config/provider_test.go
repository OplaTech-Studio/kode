package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestProviderProtocols(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider string
		wantURL        string
		wantErr        string
	}{
		{"none is openai", "{api_key_env: K}", "https://api.openai.com/v1", ""},
		{"openai", "{protocol: openai}", "https://api.openai.com/v1", ""},
		{"unknown", "{protocol: grpc}", "", `providers.default.protocol is "grpc", and should be openai, azure, anthropic, openai-responses, gemini, vertex, bedrock or deepseek`},
		// The key of another vendor must not go to OpenAI because the URL is missing.
		{"azure has no URL of its own", "{protocol: azure}", "", "providers.default.base_url is required"},
		{"azure", "{protocol: azure, base_url: 'https://r.openai.azure.com', api_version: 2024-12-01-preview}", "https://r.openai.azure.com", ""},
		{"azure v1", "{protocol: azure, base_url: 'https://r.openai.azure.com', api_version: v1}", "", "leave it out for the v1 API"},
		{"api_version elsewhere", "{api_version: 2024-10-21}", "", "providers.default.api_version is only for protocol azure"},
		{"anthropic", "{protocol: anthropic}", "https://api.anthropic.com", ""},
		{"responses", "{protocol: openai-responses}", "https://api.openai.com/v1", ""},
		{"ChatGPT", "{protocol: openai-responses, sign_in: chatgpt}", "https://api.openai.com/v1", ""},
		{"ChatGPT behind a local test server", "{protocol: openai-responses, sign_in: chatgpt, base_url: 'http://127.0.0.1:1/v1'}", "http://127.0.0.1:1/v1", ""},
		{"another sign-in", "{protocol: openai-responses, sign_in: claude}", "", `providers.default.sign_in "claude" must be chatgpt`},
		{"a sign-in with another protocol", "{sign_in: chatgpt}", "", "providers.default.sign_in is only for protocol openai-responses"},
		{"a sign-in and a key", "{protocol: openai-responses, sign_in: chatgpt, api_key_env: K}", "", "providers.default has both api_key_env and sign_in"},
		{"a sign-in for another host", "{protocol: openai-responses, sign_in: chatgpt, base_url: 'https://gw.example/v1'}", "", "a sign-in with ChatGPT is for https://api.openai.com/v1 only"},
		{"gemini", "{protocol: gemini}", "https://generativelanguage.googleapis.com", ""},
		{"a URL of the user wins", "{protocol: gemini, base_url: 'https://gw.example/g'}", "https://gw.example/g", ""},
		{"vertex", "{protocol: vertex, project: p, location: europe-west1}", "https://europe-west1-aiplatform.googleapis.com", ""},
		{"vertex global", "{protocol: vertex, project: p, location: global}", "https://aiplatform.googleapis.com", ""},
		{"vertex in two regions", "{protocol: vertex, project: p, location: eu}", "https://aiplatform.eu.rep.googleapis.com", ""},
		{"credentials_file elsewhere", "{protocol: gemini, credentials_file: /k.json}", "", "providers.default.credentials_file is only for protocol vertex"},
		{"vertex without a project", "{protocol: vertex, location: global}", "", "providers.default.project is required for protocol vertex"},
		{"bedrock", "{protocol: bedrock, region: us-east-1}", "https://bedrock-runtime.us-east-1.amazonaws.com", ""},
		{"bedrock without a region", "{protocol: bedrock}", "", "providers.default.region is required for protocol bedrock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := loadWith(t, "providers: {default: "+tc.provider+"}\n", "")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Providers["default"].BaseURL; got != tc.wantURL {
				t.Errorf("base URL = %q, want %q", got, tc.wantURL)
			}
		})
	}
	if _, err := loadWith(t, "providers: {other: {api_key_env: K}}\n", ""); err == nil || !strings.Contains(err.Error(), "providers.other.base_url is required") {
		t.Errorf("a named provider without a URL: err = %v", err)
	}
	if _, err := loadWith(t, "", "providers: {default: {protocol: anthropic}}\n"); err == nil {
		t.Error("a project .kode.yaml set a provider's protocol")
	}
}

// Vertex AI signs in with a file, whose content is the provider's key.
func TestVertexCredentials(t *testing.T) {
	home := privateTempDir(t)
	t.Setenv("HOME", home)
	for name, perm := range map[string]os.FileMode{"mine.json": 0o600, "shared.json": 0o644} {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte(`{"file":"`+name+`"}`), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
	}
	mine, shared := filepath.Join(home, "mine.json"), filepath.Join(home, "shared.json")
	const vertex = "protocol: vertex, project: p, location: global, api_key_env: OTHER_KEY"
	for _, tc := range []struct {
		name, provider, env         string
		wantKey, wantSource, notice string
	}{
		{name: "a file", provider: vertex + ", credentials_file: " + mine, env: shared, wantKey: `{"file":"mine.json"}`, wantSource: mine},
		{name: "under the home directory", provider: vertex + ", credentials_file: ~/mine.json", wantKey: `{"file":"mine.json"}`, wantSource: mine},
		{
			name: "the variable of Google, for others to read", provider: vertex, env: shared, wantKey: `{"file":"shared.json"}`, wantSource: shared,
			notice: shared + " holds a secret and other users may read it (mode 0644); run chmod 600 on it",
		},
		// The key of another vendor must not go to Google.
		{name: "none", provider: vertex, wantSource: "credentials_file"},
		{name: "missing", provider: vertex + ", credentials_file: ~/no.json", wantSource: "~/no.json", notice: "Vertex AI (providers.v.credentials_file): open " + home + "/no.json: no such file or directory"},
		{name: "a directory", provider: vertex, env: home, wantSource: "credentials_file", notice: "Vertex AI (GOOGLE_APPLICATION_CREDENTIALS): " + home + " is not a regular file"},
		// A file next to a repository's code is not the user's.
		{name: "relative", provider: vertex + ", credentials_file: mine.json", wantSource: "mine.json", notice: "Vertex AI (providers.v.credentials_file): \"mine.json\" must be an absolute path or start with ~/"},
		{name: "only for vertex", provider: "base_url: 'https://x.example', api_key_env: OTHER_KEY", env: shared, wantKey: "sk-other", wantSource: "OTHER_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("providers: {v: {"+tc.provider+"}}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"OTHER_KEY": "sk-other"}
			if tc.env != "" {
				env["GOOGLE_APPLICATION_CREDENTIALS"] = tc.env
			}
			cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) { v, ok := env[k]; return v, ok }))
			if err != nil {
				t.Fatal(err)
			}
			p := cfg.Providers["v"]
			if p.APIKey.Value() != tc.wantKey || p.KeySource() != tc.wantSource {
				t.Errorf("key %q from %q", p.APIKey.Value(), p.KeySource())
			}
			if got := strings.Join(cfg.Notices, "\n"); got != tc.notice {
				t.Errorf("notices = %q, want %q", got, tc.notice)
			}
		})
	}
}

// /setup offers OpenAI-compatible providers, so what it saves must speak that,
// while the Azure resource a user keeps stays an Azure one.
func TestSetupEndsTheProtocolOfTheURLItReplaces(t *testing.T) {
	t.Parallel()
	for url, want := range map[string]string{
		"https://r.openai.azure.com/": config.ProtocolAzure,
		"https://api.openai.com/v1":   config.ProtocolOpenAI,
	} {
		home := privateTempDir(t)
		path := filepath.Join(home, "config.yaml")
		src := "providers:\n  default:\n    protocol: azure\n    base_url: https://r.openai.azure.com\n    api_version: 2024-10-21\n"
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveOnboarding(home, config.OnboardingInput{BaseURL: url, Model: "m", ContextWindow: 128000}); err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		if got := loadHome(t, home).Providers["default"]; got.Protocol != want || (got.APIVersion != "") != (want == config.ProtocolAzure) {
			t.Errorf("%s: protocol = %q, api_version = %q, want %s", url, got.Protocol, got.APIVersion, want)
		}
	}
}

// Claude reads the whole history again at every step, so an agent without the
// cache pays for it many times over. Only the user turns it off, not /setup.
func TestCacheModeOfEachProtocol(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ provider, want string }{
		{"base_url: 'https://p.example/v1'", "none"},
		{"base_url: 'https://p.example/v1', cache_mode: ephemeral_blocks", "ephemeral_blocks"},
		{"base_url: 'https://openrouter.ai/api/v1'", "ephemeral_blocks"},
		{"base_url: 'https://openrouter.ai/api/v1', cache_mode: none", "none"},
		{"protocol: anthropic", "ephemeral_blocks"},
		{"protocol: bedrock, region: r", "ephemeral_blocks"},
		{"protocol: anthropic, cache_mode: none", "none"},
		{"protocol: bedrock, region: r, cache_mode: none", "none"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			t.Parallel()
			home := privateTempDir(t)
			src := "providers:\n  default: {" + tc.provider + "}\n  other: {" + tc.provider + "}\n"
			if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			providers := loadHome(t, home).Providers
			for name, p := range providers {
				if p.CacheMode != tc.want {
					t.Errorf("%s: cache_mode = %s, want %s", name, p.CacheMode, tc.want)
				}
			}
			in := config.OnboardingInput{BaseURL: providers["default"].BaseURL, Model: "m", ContextWindow: 128000, APIKey: config.NewSecret("sk-new"), CacheMode: "none"}
			if _, err := config.SaveOnboarding(home, in); err != nil {
				t.Fatal(err)
			}
			if got := loadHome(t, home).Providers["default"]; got.CacheMode != tc.want || got.Protocol != providers["default"].Protocol {
				t.Errorf("after a new key: protocol = %s, cache_mode = %s, want %s", got.Protocol, got.CacheMode, tc.want)
			}
		})
	}
}

func TestSetupReplacesVertexByAKey(t *testing.T) {
	t.Parallel()
	home := privateTempDir(t)
	credentials := filepath.Join(home, "vertex.json")
	src := "providers:\n  default: {protocol: vertex, project: p, location: global, credentials_file: '" + credentials + "'}\n"
	for path, content := range map[string]string{credentials: "{}", filepath.Join(home, "config.yaml"): src} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	in := config.OnboardingInput{BaseURL: config.OpenAIBaseURL, Model: "m", ContextWindow: 128000, APIKey: config.NewSecret("sk-new")}
	if _, err := config.SaveOnboarding(home, in); err != nil {
		t.Fatal(err)
	}
	if got := loadHome(t, home).Providers["default"]; got.Protocol != config.ProtocolOpenAI || got.APIKey.Value() != "sk-new" {
		t.Errorf("after setup: protocol = %s, key set = %v", got.Protocol, !got.APIKey.IsEmpty())
	}
}

func TestSetupReplacesASignInByAKey(t *testing.T) {
	t.Parallel()
	home := privateTempDir(t)
	src := "providers:\n  default:\n    protocol: openai-responses\n    sign_in: chatgpt\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadHome(t, home).Providers["default"]; got.APIKeyEnv != "" || !got.APIKey.IsEmpty() {
		t.Errorf("a provider with a sign-in reads the key %q", got.APIKeyEnv)
	}
	in := config.OnboardingInput{BaseURL: config.OpenAIBaseURL, Model: "m", ContextWindow: 128000, APIKey: config.NewSecret("sk-new")}
	if _, err := config.SaveOnboarding(home, in); err != nil {
		t.Fatal(err)
	}
	if got := loadHome(t, home).Providers["default"]; got.SignIn != "" || got.APIKey.Value() != "sk-new" {
		t.Errorf("after setup: sign_in = %q, key set = %v", got.SignIn, !got.APIKey.IsEmpty())
	}
}

func TestASignInNeedsNoOnboarding(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Providers: map[string]config.ProviderConfig{
		"default": {BaseURL: config.OpenAIBaseURL, SignIn: config.SignInChatGPT},
	}}
	if config.NeedsOnboarding(t.TempDir(), cfg) {
		t.Error("a provider with a sign-in asks for a key")
	}
}

// KODE_API_KEY may hold the key of another vendor.
func TestADefaultProviderOfBedrockReadsTheNamesOfAWS(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("providers: {default: {protocol: bedrock, region: r}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"KODE_API_KEY": "other-vendor", "AWS_BEARER_TOKEN_BEDROCK": "bedrock-key"}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) { v, ok := env[k]; return v, ok }))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Providers["default"]; p.APIKey.Value() != "bedrock-key" || p.APIKeyEnv != "AWS_BEARER_TOKEN_BEDROCK" {
		t.Errorf("key %q from %s", p.APIKey.Value(), p.APIKeyEnv)
	}
}

// The three AWS variables belong together: a session token next to the key of
// another source is refused by AWS in a way that says nothing about the cause.
func TestBedrockCredentials(t *testing.T) {
	t.Parallel()
	long := map[string]string{"AWS_ACCESS_KEY_ID": "AKIALONG", "AWS_SECRET_ACCESS_KEY": "long-secret"}
	temporary := map[string]string{"AWS_ACCESS_KEY_ID": "ASIATEMP", "AWS_SECRET_ACCESS_KEY": "temp-secret", "AWS_SESSION_TOKEN": "temp-token"}
	bearer := map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "bedrock-key"}
	for _, tc := range []struct {
		name, provider string
		dotEnv, env    map[string]string
		wantKey        string
		wantAWS        []string // access key ID, secret access key, session token
	}{
		{name: "nothing", provider: "protocol: bedrock, region: r"},
		{name: "a Bedrock API key wins", provider: "protocol: bedrock, region: r", dotEnv: bearer, env: temporary, wantKey: "bedrock-key"},
		{name: "a key of its own", provider: "protocol: bedrock, region: r, api_key_env: K", env: map[string]string{"K": "own"}, wantKey: "own"},
		{name: "temporary", provider: "protocol: bedrock, region: r", env: temporary, wantAWS: []string{"ASIATEMP", "temp-secret", "temp-token"}},
		{name: "from ~/.kode/.env", provider: "protocol: bedrock, region: r", dotEnv: long, wantAWS: []string{"AKIALONG", "long-secret", ""}},
		{name: "never mixed", provider: "protocol: bedrock, region: r", dotEnv: temporary, env: long, wantAWS: []string{"AKIALONG", "long-secret", ""}},
		{name: "half a key is none", provider: "protocol: bedrock, region: r", env: map[string]string{"AWS_ACCESS_KEY_ID": "AKIALONG", "AWS_SESSION_TOKEN": "t"}},
		{name: "another protocol", provider: "protocol: anthropic", env: temporary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var dotEnv strings.Builder
			for k, v := range tc.dotEnv {
				dotEnv.WriteString("export " + k + "=" + v + "\n") // as aws configure export-credentials prints it
			}
			for name, body := range map[string]string{"config.yaml": "providers: {other: {" + tc.provider + "}}\n", ".env": dotEnv.String()} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := config.Load(
				config.WithGlobalConfigPath(filepath.Join(dir, "config.yaml")),
				config.WithDotEnvPath(filepath.Join(dir, ".env")),
				config.WithEnvLookup(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }),
			)
			if err != nil {
				t.Fatal(err)
			}
			want := config.ProviderConfig{APIKey: config.NewSecret(tc.wantKey)}
			if tc.wantAWS != nil {
				want.AWS = config.AWSCredentials{
					AccessKeyID: config.NewSecret(tc.wantAWS[0]), SecretAccessKey: config.NewSecret(tc.wantAWS[1]), SessionToken: config.NewSecret(tc.wantAWS[2]),
				}
			}
			got := cfg.Providers["other"]
			if got.APIKey != want.APIKey || got.AWS != want.AWS {
				t.Errorf("key = %q, AWS = %q %q %q", got.APIKey.Value(), got.AWS.AccessKeyID.Value(), got.AWS.SecretAccessKey.Value(), got.AWS.SessionToken.Value())
			}
		})
	}
}
