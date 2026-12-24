package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// isolateSecretEnv points KODE_HOME at a temp dir holding config.yaml and
// clears the re-exec marker, so PlanSecretEnv never reads the real ~/.kode.
func isolateSecretEnv(t *testing.T, configYAML string) string {
	t.Helper()
	home := t.TempDir()
	if configYAML != "" {
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(configYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KODE_HOME", home)
	t.Setenv(config.SecretsFDEnv, "")
	if err := os.Unsetenv(config.SecretsFDEnv); err != nil {
		t.Fatal(err)
	}
	return home
}

func payloadEntries(p config.SecretEnvPlan) []string {
	if len(p.Payload) == 0 {
		return nil
	}
	return strings.Split(string(p.Payload), "\x00")
}

func TestPlanSecretEnvMovesWhatChildEnvHides(t *testing.T) {
	isolateSecretEnv(t, "providers:\n  local:\n    base_url: http://127.0.0.1:1\n    api_key_env: MY_LLM\n"+
		"remote:\n  api_key_env: TEAM_MEMORY\n  bogus_field: [this does not decode strictly]\n"+
		"web:\n  search:\n    provider: brave\n    api_key_env: SEARCH_BACKEND_VAR\n")

	secret := map[string]string{
		"KODE_API_KEY":        "sk-main",
		"KODE_REMOTE_API_KEY": "rk-remote",
		"KODE_GROQ_API_KEY":   "gk",
		"KODE_DEPLOY_KEY":     "dk",
		"KODE_SYNC_TOKEN":     "tk",
		"KODE_HOOK_SECRET":    "hs",
		"MY_LLM":              "named-in-config",
		"TEAM_MEMORY":         "named-in-config-remote",
		"SEARCH_BACKEND_VAR":  "named-in-config-search",
		"OPENAI_API_KEY":      "oa",
		"ANTHROPIC_API_KEY":   "an",
		"GH_TOKEN":            "gh",
		"HTTPS_PROXY":         "http://user:pw@proxy.example:3128",
	}
	plain := map[string]string{
		"KODE_MAIN_MODEL": "gpt-x",
		"KODE_LOG_LEVEL":  "debug",
		"NO_COLOR":        "1",
		"SSH_AUTH_SOCK":   "/tmp/agent.sock",
	}
	for k, v := range secret {
		t.Setenv(k, v)
	}
	for k, v := range plain {
		t.Setenv(k, v)
	}

	plan, err := config.PlanSecretEnv()
	if err != nil {
		t.Fatalf("PlanSecretEnv: %v", err)
	}
	removed := payloadEntries(plan)
	if plan.Count != len(removed) {
		t.Errorf("Count = %d, payload holds %d entries", plan.Count, len(removed))
	}
	for k, v := range secret {
		if !slices.Contains(removed, k+"="+v) {
			t.Errorf("%s was not moved out of the environment", k)
		}
		if slices.Contains(plan.Keep, k+"="+v) {
			t.Errorf("%s stays in the re-exec environment", k)
		}
	}
	for k, v := range plain {
		if !slices.Contains(plan.Keep, k+"="+v) {
			t.Errorf("%s was dropped from the re-exec environment", k)
		}
	}
	// Nothing is lost: what is not moved stays, and the rule is ChildEnv's.
	if got, want := len(plan.Keep)+len(removed), len(os.Environ()); got != want {
		t.Errorf("keep %d + removed %d != environment %d", len(plan.Keep), len(removed), want)
	}
	cfg := config.DefaultConfig()
	cfg.Providers["local"] = config.ProviderConfig{APIKeyEnv: "MY_LLM"}
	cfg.Remote.APIKeyEnv = "TEAM_MEMORY"
	cfg.Web.Search.Provider = "brave"
	cfg.Web.Search.APIKeyEnv = "SEARCH_BACKEND_VAR"
	if want := config.FilterChildEnv(cfg, os.Environ()); !slices.Equal(plan.Keep, want) {
		t.Errorf("Keep differs from FilterChildEnv:\n got %q\nwant %q", plan.Keep, want)
	}
	cfg.Web.Search.APIKey = config.NewSecret("named-in-config-search")
	if userEnv := strings.Join(config.UserShellEnv(cfg), "\n"); strings.Contains(userEnv, "named-in-config-search") || strings.Contains(userEnv, "SEARCH_BACKEND_VAR=") {
		t.Errorf("UserShellEnv leaked search key:\n%s", userEnv)
	}
}

func TestPlanSecretEnvHasNothingToDo(t *testing.T) {
	t.Run("already re-executed", func(t *testing.T) {
		isolateSecretEnv(t, "")
		t.Setenv("KODE_API_KEY", "sk")
		t.Setenv(config.SecretsFDEnv, "3")
		plan, err := config.PlanSecretEnv()
		if err != nil || plan.Count != 0 || plan.Keep != nil {
			t.Errorf("PlanSecretEnv with %s set = %+v, %v; want nothing to do", config.SecretsFDEnv, plan.Count, err)
		}
	})
	t.Run("no secrets", func(t *testing.T) {
		isolateSecretEnv(t, "")
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			if !slices.Contains(config.FilterChildEnv(config.DefaultConfig(), []string{kv}), kv) {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
		plan, err := config.PlanSecretEnv()
		if err != nil || plan.Count != 0 {
			t.Errorf("PlanSecretEnv without secrets = %d vars, %v; want none", plan.Count, err)
		}
	})
	t.Run("too large to move", func(t *testing.T) {
		isolateSecretEnv(t, "")
		t.Setenv("KODE_API_KEY", strings.Repeat("k", config.MaxSecretPayload+1))
		plan, err := config.PlanSecretEnv()
		if err == nil || plan.Count == 0 {
			t.Errorf("PlanSecretEnv over %d bytes = %d vars, %v; want an error naming the size", config.MaxSecretPayload, plan.Count, err)
		}
	})
}

func TestTakeSecretsFD(t *testing.T) {
	for _, tc := range []struct {
		value  string
		wantFD int
	}{
		{"7", 7}, {"2", -1}, {"0", -1}, {"x", -1}, {"", -1},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(config.SecretsFDEnv, tc.value)
			fd, ok := config.TakeSecretsFD()
			if !ok || fd != tc.wantFD {
				t.Errorf("TakeSecretsFD(%q) = %d, %v; want %d, true", tc.value, fd, ok, tc.wantFD)
			}
			if _, still := os.LookupEnv(config.SecretsFDEnv); still {
				t.Errorf("%s left in the environment for children to inherit", config.SecretsFDEnv)
			}
		})
	}
	t.Run("unset", func(t *testing.T) {
		t.Setenv(config.SecretsFDEnv, "")
		_ = os.Unsetenv(config.SecretsFDEnv)
		if _, ok := config.TakeSecretsFD(); ok {
			t.Error("TakeSecretsFD reported a re-exec without the marker")
		}
	})
}

// After the re-exec, Load, ChildEnv and UserShellEnv see the restored
// variables exactly as they saw the exported ones before.
func TestRestoredSecretsBehaveLikeExportedOnes(t *testing.T) {
	home := isolateSecretEnv(t, "")
	exported := []string{"KODE_API_KEY=sk-restored", "GH_TOKEN=gh-restored", "KODE_WEIRD_KEY=a=b c"}
	for _, kv := range exported {
		k, _, _ := strings.Cut(kv, "=")
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	st := config.RestoreSecretEnv([]byte(strings.Join(exported, "\x00")))
	if st.Err != nil || st.Removed != len(exported) {
		t.Fatalf("RestoreSecretEnv = %+v; want %d restored", st, len(exported))
	}
	for _, kv := range exported {
		k, v, _ := strings.Cut(kv, "=")
		if got, ok := os.LookupEnv(k); !ok || got != v {
			t.Errorf("%s = %q, %v after restore; want %q", k, got, ok, v)
		}
	}

	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if p := cfg.Providers["default"]; p.APIKey.Value() != "sk-restored" || !p.KeyFromEnv {
		t.Errorf("default provider key = %q (from env %v); want the restored one", p.APIKey.Value(), p.KeyFromEnv)
	}
	child := strings.Join(config.ChildEnv(cfg), "\n")
	user := strings.Join(config.UserShellEnv(cfg), "\n")
	for _, leaked := range []string{"sk-restored", "gh-restored"} {
		if strings.Contains(child, leaked) {
			t.Errorf("ChildEnv passes %q on", leaked)
		}
	}
	if strings.Contains(user, "sk-restored") {
		t.Error("UserShellEnv passes kode's API key to bash mode")
	}
	if !strings.Contains(user, "GH_TOKEN=gh-restored") {
		t.Error("UserShellEnv dropped the user's GH_TOKEN, which bash mode keeps")
	}
}

func TestRestoreSecretEnvRejectsMalformedPayload(t *testing.T) {
	for _, payload := range []string{"", "NOEQUALS", "=value", "KODE_OK_KEY=1\x00broken"} {
		t.Run(payload, func(t *testing.T) {
			t.Setenv("KODE_OK_KEY", "")
			if st := config.RestoreSecretEnv([]byte(payload)); st.Err == nil {
				t.Errorf("RestoreSecretEnv(%q) = %+v; want an error", payload, st)
			}
		})
	}
}

// The AWS variables that Bedrock requests are signed with are kode's own
// secrets then, as an API key is. A user who has them for other work keeps
// them in bash mode; what the model runs never gets them.
func TestAWSCredentialsStayOutOfWhatKodeRuns(t *testing.T) {
	home := isolateSecretEnv(t, "providers:\n  aws: {protocol: bedrock, region: us-east-1}\n")
	secret := []string{"AWS_ACCESS_KEY_ID=ASIAX", "AWS_SECRET_ACCESS_KEY=aws-secret", "AWS_SESSION_TOKEN=aws-token"}
	for _, kv := range append(secret, "AWS_BEARER_TOKEN_BEDROCK=", "AWS_REGION=us-east-1") {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	plan, err := config.PlanSecretEnv()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	unused := cfg
	unused.Providers = map[string]config.ProviderConfig{}
	for _, kv := range secret {
		if !slices.Contains(payloadEntries(plan), kv) || slices.Contains(plan.Keep, kv) {
			t.Errorf("%s stays in the environment kode is started with", kv)
		}
		if slices.Contains(config.ChildEnv(unused), kv) {
			t.Errorf("ChildEnv passes %s on", kv)
		}
		if slices.Contains(config.UserShellEnv(cfg), kv) {
			t.Errorf("UserShellEnv passes %s on although kode signs with it", kv)
		}
		if !slices.Contains(config.UserShellEnv(unused), kv) {
			t.Errorf("UserShellEnv drops %s although kode has no use for it", kv)
		}
	}
	if !slices.Contains(config.UserShellEnv(cfg), "AWS_REGION=us-east-1") {
		t.Error("UserShellEnv drops AWS_REGION")
	}
}
