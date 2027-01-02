package main

import (
	"context"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestContinueResumesTheLatestSession(t *testing.T) {
	t.Parallel()
	for _, flags := range [][]string{{"-c"}, {"--continue"}, {"-c", "-p", "go on"}} {
		if opts, err := parseFlags(flags); err != nil || opts.ResumeSession != "latest" {
			t.Errorf("%q resumes %q, %v", flags, opts.ResumeSession, err)
		}
	}
}

func TestParseFlags(t *testing.T) {
	t.Parallel()

	t.Run("parses supported CLI flags", func(t *testing.T) {
		t.Parallel()
		opts, err := parseFlags([]string{"--cwd", "/tmp/work", "--model", "gpt-4.1", "-p", "fix bug"})
		if err != nil {
			t.Fatalf("parseFlags: %v", err)
		}
		if opts.CWD != "/tmp/work" || opts.ModelOverride != "gpt-4.1" || opts.PrintPrompt != "fix bug" {
			t.Errorf("unexpected opts: %+v", opts)
		}
	})

	t.Run("collects headless permission flags", func(t *testing.T) {
		t.Parallel()
		opts, err := parseFlags([]string{"--permission-mode", "acceptEdits", "--allow", "go test", "--allow", "make  build", "-p", "fix"})
		if err != nil {
			t.Fatalf("parseFlags: %v", err)
		}
		if opts.PermissionMode != "acceptEdits" || !slices.Equal(opts.Allow, []string{"go test", "make build"}) {
			t.Errorf("unexpected opts: %+v", opts)
		}
	})

	t.Run("rejects unknown permission mode and empty allow", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{{"--permission-mode", "yolo"}, {"--allow", "  "}} {
			if _, err := parseFlags(args); err == nil {
				t.Errorf("parseFlags(%q) accepted", args)
			}
		}
	})

	t.Run("rejects duplicate --doctor CLI flag", func(t *testing.T) {
		t.Parallel()
		if _, err := parseFlags([]string{"--doctor"}); err == nil {
			t.Fatalf("expected --doctor flag to be rejected because /doctor lives only in slash commands")
		}
	})

	t.Run("a plain prompt opens the session, -p answers once", func(t *testing.T) {
		t.Parallel()
		opts, err := parseFlags([]string{"explain", "main.go"})
		if err != nil || opts.InitialPrompt != "explain main.go" || opts.PrintPrompt != "" {
			t.Fatalf("kode \"prompt\" = (%+v, %v), want an interactive first message", opts, err)
		}
		opts, err = parseFlags([]string{"-p", "fix", "the", "bug"})
		if err != nil || opts.PrintPrompt != "fix the bug" || opts.InitialPrompt != "" {
			t.Fatalf("kode -p fix the bug = (%+v, %v), want every word in the one-shot prompt", opts, err)
		}
	})

	t.Run("parses bare --resume and --resume with selector", func(t *testing.T) {
		t.Parallel()
		bare, err := parseFlags([]string{"--resume"})
		if err != nil || bare.ResumeSession != resumeByChoice || bare.PrintPrompt != "" {
			t.Fatalf("bare --resume = (%+v, %v), want the list of sessions", bare, err)
		}
		withPrint, err := parseFlags([]string{"--resume", "-p", "continue"})
		if err != nil || withPrint.resumeUnasked() != "latest" || withPrint.PrintPrompt != "continue" {
			t.Fatalf("--resume -p = (%+v, %v), want ResumeSession=latest PrintPrompt=continue", withPrint, err)
		}
		withID, err := parseFlags([]string{"--resume", "01a278d2"})
		if err != nil || withID.ResumeSession != "01a278d2" || withID.PrintPrompt != "" {
			t.Fatalf("--resume <id> = (%+v, %v), want ResumeSession=01a278d2", withID, err)
		}
	})

	t.Run("parses kode init subcommand", func(t *testing.T) {
		t.Parallel()
		opts, err := parseFlags([]string{"init", "--cwd", "/tmp/work"})
		if err != nil || !opts.RunInit || opts.CWD != "/tmp/work" {
			t.Fatalf("kode init = (%+v, %v), want RunInit=true CWD=/tmp/work", opts, err)
		}
		if _, err := parseFlags([]string{"init", "-p", "hello"}); err == nil {
			t.Fatalf("expected kode init -p to be rejected")
		}
	})

	t.Run("parses and validates --output-format", func(t *testing.T) {
		t.Parallel()
		for _, format := range []string{"text", "json", "stream-json"} {
			opts, err := parseFlags([]string{"--output-format", format, "-p", "check"})
			if err != nil || opts.OutputFormat != format || opts.PrintPrompt != "check" {
				t.Fatalf("parseFlags(--output-format %s) = (%+v, %v)", format, opts, err)
			}
		}
		for _, bad := range [][]string{
			{"--output-format", "yaml", "-p", "check"},
			{"--output-format", "json"},
			{"--output-format", "stream-json", "interactive prompt"},
			{"--output-format", "json", "-p", "   "},
			{"init", "--output-format", "json"},
		} {
			if _, err := parseFlags(bad); err == nil {
				t.Errorf("parseFlags(%q) accepted, want error", bad)
			}
		}
	})
}

func TestAWrongOptionIsExplained(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		"-p":            "-p/--print needs a prompt; -p - reads it from standard input",
		"--print":       "-p/--print needs a prompt; -p - reads it from standard input",
		"--model":       "--model needs a value; kode --help tells which",
		"--helpp":       "there is no option --helpp; did you mean --help?",
		"-x":            "there is no option -x; kode --help lists them",
		"--max-steps=x": `invalid value "x" for --max-steps: want a number`,
	} {
		if _, err := parseFlags([]string{args}); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %s", args, err, want)
		}
	}
	// What kode --help says of kode web is where the help of that is.
	for arg, want := range map[string]string{
		"--listen": "--listen needs a value; kode web --help tells which",
		"--port":   "there is no option --port; kode web --help lists them",
	} {
		if _, _, err := parseWebCommand([]string{"web", arg}); err == nil || err.Error() != want {
			t.Errorf("kode web %s: %v, want %s", arg, err, want)
		}
	}
}

func TestPrintUsageListsPermissionFlags(t *testing.T) {
	t.Parallel()

	var out strings.Builder
	printUsage(&out)
	for _, want := range []string{
		"--output-format",
		"stream-json",
		"--resume",
		"--permission-mode",
		"--allow",
		"--tools",
		"never saved",
		"sent as\nits first message",
		"Exit codes:",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "--allowed-tools") {
		t.Errorf("usage still advertises deprecated --allowed-tools:\n%s", out.String())
	}
}

func TestTermSafeEscapesControlCharacters(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"plain text\nnext\tcol":     "plain text\nnext\tcol",
		"dự án":                     "dự án",
		"gpt\x1b]52;c;Y3VybA==\x07": `gpt\x1b]52;c;Y3VybA==\x07`,
		"fake\roverwrite":           `fake\x0doverwrite`,
		"c1 \u009b csi":             `c1 \x9b csi`,
		"bad utf8 \x9b":             "bad utf8 �",
	} {
		if got := termSafe(in); got != want {
			t.Errorf("termSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHangupEndsTheSessionLikeTerminate(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), endSignals...)
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("SIGHUP did not cancel the session context")
	}
}

func TestParseFlagsStepCap(t *testing.T) {
	t.Parallel()
	opts, err := parseFlags([]string{"--max-steps", "25", "-p", "fix"})
	if err != nil || opts.MaxSteps != 25 {
		t.Fatalf("parseFlags: opts %+v, err %v; want MaxSteps 25", opts, err)
	}
	if opts, err := parseFlags([]string{"-p", "fix"}); err != nil || opts.MaxSteps != 0 {
		t.Errorf("default: opts %+v, err %v; want MaxSteps 0", opts, err)
	}
	if _, err := parseFlags([]string{"--max-steps", "-1"}); err == nil {
		t.Error("parseFlags accepted a negative --max-steps")
	}
	for _, args := range [][]string{
		{"--tools", "raed_file"},
		{"--tools", ""},
		{"--allowed-tools", "raed_file"},
		{"--disallowed-tools", "bsah"},
		{"--disallowed-tools", ""},
		{"--tools", "read_file", "--allowed-tools", "grep"},
		{"--bg", "--tools", "Read", "fix it", "--allowed-tools", "Grep"},
	} {
		if _, err := parseFlags(args); err == nil {
			t.Errorf("parseFlags accepted %q", args)
		}
	}
}

func TestToolsFlagParsesClaudeCodeNamesAndBackground(t *testing.T) {
	t.Parallel()
	opts, err := parseFlags([]string{"--tools", "Read,Edit", "--tools", "Bash", "-p", "fix"})
	if err != nil {
		t.Fatalf("parseFlags(--tools): %v", err)
	}
	if want := []string{"read_file", "edit_file", "bash"}; !slices.Equal(opts.AllowedTools, want) || opts.AllowedToolsDeprecated {
		t.Errorf("opts = (%v, deprecated=%v), want (%v, false)", opts.AllowedTools, opts.AllowedToolsDeprecated, want)
	}

	bgBefore, err := parseFlags([]string{"--bg", "--tools", "Read,Grep", "check code"})
	if err != nil || !slices.Equal(bgBefore.AllowedTools, []string{"read_file", "grep"}) {
		t.Fatalf("--bg before prompt: opts %v, err %v", bgBefore.AllowedTools, err)
	}
	bgAfter, err := parseFlags([]string{"--bg", "check code", "--tools", "Read,Grep"})
	if err != nil || !slices.Equal(bgAfter.AllowedTools, []string{"read_file", "grep"}) {
		t.Fatalf("--bg after prompt: opts %v, err %v", bgAfter.AllowedTools, err)
	}

	legacy, err := parseFlags([]string{"--allowed-tools", "Read,Bash", "-p", "fix"})
	if err != nil {
		t.Fatalf("parseFlags(--allowed-tools): %v", err)
	}
	if want := []string{"read_file", "bash"}; !slices.Equal(legacy.AllowedTools, want) || !legacy.AllowedToolsDeprecated {
		t.Errorf("legacy opts = (%v, deprecated=%v), want (%v, true)", legacy.AllowedTools, legacy.AllowedToolsDeprecated, want)
	}
}
