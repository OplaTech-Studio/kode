package ui_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestTranscriptRendersLikeTheLiveConversation(t *testing.T) {
	t.Parallel()

	history := []llm.Message{
		{Role: llm.RoleUser, Content: "fix it"},
		{Role: llm.RoleAssistant, Content: "## Plan\r\n\r\nUse **bold** and `code`.\r\n```go\r\nx := 1\r\n```", ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "edit_file", Arguments: "a.go"},
			{ID: "c2", Name: "bash", Arguments: "go test"},
			{ID: "c3", Name: "bash", Arguments: "rm -rf x"},
			{ID: "c4", Name: "read_file", Arguments: "b.go"},
			{ID: "c5", Name: "ask_user", Arguments: "which"},
		}},
		{Role: llm.RoleTool, ToolCallID: "c5", Content: "user cancelled the question dialog without answering; pause", IsError: true},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "edit_file a.go: old_text not found in file", IsError: true},
		{Role: llm.RoleTool, ToolCallID: "c2", Content: "exit code 1\nFAIL", IsError: true},
		{Role: llm.RoleTool, ToolCallID: "c3", Content: "command was not approved", IsError: true},
		{Role: llm.RoleTool, ToolCallID: "c4", Content: "package b // was not approved"},
		{Role: llm.RoleUser, Content: "thanks"},
		{Role: llm.RoleAssistant, Content: "Done."},
	}
	label := func(name, args string) string { return name + " " + args }

	var plain bytes.Buffer
	r := ui.NewRenderer(&plain, ui.NewStyles(true))
	r.SetInteractive(func() int { return 60 })
	r.Transcript(history, label)
	got := plain.String()
	want := strings.Join([]string{
		"> fix it",
		"",
		"⏺ Plan",
		"",
		"  Use bold and code.",
		"",
		"  x := 1",
		"",
		"⏺ Update(a.go)",
		"  ⎿  Error: the text to replace is not in a.go",
		"",
		"⏺ Bash(go test)",
		"  ⎿  Error: exit code 1",
		"",
		"⏺ Bash(rm -rf x)",
		"  ⎿  Declined",
		"",
		"⏺ Read(b.go)",
		"",
		"⏺ Question(which)",
		"  ⎿  Not answered",
		"",
		"> thanks",
		"",
		"⏺ Done.",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", got, want)
	}

	var color bytes.Buffer
	ui.NewRenderer(&color, ui.NewStyles(false)).Transcript(history, label)
	if !strings.Contains(color.String(), "\x1b[48;5;236;38;5;252m > fix it \x1b[0m\n") {
		t.Errorf("user prompt not shaded like the submitted input line: %q", color.String())
	}
}

func TestFormatErrorRewritesOnlyTransportFailures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ in, want string }{
		{
			"dial tcp 127.0.0.1:9: connect: connection refused",
			"cannot reach 127.0.0.1:9 (connection refused)",
		},
		{
			"dial tcp: lookup memory.example.invalid on 1.1.1.1:53: no such host",
			"cannot reach memory.example.invalid (no such host)",
		},
		{
			`Post "http://127.0.0.1:18777/v1/chat/completions": dial tcp 127.0.0.1:18777: connect: connection refused`,
			"cannot reach 127.0.0.1:18777 (connection refused)",
		},
		{
			`llm: Post "https://user:secret@api.example.invalid/v1/chat/completions": dial tcp: lookup api.example.invalid: no such host`,
			"cannot reach api.example.invalid (no such host)",
		},
		{"lookup no-such-site.example: no such host", "cannot reach no-such-site.example (no such host)"},
		{"unexpected EOF", "the connection broke before the answer was complete"},
		{`Post "http://h/v1": unexpected EOF`, "the connection broke before the answer was complete"},
		{"read stream: unexpected EOF", "the connection broke before the answer was complete"},
		{"read tcp 127.0.0.1:5->127.0.0.1:6: read: connection reset by peer", "the connection broke before the answer was complete"},
		{"parse .kode.yaml: yaml: unexpected EOF", "parse .kode.yaml: yaml: unexpected EOF"},
		{"tool said unexpected EOF happened in the parser", "tool said unexpected EOF happened in the parser"},
		{`Post "http://h/v1": context canceled`, `Post "http://h/v1": context canceled`},
	} {
		if got := ui.FormatError(tc.in); got != tc.want {
			t.Errorf("FormatError(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestErrorWithHintPrintsTheMessageAndADimHintTermSafe(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ui.NewRenderer(&out, ui.NewStyles(false)).ErrorWithHint("API 410: gone\x1b]0;pwned\x07", "pick another with /model")
	got := out.String()
	if strings.Contains(got, "\x1b]0;") {
		t.Fatalf("an escape sequence from the error body reached the terminal: %q", got)
	}
	if !strings.Contains(got, "✗ API 410: gone") || !strings.Contains(got, "\x1b[2mpick another with /model\x1b[0m") {
		t.Fatalf("want the red message and a dim hint line, got %q", got)
	}

	var plain bytes.Buffer
	ui.NewRenderer(&plain, ui.NewStyles(true)).Error(`upstream http status 410: {"error":{"message":"retired\n\n   now","param":"model"}}`)
	if want := "  ✗ API 410: retired now\n\n"; plain.String() != want {
		t.Fatalf("Error = %q, want %q", plain.String(), want)
	}
}

func TestTranscriptShowsSkillTurnsAsTheTypedCommand(t *testing.T) {
	t.Parallel()

	history := []llm.Message{
		{Role: llm.RoleUser, Content: "<skill name=\"greet-user\">\nGreet bob warmly.\n</skill>"},
		{Role: llm.RoleAssistant, Content: "Hi bob."},
		{Role: llm.RoleUser, Content: "<skill name=\"greet-user\" arguments=\"an, \\\"tối nay\\\"\">\nGreet an warmly.\n</skill>"},
	}
	var out bytes.Buffer
	r := ui.NewRenderer(&out, ui.NewStyles(true))
	r.SetInteractive(func() int { return 60 })
	r.Transcript(history, nil)
	got := out.String()
	if !strings.Contains(got, "> /greet-user\n") || !strings.Contains(got, "> /greet-user an, \"tối nay\"\n") || strings.Contains(got, "<skill") || strings.Contains(got, "Greet bob") {
		t.Fatalf("skill turn should read as the typed command, got:\n%s", got)
	}
}
