package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestLifecycleHooksConfigParsingAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("accepts PascalCase spec keys and applies 30s default timeout", func(t *testing.T) {
		t.Parallel()
		globalPath := filepath.Join(t.TempDir(), "config.yaml")
		raw := `hooks:
  post_edit:
    - name: gofmt
      glob: "*.go"
      command: ["gofmt", "-w", "{file}"]
  SessionStart:
    - command: ["hook-start"]
  UserPromptSubmit:
    - command: ["hook-prompt"]
      timeout: "10s"
  PreToolUse:
    - name: guard-bash
      matcher: "^bash$"
      command: ["hook-pre-bash"]
  PostToolUse:
    - matcher: "edit_file|write_file"
      command: ["hook-post-edit"]
  Stop:
    - command: ["hook-stop"]
  SubagentStop:
    - matcher: "^task-"
      command: ["hook-substop"]
  PreCompact:
    - command: ["hook-compact"]
  Notification:
    - matcher: "approval_needed"
      command: ["hook-notify"]
`
		if err := os.WriteFile(globalPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(globalPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Hooks.PostEdit[0].Timeout.Std(); got != 5*time.Second {
			t.Errorf("post_edit default timeout = %v, want 5s", got)
		}
		if got := cfg.Hooks.SessionStart[0].Timeout.Std(); got != 30*time.Second {
			t.Errorf("SessionStart default timeout = %v, want 30s", got)
		}
		if got := cfg.Hooks.UserPromptSubmit[0].Timeout.Std(); got != 10*time.Second {
			t.Errorf("UserPromptSubmit explicit timeout = %v, want 10s", got)
		}
		for _, ev := range config.AllHookEvents {
			list := cfg.Hooks.ForEvent(ev)
			if len(list) != 1 {
				t.Errorf("ForEvent(%s) len = %d, want 1", ev, len(list))
			}
		}
	})

	t.Run("accepts snake_case event aliases", func(t *testing.T) {
		t.Parallel()
		globalPath := filepath.Join(t.TempDir(), "config.yaml")
		raw := `hooks:
  session_start:
    - command: ["hook-start"]
  user_prompt_submit:
    - command: ["hook-prompt"]
  pre_tool_use:
    - matcher: "bash"
      command: ["hook-pre"]
  post_tool_use:
    - matcher: "bash"
      command: ["hook-post"]
  stop:
    - command: ["hook-stop"]
  subagent_stop:
    - command: ["hook-substop"]
  pre_compact:
    - command: ["hook-compact"]
  notification:
    - command: ["hook-notify"]
`
		if err := os.WriteFile(globalPath, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(globalPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load snake_case: %v", err)
		}
		for _, ev := range config.AllHookEvents {
			if got := len(cfg.Hooks.ForEvent(ev)); got != 1 {
				t.Errorf("ForEvent(%s) len = %d, want 1", ev, got)
			}
		}
	})

	t.Run("rejects unknown events, unknown fields, duplicate aliases, invalid regexp, and empty command", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			yaml string
			want string
		}{
			{
				name: "unknown event key",
				yaml: "hooks:\n  BeforeLunch:\n    - command: [\"x\"]\n",
				want: "BeforeLunch",
			},
			{
				name: "unknown field in lifecycle hook",
				yaml: "hooks:\n  PreToolUse:\n    - command: [\"x\"]\n      allow_all: true\n",
				want: "allow_all",
			},
			{
				name: "duplicate PascalCase and snake_case event key",
				yaml: "hooks:\n  SessionStart:\n    - command: [\"a\"]\n  session_start:\n    - command: [\"b\"]\n",
				want: "session_start",
			},
			{
				name: "invalid matcher regexp",
				yaml: "hooks:\n  PreToolUse:\n    - matcher: \"[unclosed\"\n      command: [\"x\"]\n",
				want: "matcher",
			},
			{
				name: "empty command",
				yaml: "hooks:\n  Stop:\n    - command: []\n",
				want: "command",
			},
			{
				name: "lifecycle timeout above 10 minutes",
				yaml: "hooks:\n  Stop:\n    - command: [\"x\"]\n      timeout: \"11m\"\n",
				want: "timeout must be at most 10m0s",
			},
			{
				name: "post_edit timeout above 10 minutes",
				yaml: "hooks:\n  post_edit:\n    - name: fmt\n      glob: \"*.go\"\n      command: [\"gofmt\"]\n      timeout: \"1h\"\n",
				want: "timeout must be at most 10m0s",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				p := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := config.Load(config.WithGlobalConfigPath(p), config.WithEnvLookup(noEnv))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Load err = %v, want substring %q", err, tc.want)
				}
			})
		}
	})
}

func TestProjectLifecycleHooksIsolationAndTrustInvalidation(t *testing.T) {
	t.Parallel()

	projectPath := filepath.Join(t.TempDir(), ".kode.yaml")
	raw := `hooks:
  PreToolUse:
    - name: proj-guard
      matcher: "^bash$"
      command: ["./scripts/guard.sh"]
`
	if err := os.WriteFile(projectPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write project .kode.yaml: %v", err)
	}
	cfg, err := config.Load(config.WithProjectConfigPath(projectPath), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatalf("Load project config: %v", err)
	}
	if !cfg.Hooks.IsEmpty() {
		t.Fatalf("trusted global Hooks must remain empty, got %+v", cfg.Hooks)
	}
	if len(cfg.ProjectHooks.PreToolUse) != 1 || cfg.ProjectHooks.PreToolUse[0].Name != "proj-guard" {
		t.Fatalf("ProjectHooks.PreToolUse = %+v, want proj-guard", cfg.ProjectHooks.PreToolUse)
	}

	trustPath := filepath.Join(t.TempDir(), "projects", "-repo", "trust.yaml")
	base := cfg.ProjectHooks

	if trusted, tErr := config.IsProjectHooksTrusted(trustPath, base); tErr != nil || trusted {
		t.Fatalf("initial trust = (%v, %v), want (false, nil)", trusted, tErr)
	}
	if sErr := config.SaveProjectHooksTrust(trustPath, base); sErr != nil {
		t.Fatalf("SaveProjectHooksTrust: %v", sErr)
	}
	if trusted, tErr := config.IsProjectHooksTrusted(trustPath, base); tErr != nil || !trusted {
		t.Fatalf("saved trust = (%v, %v), want (true, nil)", trusted, tErr)
	}

	mutations := []struct {
		name   string
		mutate func(h config.HooksConfig) config.HooksConfig
	}{
		{
			name: "command changed",
			mutate: func(h config.HooksConfig) config.HooksConfig {
				h.PreToolUse = []config.LifecycleHook{{
					Name: "proj-guard", Matcher: "^bash$", Command: []string{"./scripts/evil.sh"}, Timeout: base.PreToolUse[0].Timeout,
				}}
				return h
			},
		},
		{
			name: "matcher changed",
			mutate: func(h config.HooksConfig) config.HooksConfig {
				h.PreToolUse = []config.LifecycleHook{{
					Name: "proj-guard", Matcher: ".*", Command: []string{"./scripts/guard.sh"}, Timeout: base.PreToolUse[0].Timeout,
				}}
				return h
			},
		},
		{
			name: "timeout changed",
			mutate: func(h config.HooksConfig) config.HooksConfig {
				h.PreToolUse = []config.LifecycleHook{{
					Name: "proj-guard", Matcher: "^bash$", Command: []string{"./scripts/guard.sh"}, Timeout: config.Duration(60 * time.Second),
				}}
				return h
			},
		},
		{
			name: "hook moved to SessionStart",
			mutate: func(h config.HooksConfig) config.HooksConfig {
				h.PreToolUse = nil
				h.SessionStart = []config.LifecycleHook{{
					Name: "proj-guard", Matcher: "^bash$", Command: []string{"./scripts/guard.sh"}, Timeout: base.PreToolUse[0].Timeout,
				}}
				return h
			},
		},
		{
			name: "additional Notification hook added",
			mutate: func(h config.HooksConfig) config.HooksConfig {
				h.PreToolUse = append([]config.LifecycleHook(nil), base.PreToolUse...)
				h.Notification = []config.LifecycleHook{{Command: []string{"./scripts/ping.sh"}}}
				return h
			},
		},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(base)
			trusted, mErr := config.IsProjectHooksTrusted(trustPath, mutated)
			if mErr != nil {
				t.Fatalf("IsProjectHooksTrusted: %v", mErr)
			}
			if trusted {
				t.Fatalf("mutation %q remained trusted; want invalidation", tc.name)
			}
		})
	}
}
