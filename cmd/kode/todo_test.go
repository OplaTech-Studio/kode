package main

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTodoWritePersistsAcrossResumeAndClearsOnClear(t *testing.T) {
	t.Parallel()

	var step atomic.Int32
	srv := newFakeSSEServer(t, func(_, _ int) []string {
		switch step.Add(1) {
		case 1:
			return []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"tc_todo_1","type":"function","function":{"name":"todo_write","arguments":"{\"items\":[{\"id\":\"1\",\"content\":\"Audit handlers\",\"status\":\"completed\"},{\"id\":\"2\",\"content\":\"Patch router\\u202e\",\"status\":\"in_progress\"}]}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":60,"completion_tokens":20}}`,
				`data: [DONE]`,
			}
		case 2:
			return []string{
				`data: {"choices":[{"delta":{"content":"Working on the router patch."}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":80,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		default:
			return []string{
				`data: {"choices":[{"delta":{"content":"Continuing from resumed session."}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":90,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		}
	})

	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\n")
	run := func(o cliOptions, input string) string {
		t.Helper()
		var out bytes.Buffer
		o.CWD, o.HomeDir, o.Terminal, o.OutputTerminal = repoDir, homeDir, smallTTY{72, 24}, true
		if err := runApp(context.Background(), o, strings.NewReader(input), &out, &bytes.Buffer{}); err != nil {
			t.Fatalf("runApp: %v", err)
		}
		return out.String()
	}

	first := run(cliOptions{}, "start refactor\r\x04")
	if strings.ContainsRune(first, '\u202e') {
		t.Fatalf("bidi control rune reached terminal output:\n%q", first)
	}
	for _, want := range []string{"Todos (1/2)", "✓ Audit handlers", "■ Patch router\\u202e"} {
		if !strings.Contains(first, want) {
			t.Fatalf("classic run missing %q:\n%s", want, first)
		}
	}

	hint := regexp.MustCompile(`Resume this session with: kode --cwd \S+ --resume (\S+)\n$`)
	m := hint.FindStringSubmatch(first)
	if m == nil {
		t.Fatalf("missing resume hint:\n%s", first)
	}
	sessionID := m[1]

	// Resume session, run a plain turn without calling todo_write, and exit:
	// the checklist must show on resume and stay persisted for a third resume!
	second := run(cliOptions{ResumeSession: sessionID}, "keep going\r\x04")
	for _, want := range []string{"Todos (1/2)", "✓ Audit handlers", "■ Patch router\\u202e", "Continuing from resumed session."} {
		if !strings.Contains(second, want) {
			t.Fatalf("resumed run missing %q:\n%s", want, second)
		}
	}

	third := run(cliOptions{ResumeSession: sessionID}, "/clear\r\x14\x04")
	cleared := strings.Index(third, "no todos in this session")
	if cleared < 0 {
		t.Fatalf("expected /clear to reset active todos before ctrl+t, got:\n%s", third)
	}
	// The third resume restores the list from the store before /clear runs.
	if restored := strings.Index(third, "Todos (1/2)"); restored < 0 || restored > cleared {
		t.Fatalf("third resume did not show the persisted list before /clear:\n%s", third)
	}
}

func TestTodoWriteInPrintModeKeepsStdoutPureAnswerOnly(t *testing.T) {
	t.Parallel()

	var step atomic.Int32
	srv := newFakeSSEServer(t, func(_, _ int) []string {
		if step.Add(1) == 1 {
			return []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"tc_p_1","type":"function","function":{"name":"todo_write","arguments":"{\"items\":[{\"id\":\"1\",\"content\":\"Compute result\",\"status\":\"completed\"}]}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		}
		return []string{
			`data: {"choices":[{"delta":{"content":"42"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":2}}`,
			`data: [DONE]`,
		}
	})

	homeDir, repoDir := newTUITestRepo(t, srv.URL, "")
	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "what is the answer?",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("stdout polluted by todo_write in -p mode: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Todos (1/1)") || !strings.Contains(stderr.String(), "✓ Compute result") {
		t.Fatalf("expected stderr to show todo progress in -p mode, got: %q", stderr.String())
	}
}
