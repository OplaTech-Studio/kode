package ui_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTermSafeAndStyles(t *testing.T) {
	t.Parallel()

	t.Run("escapes OSC52 ESC CR and C1 controls while keeping tabs newlines and Vietnamese UTF-8", func(t *testing.T) {
		t.Parallel()
		attack := "line1\tok\nXin chào\rFORGED\x1b]52;c;ZXZpbA==\x07\u009b2J"
		got := ui.TermSafe(attack)

		if strings.ContainsRune(got, '\x1b') || strings.ContainsRune(got, '\r') || strings.ContainsRune(got, '\x07') || strings.ContainsRune(got, '\u009b') {
			t.Fatalf("TermSafe left raw control character in %q", got)
		}
		for _, want := range []string{"line1\tok\nXin chào", `\x0dFORGED`, `\x1b]52;c;ZXZpbA==\x07`, `\x9b2J`} {
			if !strings.Contains(got, want) {
				t.Errorf("expected %q inside %q", want, got)
			}
		}
	})

	t.Run("NoColor omits ANSI SGR codes while colored styles still sanitize untrusted payload", func(t *testing.T) {
		t.Parallel()
		plainStyles := ui.NewStyles(true)
		if got := plainStyles.Dim("status \x1b[31mred"); got != `status \x1b[31mred` {
			t.Errorf("NoColor Dim = %q", got)
		}

		colorStyles := ui.NewStyles(false)
		styled := colorStyles.Dim("ok\x1b]52;c;x\x07")
		if !strings.HasPrefix(styled, "\x1b[2m") || !strings.HasSuffix(styled, "\x1b[0m") {
			t.Errorf("expected trusted dim SGR wrapper, got %q", styled)
		}
		if strings.Contains(styled, "\x1b]52") {
			t.Errorf("untrusted OSC sequence leaked inside styled string: %q", styled)
		}
	})
}

func TestClipOneLine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, in string
		max      int
		want     string
	}{
		{"folds line breaks and tabs", "a\r\n\tb  c\n", 0, "a b c"},
		{"trims the ends", "  title  ", 0, "title"},
		{"escapes controls", "x\x1b[31my", 0, `x\x1b[31my`},
		{"keeps other unicode spaces", "a\u00a0b", 0, "a\u00a0b"},
		{"fits exactly", "tiếng", 5, "tiếng"},
		{"cuts with ellipsis inside the budget", "tiếng việt", 5, "tiến…"},
		{"no limit when max is zero", "abcdef", 0, "abcdef"},
		{"leaves out an escape that does not fit", "a\x1bb", 5, "a…"},
		{"keeps an escape that fits", "\x1b[31mred\u202e", 6, `\x1b[…`},
		{"shows a control character at the start", "\v\x1b[31mred", 6, `\x0b…`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ui.ClipOneLine(tc.in, tc.max); got != tc.want {
				t.Errorf("ClipOneLine(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

func TestStreamRendererPreservesSplitMultiByteUTF8AndSanitizesControls(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))

	payload := "Xin chào tiếng Việt ắ — ổn\x1b]52;c;pwn\x07"
	stream := r.BeginStream()
	// Feed 1 byte at a time so every 2-byte and 3-byte UTF-8 rune is split across chunks.
	for i := 0; i < len(payload); i++ {
		if err := stream.WriteText(payload[i : i+1]); err != nil {
			t.Fatalf("WriteText byte %d: %v", i, err)
		}
	}
	if err := stream.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	got := buf.String()
	if strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("split multi-byte UTF-8 corrupted into U+FFFD: %q", got)
	}
	want := "Xin chào tiếng Việt ắ — ổn\\x1b]52;c;pwn\\x07\n"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestRendererTurnFooterFormatting(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := ui.NewRenderer(&buf, ui.NewStyles(true))
	before := llm.UsageSummary{Turns: 3, InputTokens: 1000, CachedInputTokens: 900, OutputTokens: 50, TotalCostUSD: 0.01, HasCostUSD: true}
	after := llm.UsageSummary{Turns: 5, InputTokens: 3410, CachedInputTokens: 2790, OutputTokens: 265, TotalCostUSD: 0.0355, HasCostUSD: true,
		StreamedTokens: 200, StreamTime: 4 * time.Second}
	r.TurnFooter(after.Since(before), 83*time.Second, 2)

	got := strings.TrimSpace(buf.String())
	if want := "in 2.4k (78% cached) · out 215 · 50 tok/s · $0.0255 · 1m23s · ctx 2%"; got != want {
		t.Errorf("footer %q, want %q", got, want)
	}
}

func TestTermSafeEscapesBidiControls(t *testing.T) {
	t.Parallel()

	// Trojan Source: U+202E reverses what follows, so an approval prompt could
	// show "rm -rf ~" as something harmless. Every bidi override and isolate is
	// shown as an escape, in plain output and in streamed output alike.
	attack := "ls \u202e~ fr- mr\u202c; echo \u2066x\u2069 \u200f"
	got := ui.TermSafe(attack)
	for _, r := range []rune{'\u202e', '\u202c', '\u2066', '\u2069', '\u200f'} {
		if strings.ContainsRune(got, r) {
			t.Errorf("TermSafe left %U in %q", r, got)
		}
	}
	if !strings.Contains(got, "\\u202e") {
		t.Errorf("TermSafe = %q, want the override shown as \\u202e", got)
	}

	var out bytes.Buffer
	stream := ui.NewRenderer(&out, ui.NewStyles(true)).BeginStream()
	if err := stream.WriteText(attack); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if err := stream.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if strings.ContainsRune(out.String(), '\u202e') {
		t.Errorf("streamed output kept U+202E: %q", out.String())
	}
}

func TestTranscriptReprintsRestoredConversationCompactly(t *testing.T) {
	t.Parallel()

	label := func(name, args string) string { return name + ": " + args }
	render := func(history []llm.Message, label func(name, args string) string) string {
		var out bytes.Buffer
		ui.NewRenderer(&out, ui.NewStyles(true)).Transcript(history, label)
		return out.String()
	}

	t.Run("prompts, answers and tool calls without tool output", func(t *testing.T) {
		t.Parallel()
		got := render([]llm.Message{
			{Role: llm.RoleUser, Content: "fix the bug\nin parser.go"},
			{Role: llm.RoleAssistant, Content: "Reading it.", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_file", Arguments: "parser.go"}}},
			{Role: llm.RoleTool, ToolCallID: "c1", Content: "SECRET FULL TOOL OUTPUT"},
			{Role: llm.RoleAssistant, Content: "Fixed \x1b[31mit\u202e."},
		}, label)
		want := "> fix the bug\n  in parser.go\n\n" +
			"⏺ Reading it.\n\n" +
			"⏺ Read(parser.go)\n\n" +
			`⏺ Fixed \x1b[31mit\u202e.` + "\n"
		if got != want {
			t.Fatalf("transcript:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("keeps the last turns and counts the rest", func(t *testing.T) {
		t.Parallel()
		var history []llm.Message
		for i := range 25 {
			history = append(history,
				llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("prompt %02d", i)},
				llm.Message{Role: llm.RoleAssistant, Content: fmt.Sprintf("answer %02d", i)},
			)
		}
		got := render(history, nil)
		if !strings.HasPrefix(got, "  … 10 earlier messages\n\n> prompt 05\n\n⏺ answer 05\n\n> prompt 06\n") {
			t.Fatalf("want 20 turns after a count of 10 earlier messages, got:\n%s", got)
		}
		if strings.Contains(got, "prompt 04") || !strings.HasSuffix(got, "⏺ answer 24\n") {
			t.Fatalf("wrong window:\n%s", got)
		}
	})

	t.Run("long messages stay whole and a nil label falls back to the tool name", func(t *testing.T) {
		t.Parallel()
		long := strings.TrimSuffix(strings.Repeat("line\n", 30), "\n")
		got := render([]llm.Message{
			{Role: llm.RoleUser, Content: ui.BashRun{Command: "seq 30", Stdout: long}.ContextBlock() + "\n\ngo\n" + long},
			{Role: llm.RoleAssistant, Content: long, ToolCalls: []llm.ToolCall{{Name: "grep", Arguments: `{"pattern":"x"}`}}},
		}, nil)
		if strings.Count(got, "line\n") != 90 || strings.Contains(got, "more lines") {
			t.Fatalf("a part of a message is nowhere to be seen:\n%s", got)
		}
		if !strings.HasSuffix(got, "⏺ Search\n") {
			t.Fatalf("tool call line missing:\n%s", got)
		}
	})
}
