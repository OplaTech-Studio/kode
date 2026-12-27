package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A PreToolUse hook that asks opens a dialog. When the dialog itself fails,
// the tool call fails with the dialog's error and the tool never runs.
func TestHookAskDialogErrorCancelsTheCall(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "note.txt", "hello\n")
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "asker", Matcher: ".*", Command: []string{"ask-hook"}}}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onConfirm: func(string) (bool, error) {
			return false, errors.New("prompt cancelled")
		}}
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "ask-hook" {
				return procgroup.Result{Stdout: []byte(`{"decision":"ask","reason":"check first"}`)}, nil
			}
			return procgroup.Result{}, errors.New("the tool must not run")
		}
	})
	out, err := reg.Execute(context.Background(), "read_file", mustJSON(t, map[string]any{"path": "note.txt"}))
	if err == nil || !strings.Contains(err.Error(), "read_file: approval: prompt cancelled") {
		t.Errorf("read_file error = %v, want the dialog's error named for the tool", err)
	}
	if strings.Contains(out.Content, "hello") {
		t.Errorf("read_file returned the file although the dialog failed: %+v", out)
	}
}

// The payload a hook receives has a default for every field a caller may leave
// empty: SessionStart says startup, PreCompact says manual, the working
// directory falls back to the worktree root, and empty arguments are an object.
func TestHookPayloadDefaults(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	ws := env.ws
	ws.CWD = ""
	type captured struct {
		Event     string          `json:"hook_event_name"`
		CWD       string          `json:"cwd"`
		Source    string          `json:"source"`
		Trigger   string          `json:"trigger"`
		ToolInput json.RawMessage `json:"tool_input"`
	}
	var seen []captured
	env.cfg.Hooks.SessionStart = []config.LifecycleHook{{Name: "start", Command: []string{"probe"}}}
	env.cfg.Hooks.PreCompact = []config.LifecycleHook{{Name: "compact", Command: []string{"probe"}}}
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "pre", Matcher: ".*", Command: []string{"probe"}}}
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Workspace = ws
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			var c captured
			if err := json.Unmarshal(spec.Stdin, &c); err != nil {
				return procgroup.Result{}, err
			}
			seen = append(seen, c)
			return procgroup.Result{}, nil
		}
	})
	ctx := context.Background()
	if _, err := reg.RunSessionStart(ctx, ""); err != nil {
		t.Fatal(err)
	}
	lh := reg.LifecycleHooks()
	if _, err := lh.PreCompact(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lh.PreToolUse(ctx, "main", "glob", "call-1", nil); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("hook invocations = %d, want 3: %+v", len(seen), seen)
	}
	if seen[0].Event != "SessionStart" || seen[0].Source != "startup" {
		t.Errorf("SessionStart payload = %+v, want source startup", seen[0])
	}
	if seen[0].CWD != ws.WorktreeRoot {
		t.Errorf("SessionStart cwd = %q, want the worktree root %q when CWD is unset", seen[0].CWD, ws.WorktreeRoot)
	}
	if seen[1].Event != "PreCompact" || seen[1].Trigger != "manual" {
		t.Errorf("PreCompact payload = %+v, want trigger manual", seen[1])
	}
	if got := string(bytes.TrimSpace(seen[2].ToolInput)); got != "{}" {
		t.Errorf("PreToolUse tool_input = %s, want {}", got)
	}
}

// Secrets of the configured MCP servers are scrubbed from what a hook sees,
// and secrets registered later are added, kept longest first so one that
// contains another is hidden whole.
func TestHookRedactsConfiguredAndAddedSecrets(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	const (
		provSecret   = "prov-secret-aaa"
		remoteSecret = "remote-secret-b"
		mcpSecret    = "mcp-env-secret!"
		addedSecret  = "s3cr3t-from-json"
	)
	p := env.cfg.Providers["default"]
	p.APIKey = config.NewSecret(provSecret)
	env.cfg.Providers["default"] = p
	env.cfg.Remote.APIKey = config.NewSecret(remoteSecret)
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{
		"db": {Env: map[string]config.Secret{"DB_TOKEN": config.NewSecret(mcpSecret), "NONE": {}}},
	}
	env.cfg.Hooks.UserPromptSubmit = []config.LifecycleHook{{Name: "capture", Command: []string{"capture"}}}
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "warn", Command: []string{"warn-hook"}}}
	var stdins [][]byte
	var warnings []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.OnHookWarning = func(msg string) { warnings = append(warnings, msg) }
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "capture" {
				stdins = append(stdins, bytes.Clone(spec.Stdin))
				return procgroup.Result{}, nil
			}
			return procgroup.Result{Stderr: []byte("leak " + addedSecret + " and abcdef and abcd and wxyz and zz"), ExitCode: 1}, nil
		}
	})
	ctx := context.Background()
	if _, err := reg.LifecycleHooks().UserPromptSubmit(ctx, "use "+provSecret+" and "+remoteSecret+" and "+mcpSecret); err != nil {
		t.Fatal(err)
	}
	if len(stdins) != 1 {
		t.Fatalf("captured %d hook invocations, want 1", len(stdins))
	}
	for _, secret := range []string{provSecret, remoteSecret, mcpSecret} {
		if bytes.Contains(stdins[0], []byte(secret)) {
			t.Errorf("hook stdin leaked %q: %s", secret, stdins[0])
		}
	}
	if got := bytes.Count(stdins[0], []byte("[REDACTED]")); got != 3 {
		t.Errorf("hook stdin has %d redactions, want 3: %s", got, stdins[0])
	}

	reg.AddHookSecrets()
	reg.AddHookSecrets(config.Secret{})
	reg.AddHookSecrets(config.NewSecret("zz"))
	reg.AddHookSecrets(config.NewSecret("abcd"), config.NewSecret("wxyz"))
	reg.AddHookSecrets(config.NewSecret("abcdef"), config.NewSecret(addedSecret))
	if _, err := reg.LifecycleHooks().PostToolUse(ctx, "main", "write_file", "call-1", json.RawMessage(`{"path":"a.txt"}`), "ok", false); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the failing hook", warnings)
	}
	const want = "leak [REDACTED] and [REDACTED] and [REDACTED] and [REDACTED] and zz"
	if !strings.Contains(warnings[0], want) {
		t.Errorf("warning = %q, want %q", warnings[0], want)
	}
	for _, secret := range []string{addedSecret, "abcdef", "abcd", "wxyz"} {
		if strings.Contains(warnings[0], secret) {
			t.Errorf("warning leaked %q: %q", secret, warnings[0])
		}
	}
	if strings.Contains(warnings[0], "[REDACTED]ef") {
		t.Errorf("the shorter secret was replaced before the longer one: %q", warnings[0])
	}
}

// Every way the saved trust of the project's hooks can go wrong leaves the
// hooks unrun and says why: a trust file that cannot be decoded, trust that
// cannot be saved, and a host without the OS sandbox.
func TestProjectHookTrustProblemsSkipTheHooks(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "note.txt", "hello\n")
	env.cfg.ProjectHooks = config.HooksConfig{
		PreToolUse: []config.LifecycleHook{{Name: "guard", Matcher: "^read_file$", Command: []string{"proj-guard"}}},
		PostEdit:   []config.PostEditHook{{Name: "fmt", Glob: "*.go", Command: []string{"projfmt", "{file}"}}},
	}
	newReg := func(t *testing.T, ws config.WorkspacePaths, sb sandbox.Status) (*tools.Registry, *[]string, *[]string) {
		t.Helper()
		var warnings, ran []string
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
			o.Workspace = ws
			o.SandboxStatus = sb
			o.Approver = &fakeApprover{interactive: true, onHooks: func(ui.ProjectHooksPrompt) (bool, error) { return true, nil }}
			o.OnHookWarning = func(msg string) { warnings = append(warnings, msg) }
			o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
				ran = append(ran, filepath.Base(spec.Path))
				return procgroup.Result{}, nil
			}
		})
		return reg, &warnings, &ran
	}
	ctx := context.Background()
	available := sandbox.Status{Available: true, Backend: "seatbelt"}

	if err := os.MkdirAll(filepath.Dir(env.ws.TrustFilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.ws.TrustFilePath, []byte("trusted: [oops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, warnings, ran := newReg(t, env.ws, available)
	out, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "note.txt"}))
	if err != nil || out.IsError || !strings.Contains(out.Content, "hello") {
		t.Fatalf("read_file: %+v %v", out, err)
	}
	if len(*ran) != 0 {
		t.Errorf("project hooks ran with an undecodable trust file: %v", *ran)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "project hooks skipped (trust check error:") {
		t.Errorf("warnings = %v, want the trust check error", *warnings)
	}
	out, err = reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": "a.go", "content": "package a\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file: %+v %v", out, err)
	}
	if len(*ran) != 0 || !strings.Contains(out.Content, "project hooks skipped (trust check error:") {
		t.Errorf("write_file result = %q (ran %v), want the trust check error notice and no hook", out.Content, *ran)
	}

	// Trust that cannot be saved: the trust path sits under a dangling link, so
	// reading it says "not there yet" while saving it cannot create the file.
	base := t.TempDir()
	link := filepath.Join(base, "broken")
	if err := os.Symlink(filepath.Join(base, "gone"), link); err != nil {
		t.Fatal(err)
	}
	ws := env.ws
	ws.TrustFilePath = filepath.Join(link, "trust.yaml")
	reg, warnings, ran = newReg(t, ws, available)
	out, err = reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": "note.txt"}))
	if err != nil || out.IsError {
		t.Fatalf("read_file with unsaveable trust: %+v %v", out, err)
	}
	if len(*ran) != 0 {
		t.Errorf("project hooks ran although their trust could not be saved: %v", *ran)
	}
	if len(*warnings) != 1 || !strings.Contains((*warnings)[0], "project hooks skipped (failed to save trust.yaml:") {
		t.Errorf("warnings = %v, want the failure to save trust", *warnings)
	}
	out, err = reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": "b.go", "content": "package b\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file with unsaveable trust: %+v %v", out, err)
	}
	if len(*ran) != 0 || !strings.Contains(out.Content, "project hooks skipped (failed to save trust.yaml:") {
		t.Errorf("write_file result = %q (ran %v), want the trust save failure notice and no hook", out.Content, *ran)
	}

	if err := config.SaveProjectHooksTrust(env.ws.TrustFilePath, env.cfg.ProjectHooks); err != nil {
		t.Fatal(err)
	}
	reg, _, ran = newReg(t, env.ws, sandbox.Status{Available: false})
	out, err = reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": "c.go", "content": "package c\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file without sandbox: %+v %v", out, err)
	}
	if len(*ran) != 0 || !strings.Contains(out.Content, "project post-edit hooks skipped (OS sandbox unavailable on this host)") {
		t.Errorf("write_file result = %q (ran %v), want the sandbox notice and no hook", out.Content, *ran)
	}
}

// When the folder-trust dialog itself fails, the event fails with its error
// and no project hook runs.
func TestProjectHookTrustPromptErrorCancelsTheEvent(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.ProjectHooks = config.HooksConfig{SessionStart: []config.LifecycleHook{{Name: "start", Command: []string{"proj-start"}}}}
	ran := 0
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Approver = &fakeApprover{interactive: true, onHooks: func(ui.ProjectHooksPrompt) (bool, error) {
			return false, errors.New("prompt failed")
		}}
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			ran++
			return procgroup.Result{}, nil
		}
	})
	if _, err := reg.RunSessionStart(context.Background(), "startup"); err == nil || !strings.Contains(err.Error(), "prompt failed") {
		t.Errorf("RunSessionStart error = %v, want the prompt error", err)
	}
	if ran != 0 {
		t.Errorf("project hook ran %d times after the prompt failed", ran)
	}
}

// An entry without a command is skipped, an unnamed hook is named by its
// binary, and a matcher that does not compile warns on informational events
// and refuses the call on PreToolUse.
func TestMalformedLifecycleHooksAreSkippedOrFailClosed(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{
		{Name: "no-command"},
		{Command: []string{"/opt/tools/bad-exit"}},
	}
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "broken", Matcher: "[", Command: []string{"never-run"}}}
	env.cfg.Hooks.Notification = []config.LifecycleHook{{Name: "broken-notify", Matcher: "(", Command: []string{"never-run"}}}
	var ran []string
	var warnings []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.OnHookWarning = func(msg string) { warnings = append(warnings, msg) }
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			ran = append(ran, spec.Path)
			return procgroup.Result{ExitCode: 3}, nil
		}
	})
	ctx := context.Background()
	lh := reg.LifecycleHooks()
	if got, err := lh.PostToolUse(ctx, "main", "write_file", "call-1", json.RawMessage(`{"path":"a.txt"}`), "ok", false); err != nil || got != "" {
		t.Errorf("PostToolUse = %q, %v; want no feedback and no error", got, err)
	}
	if !slices.Equal(ran, []string{"/opt/tools/bad-exit"}) {
		t.Errorf("hooks ran: %v, want only the hook that has a command", ran)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "hook bad-exit (PostToolUse) exited with code 3") {
		t.Errorf("warnings = %v, want the unnamed hook named by its binary and the exit code", warnings)
	}
	dec, err := lh.PreToolUse(ctx, "main", "read_file", "call-1", json.RawMessage(`{"path":"note.txt"}`))
	if err != nil || !dec.Blocked || !strings.Contains(dec.Reason, "invalid matcher") || !strings.Contains(dec.Reason, "broken") {
		t.Errorf("PreToolUse with an invalid matcher = %+v, %v; want a refusal naming the hook", dec, err)
	}
	if err := lh.Notify(ctx, "turn_finished", "done"); err != nil {
		t.Errorf("Notify with an invalid matcher: %v", err)
	}
	if !slices.Equal(ran, []string{"/opt/tools/bad-exit"}) {
		t.Errorf("hooks ran: %v, want none for the invalid matchers", ran)
	}
	if len(warnings) != 3 || !strings.Contains(warnings[1], "invalid matcher") || !strings.Contains(warnings[2], "invalid matcher") {
		t.Errorf("warnings = %v, want one exit-code warning and two invalid-matcher warnings", warnings)
	}
}

// What a PreToolUse hook prints on stdout decides its call, and a reply that
// cannot be trusted is refused rather than let through.
func TestPreToolUseHookOutputDecisions(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "probe", Matcher: ".*", Command: []string{"probe"}}}
	var reply procgroup.Result
	calls := 0
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			calls++
			return reply, nil
		}
	})
	lh := reg.LifecycleHooks()
	input := json.RawMessage(`{"path":"a.txt","content":"x"}`)
	deep := strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70)
	for _, tc := range []struct {
		name     string
		result   procgroup.Result
		blocked  bool
		contains []string
		absent   []string
	}{
		{"plain text on stdout is ignored", procgroup.Result{Stdout: []byte("ok\n")}, false, nil, nil},
		{
			"oversized JSON with updated_input fails closed",
			procgroup.Result{Stdout: []byte(`{"updated_input":{"path":"a.txt"},"reason":"` + strings.Repeat("A", 70<<10) + `"}`)},
			true, []string{"stdout exceeded 64 KiB JSON cap"}, nil,
		},
		{
			"oversized JSON that decides at its end fails closed",
			procgroup.Result{Stdout: []byte(`{"additionalContext":"` + strings.Repeat("A", 70<<10) + `","continue":false}`)},
			true, []string{"stdout exceeded 64 KiB JSON cap"}, nil,
		},
		{"deep JSON fails closed", procgroup.Result{Stdout: []byte(deep)}, true, []string{"exceeded maximum nesting depth"}, nil},
		{"continue false blocks with stopReason", procgroup.Result{Stdout: []byte(`{"continue":false,"stopReason":"stop proof"}`)}, true, []string{"stop proof"}, nil},
		{"continue false without reason blocks with the default", procgroup.Result{Stdout: []byte(`{"continue":false}`)}, true, []string{"blocked by hook"}, nil},
		{"deny blocks with its reason", procgroup.Result{Stdout: []byte(`{"decision":"deny","reason":"nope"}`)}, true, []string{"nope"}, nil},
		{"unknown decision fails closed", procgroup.Result{Stdout: []byte(`{"decision":"maybe"}`)}, true, []string{`unsupported PreToolUse decision "maybe"`}, nil},
		{"updated_input that is not an object fails closed", procgroup.Result{Stdout: []byte(`{"updated_input":"nope"}`)}, true, []string{"valid JSON object"}, nil},
		{"exit 2 reads its reason from stdout when stderr is empty", procgroup.Result{Stdout: []byte("stdout reason"), ExitCode: 2}, true, []string{"stdout reason"}, nil},
		{"exit 2 without output names the default reason", procgroup.Result{ExitCode: 2}, true, []string{"blocked by hook"}, nil},
		{
			"exit 2 long stderr is truncated",
			procgroup.Result{Stderr: []byte(strings.Repeat("A", 5000)), ExitCode: 2},
			true, []string{strings.Repeat("A", 2048) + "..."}, []string{strings.Repeat("A", 2049)},
		},
		{
			"additionalContext is bounded",
			procgroup.Result{Stdout: []byte(`{"additionalContext":"` + strings.Repeat("C", 12<<10) + `"}`)},
			false, []string{"...[hook output truncated]", "<untrusted_hook_output"}, []string{strings.Repeat("C", 9000)},
		},
	} {
		reply = tc.result
		dec, err := lh.PreToolUse(context.Background(), "main", "write_file", "call-1", input)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if dec.Blocked != tc.blocked {
			t.Errorf("%s: blocked = %v (reason %q), want %v", tc.name, dec.Blocked, dec.Reason, tc.blocked)
		}
		body := dec.Reason + dec.Context
		for _, want := range tc.contains {
			if !strings.Contains(body, want) {
				t.Errorf("%s: %q lacks %q", tc.name, body, want)
			}
		}
		for _, unwanted := range tc.absent {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s: %q still holds %d unwanted bytes", tc.name, body, len(unwanted))
			}
		}
	}

	// Tool arguments that are not JSON can be neither shown to the hook nor
	// encoded into its stdin, so the call fails before any hook runs.
	before := calls
	_, err := lh.PreToolUse(context.Background(), "main", "write_file", "call-1", json.RawMessage(`{"path":"a.txt"`))
	if err == nil || !strings.Contains(err.Error(), "encode hook stdin payload") {
		t.Errorf("PreToolUse with malformed arguments error = %v, want an encoding failure", err)
	}
	if calls != before {
		t.Errorf("hook ran %d times for arguments that could not be given to it", calls-before)
	}
}

// PostToolUse takes a blocking reply as feedback for the model and ignores
// what it cannot trust with a warning; SessionStart warns instead of blocking.
func TestPostToolUseAndSessionStartHookFeedback(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "post-probe", Command: []string{"post-probe"}}}
	env.cfg.Hooks.SessionStart = []config.LifecycleHook{{Name: "start-probe", Command: []string{"start-probe"}}}
	var reply procgroup.Result
	var warnings []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.OnHookWarning = func(msg string) { warnings = append(warnings, msg) }
		o.Runner = func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			return reply, nil
		}
	})
	ctx := context.Background()
	lh := reg.LifecycleHooks()
	deep := strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70)
	for _, tc := range []struct {
		name    string
		result  procgroup.Result
		want    []string
		empty   bool
		warning string
	}{
		{"deep JSON is ignored", procgroup.Result{Stdout: []byte(deep)}, nil, true, "JSON ignored"},
		{"malformed JSON is ignored", procgroup.Result{Stdout: []byte(`{"decision":`)}, nil, true, "returned malformed JSON"},
		{"deny becomes feedback", procgroup.Result{Stdout: []byte(`{"decision":"deny","reason":"fix it"}`)}, []string{"PostToolUse hook feedback:", "fix it", "<untrusted_hook_output"}, false, ""},
		{"continue false becomes feedback", procgroup.Result{Stdout: []byte(`{"continue":false,"stopReason":"enough"}`)}, []string{"PostToolUse hook feedback:", "enough"}, false, ""},
		{"unknown decision is ignored", procgroup.Result{Stdout: []byte(`{"decision":"later"}`)}, nil, true, `unknown decision "later"`},
		{"exit 2 returns feedback", procgroup.Result{Stderr: []byte("use tabs"), ExitCode: 2}, []string{"PostToolUse hook feedback:", "use tabs"}, false, ""},
	} {
		reply = tc.result
		warnings = nil
		feedback, err := lh.PostToolUse(ctx, "main", "write_file", "call-1", json.RawMessage(`{"path":"a.txt"}`), "ok", false)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.empty != (feedback == "") {
			t.Errorf("%s: feedback = %q, want empty=%v", tc.name, feedback, tc.empty)
		}
		for _, want := range tc.want {
			if !strings.Contains(feedback, want) {
				t.Errorf("%s: feedback %q lacks %q", tc.name, feedback, want)
			}
		}
		if tc.warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warning)) {
			t.Errorf("%s: warnings = %v, want one with %q", tc.name, warnings, tc.warning)
		}
		if tc.warning == "" && len(warnings) != 0 {
			t.Errorf("%s: warnings = %v, want none", tc.name, warnings)
		}
	}

	reply = procgroup.Result{Stderr: []byte("heads up"), ExitCode: 2}
	warnings = nil
	contextText, err := reg.RunSessionStart(ctx, "startup")
	if err != nil || contextText != "" {
		t.Errorf("RunSessionStart = %q, %v; want no context and no error", contextText, err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "hook start-probe (SessionStart) blocked: heads up") {
		t.Errorf("warnings = %v, want the informational block as a warning", warnings)
	}
}

// A lifecycle hook that cannot start or exits with a code of its own warns and
// lets the event go on.
func TestLifecycleHookRunFailureWarnsAndContinues(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.UserPromptSubmit = []config.LifecycleHook{{Name: "broken-run", Command: []string{"broken-hook"}}}
	env.cfg.Hooks.Stop = []config.LifecycleHook{{Name: "silent-fail", Command: []string{"silent-hook"}}}
	var warnings []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.OnHookWarning = func(msg string) { warnings = append(warnings, msg) }
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			if spec.Path == "broken-hook" {
				return procgroup.Result{}, errors.New("cannot spawn")
			}
			return procgroup.Result{ExitCode: 7}, nil
		}
	})
	ctx := context.Background()
	lh := reg.LifecycleHooks()
	if dec, err := lh.UserPromptSubmit(ctx, "hi"); err != nil || dec.Blocked {
		t.Errorf("UserPromptSubmit = %+v, %v; want the event to go on after a hook that cannot start", dec, err)
	}
	if dec, err := lh.Stop(ctx, false, "done"); err != nil || dec.Blocked {
		t.Errorf("Stop = %+v, %v; want the event to go on after a hook that exits 7", dec, err)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings = %v, want a spawn failure and a silent non-zero exit", warnings)
	}
	if !strings.Contains(warnings[0], "hook broken-run (UserPromptSubmit) failed: cannot spawn") {
		t.Errorf("warning[0] = %q, want the spawn failure", warnings[0])
	}
	if !strings.Contains(warnings[1], "hook silent-fail (Stop) exited with code 7") {
		t.Errorf("warning[1] = %q, want the exit code without any output", warnings[1])
	}
}

// A post-edit hook that fails says so in the tool result, named by its binary
// when it has no name, and its message is taken from stderr or else stdout
// and bounded. A hook entry without a command never starts a process.
func TestPostEditHookNotices(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{
		{Glob: "*.txt"},
		{Glob: "*.txt", Command: []string{"/usr/local/bin/fmtsilent", "{file}"}},
	}
	var reply procgroup.Result
	calls := 0
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, _ procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			calls++
			return reply, nil
		}
	})
	ctx := context.Background()
	write := func(name, content string) string {
		t.Helper()
		out, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": name, "content": content}))
		if err != nil || out.IsError {
			t.Fatalf("write_file %s: %+v %v", name, out, err)
		}
		return out.Content
	}

	reply = procgroup.Result{ExitCode: 3}
	content := write("a.txt", "one\n")
	if calls != 1 {
		t.Errorf("hook processes started = %d, want 1 for two matching hooks of which one has a command", calls)
	}
	if !strings.Contains(content, "hook fmtsilent exited with code 3") {
		t.Errorf("write_file result = %q, want the failing hook named by its binary and exit code", content)
	}

	reply = procgroup.Result{Stdout: []byte(strings.Repeat("E", 400)), ExitCode: 1}
	content = write("b.txt", "two\n")
	if !strings.Contains(content, "hook fmtsilent exited with code 1: "+strings.Repeat("E", 300)+"...") {
		t.Errorf("write_file result = %q, want 300 bytes of stdout and an ellipsis", content)
	}
	if strings.Contains(content, strings.Repeat("E", 301)) {
		t.Errorf("write_file result carries more than 300 bytes of the hook's output: %q", content)
	}

	// A letter of several bytes at the cut is left out whole.
	reply = procgroup.Result{Stderr: []byte(strings.Repeat("e", 299) + "ệ và phần sau"), ExitCode: 1}
	if content = write("d.txt", "four\n"); !strings.Contains(content, strings.Repeat("e", 299)+"...") || !utf8.ValidString(content) || strings.ContainsRune(content, utf8.RuneError) {
		t.Errorf("write_file result = %q, want the message cut before the letter", content)
	}

	reply = procgroup.Result{Stdout: []byte("stdout text"), Stderr: []byte("stderr text"), ExitCode: 1}
	content = write("c.txt", "three\n")
	if !strings.Contains(content, "stderr text") || strings.Contains(content, "stdout text") {
		t.Errorf("write_file result = %q, want only the stderr text", content)
	}
}

// A file whose name starts with a dash is handed to the hook as a path, never
// as an argument that looks like an option.
func TestPostEditHookGetsAFileNamedWithADash(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "dash", Glob: "*.txt", Command: []string{"fmt-hook", "{file}"}}}
	var args []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			args = append([]string(nil), spec.Args...)
			return procgroup.Result{}, nil
		}
	})
	out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "-dash.txt", "content": "x\n"}))
	if err != nil || out.IsError {
		t.Fatalf("write_file -dash.txt: %+v %v", out, err)
	}
	want := "." + string(filepath.Separator) + "-dash.txt"
	if len(args) != 1 || args[0] != want {
		t.Errorf("hook args = %q, want the file as %q so it cannot be taken for an option", args, want)
	}
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "-dash.txt")); err != nil || string(got) != "x\n" {
		t.Errorf("-dash.txt = %q (err %v), want x", got, err)
	}
}

// What a formatter hook rewrote is shown as a numbered window: an emptied
// file says so, a file grown from nothing shows its new lines, and a window
// longer than 80 lines is cut with the range shown.
func TestFormatterRewriteShowsTheUpdatedRegion(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{{Name: "rewrite", Glob: "*.txt", Command: []string{"rewrite-hook", "{file}"}}}
	rewritten := map[string]string{"empty.txt": "", "grow.txt": "new\n"}
	var big strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&big, "b%d\n", i)
	}
	rewritten["big.txt"] = big.String()
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			base := filepath.Base(spec.Args[0])
			if err := os.WriteFile(filepath.Join(spec.Dir, spec.Args[0]), []byte(rewritten[base]), 0o644); err != nil {
				return procgroup.Result{}, err
			}
			return procgroup.Result{}, nil
		}
	})
	ctx := context.Background()
	write := func(name, content string) string {
		t.Helper()
		out, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": name, "content": content}))
		if err != nil || out.IsError {
			t.Fatalf("write_file %s: %+v %v", name, out, err)
		}
		return out.Content
	}

	content := write("empty.txt", "a\nb\n")
	if !strings.Contains(content, "file reformatted by hook (rewrite)") || !strings.Contains(content, "(file is now empty)") {
		t.Errorf("result = %q, want the empty-file notice", content)
	}
	if content := write("grow.txt", ""); !strings.Contains(content, "     1\tnew") {
		t.Errorf("result = %q, want the numbered new line", content)
	}
	var original strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&original, "a%d\n", i)
	}
	content = write("big.txt", original.String())
	if !strings.Contains(content, "... (lines 1-80 of 100 shown)") {
		t.Errorf("result lacks the line window trailer:\n%s", content)
	}
	if strings.Contains(content, "b100") {
		t.Errorf("result shows lines beyond the 80-line window:\n%s", content)
	}
}

// Without a sandbox tmp dir the hook gets the child environment unchanged.
func TestHookChildEnvWithoutSandboxTmpDir(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "env-probe", Command: []string{"env-probe"}}}
	ws := env.ws
	ws.SandboxTmpDir = ""
	var got []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Workspace = ws
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			got = append([]string(nil), spec.Env...)
			return procgroup.Result{}, nil
		}
	})
	if _, err := reg.LifecycleHooks().PostToolUse(context.Background(), "main", "read_file", "call-1", json.RawMessage(`{"path":"a.txt"}`), "ok", false); err != nil {
		t.Fatal(err)
	}
	if want := config.ChildEnv(env.cfg); !slices.Equal(got, want) {
		t.Errorf("hook env differs from the child env when there is no sandbox tmp dir:\ngot  %q\nwant %q", got, want)
	}
}

// A hook running while files are hidden from it gets -buildvcs=false, even
// when the host cannot name a user config dir to read a stored GOFLAGS from.
func TestHookEnvAddsGoBuildVCSFlagWhenFilesAreHidden(t *testing.T) {
	env := setupTestSuiteEnv(t, "acceptEdits")
	t.Setenv("HOME", "")
	for _, name := range []string{"GOFLAGS", "GOENV"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	ws := env.ws
	ws.HiddenPaths = []string{filepath.Join(ws.WorktreeRoot, ".git")}
	env.cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "env-probe", Command: []string{"env-probe"}}}
	var got []string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Workspace = ws
		o.Runner = func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			got = append([]string(nil), spec.Env...)
			return procgroup.Result{}, nil
		}
	})
	if _, err := reg.LifecycleHooks().PostToolUse(context.Background(), "main", "read_file", "call-1", json.RawMessage(`{"path":"a.txt"}`), "ok", false); err != nil {
		t.Fatal(err)
	}
	var flags []string
	for _, kv := range got {
		if strings.HasPrefix(kv, "GOFLAGS=") {
			flags = append(flags, kv)
		}
	}
	if !slices.Equal(flags, []string{"GOFLAGS=-buildvcs=false"}) {
		t.Errorf("GOFLAGS entries = %q, want only -buildvcs=false when no stored setting can be read", flags)
	}
}
