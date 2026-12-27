package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// runPrintAgainst runs one -p command in a fresh user and repository against a
// fake model that answers each request with frames. setup may write user or
// project files; mutate changes the command line options.
func runPrintAgainst(
	t *testing.T,
	format string,
	frames func(turn int, messages int) []string,
	setup func(homeDir, repoDir, baseURL string),
	mutate func(*cliOptions),
) printRun {
	t.Helper()
	srv := newFakeSSEServer(t, frames)
	homeDir, repoDir := newBashModeRepo(t, srv.URL)
	if setup != nil {
		setup(homeDir, repoDir, srv.URL)
	}
	opts := cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: format}
	if mutate != nil {
		mutate(&opts)
	}
	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), opts, strings.NewReader(""), &stdout, &stderr)
	return printRun{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// sseDeltaFrame is one assistant text delta of an SSE stream.
func sseDeltaFrame(text string) string {
	return `data: {"choices":[{"delta":{"content":` + quoteJSON(text) + `}}]}`
}

// sseDeltaFrames answers one request with one delta per chunk, then [DONE].
func sseDeltaFrames(chunks ...string) []string {
	frames := make([]string, 0, len(chunks)+1)
	for _, chunk := range chunks {
		frames = append(frames, sseDeltaFrame(chunk))
	}
	return append(frames, `data: [DONE]`)
}

func sseDeltaTurns(chunks ...string) func(int, int) []string {
	frames := sseDeltaFrames(chunks...)
	return func(int, int) []string { return frames }
}

// sseRawToolCallFrame is a tool call whose arguments are the raw string the
// model sent, valid or not.
func sseRawToolCallFrame(index int, id, name, rawArgs string) string {
	return fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":%d,"id":%s,"type":"function","function":{"name":%s,"arguments":%s}}]}}]}`,
		index, quoteJSON(id), quoteJSON(name), quoteJSON(rawArgs))
}

// streamAssistantDelta joins the assistant deltas of a stream-json run.
func streamAssistantDelta(events []parsedPrintEvent) (string, int) {
	var b strings.Builder
	count := 0
	for _, ev := range events {
		if ev.Type == "assistant" {
			b.WriteString(ev.Delta)
			count++
		}
	}
	return b.String(), count
}

// failingWriter keeps keep writes and fails every one after them with err.
type failingWriter struct {
	mu    sync.Mutex
	keep  int
	wrote bytes.Buffer
	err   error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.keep <= 0 {
		return 0, w.err
	}
	w.keep--
	return w.wrote.Write(p)
}

func (w *failingWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.wrote.String()
}

func TestStructuredPrintEventScrubberConfig(t *testing.T) {
	t.Parallel()

	t.Run("a model name that is not a URL", func(t *testing.T) {
		t.Parallel()
		run := runPrintAgainst(t, "json", sseDeltaTurns("configured ok"), func(homeDir, _, baseURL string) {
			cfg := "providers:\n" +
				"  default:\n" +
				"    base_url: \"" + baseURL + "\"\n" +
				"    api_key_env: \"KODE_API_KEY\"\n" +
				"models:\n" +
				"  main:\n" +
				"    provider: \"default\"\n" +
				"    model: \"http://[::1\"\n" +
				"    context_window: 100000\n"
			if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil)
		if run.err != nil {
			t.Fatalf("runApp with a model name url.Parse refuses: %v (stderr %s)", run.err, run.stderr)
		}
		events, _ := decodeNDJSONLines(t, run.stdout)
		if last := events[len(events)-1]; last.Type != "result" || last.IsError || last.Result != "configured ok" {
			t.Errorf("result = %+v, want success with the model's answer", last)
		}
	})

	t.Run("two secrets of the same length are both redacted", func(t *testing.T) {
		t.Parallel()
		run := runPrintAgainst(t, "json", sseDeltaTurns("first aaaa then bbbb"), func(homeDir, _, _ string) {
			appendConfig(t, homeDir, "remote:\n  mode: \"local\"\n  api_key_env: \"KODE_REMOTE_API_KEY\"\n")
			if err := os.WriteFile(filepath.Join(homeDir, ".env"), []byte("KODE_API_KEY=aaaa\nKODE_REMOTE_API_KEY=bbbb\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil)
		if run.err != nil {
			t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
		}
		events, _ := decodeNDJSONLines(t, run.stdout)
		if last := events[len(events)-1]; last.Result != "first [redacted] then [redacted]" {
			t.Errorf("result = %q, want both equal-length secrets redacted", last.Result)
		}
	})
}

func TestStructuredPrintStartupErrorScrubsCredentialsAndKeepsChain(t *testing.T) {
	t.Parallel()

	const secret = "startup-secret-pw-77"
	run := runPrintAgainst(t, "json", func(int, int) []string { return nil }, func(homeDir, _, _ string) {
		cfg := "providers:\n" +
			"  default:\n" +
			"    base_url: \"http://user:" + secret + "@example.com/v1\"\n" +
			"    api_key_env: \"KODE_API_KEY\"\n" +
			"models:\n" +
			"  main:\n" +
			"    provider: \"default\"\n" +
			"    model: \"test-main\"\n" +
			"    context_window: 100000\n"
		if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}, nil)
	if run.err == nil {
		t.Fatal("expected the invalid provider URL to fail")
	}
	if got := run.err.Error(); strings.Contains(got, secret) || !strings.Contains(got, "[redacted]") {
		t.Errorf("error shown = %q, want the URL credentials redacted", got)
	}
	inner := errors.Unwrap(run.err)
	if inner == nil {
		t.Fatal("the scrubbed error must keep its cause for errors.Is and errors.As")
	}
	if got := inner.Error(); !strings.Contains(got, secret) {
		t.Errorf("unwrapped cause = %q, want the original error", got)
	}
	if strings.Contains(run.stdout, secret) {
		t.Errorf("stdout leaked the secret: %s", run.stdout)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	if len(events) != 1 || events[0].Type != "result" || !events[0].IsError || strings.Contains(events[0].Result, secret) {
		t.Errorf("startup error JSON = %+v, want one scrubbed error result", events)
	}
}

func TestStructuredPrintReportsExpandAndToolSetupFailures(t *testing.T) {
	t.Parallel()

	t.Run("slash command refused in -p", func(t *testing.T) {
		t.Parallel()
		run := runPrintAgainst(t, "json", func(int, int) []string { return nil }, nil, func(o *cliOptions) {
			o.PrintPrompt = "/compact"
		})
		if run.err == nil || !strings.Contains(run.err.Error(), "works in an interactive session only") {
			t.Fatalf("err = %v, want the interactive-only refusal", run.err)
		}
		events, _ := decodeNDJSONLines(t, run.stdout)
		if len(events) != 1 {
			t.Fatalf("events = %+v, want one result", events)
		}
		last := events[0]
		if last.Type != "result" || !last.IsError || last.Subtype != "error_during_execution" ||
			!strings.Contains(last.Result, "/compact works in an interactive session only") {
			t.Errorf("result = %+v, want an error result naming the refusal", last)
		}
	})

	t.Run("tools that cannot attach stop the run", func(t *testing.T) {
		t.Parallel()
		srv := newFakeSSEServer(t, func(int, int) []string { return nil })
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		appendConfig(t, homeDir, testMCPServer(t, "echo", mcpEchoServerSubcommand))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stdout, stderr bytes.Buffer
		err := runApp(ctx, cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "json",
		}, strings.NewReader(""), &stdout, &stderr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		events, _ := decodeNDJSONLines(t, stdout.String())
		if len(events) != 1 || events[0].Type != "result" || !events[0].IsError || events[0].Subtype != "error_interrupted" {
			t.Errorf("result = %+v, want one error_interrupted result", events)
		}
	})
}

func TestJSONLineWriterReportsEncodeAndWriteErrors(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	enc := newJSONLineWriter(&buf)
	if err := enc.Write(map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("expected an encoding error for a channel value")
	}
	if buf.Len() != 0 {
		t.Errorf("an encoding error wrote a partial line: %q", buf.String())
	}
	if err := enc.Write(map[string]any{"ok": true}); err == nil || !errors.Is(err, enc.Err()) {
		t.Errorf("write after an encoding error = %v, want the sticky error %v", err, enc.Err())
	}
	boom := errors.New("sink full")
	sink := &failingWriter{err: boom}
	w := newJSONLineWriter(sink)
	if err := w.Write(map[string]any{"ok": true}); !errors.Is(err, boom) {
		t.Errorf("write error = %v, want %v", err, boom)
	}
	if !errors.Is(w.Err(), boom) {
		t.Errorf("Err() = %v, want %v", w.Err(), boom)
	}
}

func TestStreamJSONOutputWriterFailures(t *testing.T) {
	t.Parallel()

	t.Run("json result write error is returned", func(t *testing.T) {
		t.Parallel()
		srv := newFakeSSEServer(t, sseDeltaTurns("answer"))
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		boom := errors.New("stdout broke")
		out := &failingWriter{err: boom}
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "json",
		}, strings.NewReader(""), out, &bytes.Buffer{})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the stdout error", err)
		}
		if out.String() != "" {
			t.Errorf("stdout = %q, want nothing written", out.String())
		}
	})

	t.Run("stream-json init write error stops before the model is asked", func(t *testing.T) {
		t.Parallel()
		var asked atomic.Int32
		srv := newFakeSSEServer(t, func(turn, messages int) []string {
			asked.Add(1)
			return sseDeltaFrames("answer")
		})
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		boom := errors.New("stdout broke")
		out := &failingWriter{err: boom}
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "stream-json",
		}, strings.NewReader(""), out, &bytes.Buffer{})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the stdout error", err)
		}
		if asked.Load() != 0 || out.String() != "" {
			t.Errorf("model asked %d times, stdout %q; want no request and no output", asked.Load(), out.String())
		}
	})

	t.Run("stream-json delta write error is returned without a result event", func(t *testing.T) {
		t.Parallel()
		srv := newFakeSSEServer(t, sseDeltaTurns("hello world\n"))
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		boom := errors.New("stdout broke")
		out := &failingWriter{keep: 1, err: boom}
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "stream-json",
		}, strings.NewReader(""), out, &bytes.Buffer{})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the stdout error, not a second result event", err)
		}
		events, _ := decodeNDJSONLines(t, out.String())
		if len(events) != 1 || events[0].Type != "system" || events[0].Subtype != "init" {
			t.Errorf("events = %+v, want only the init event that was written", events)
		}
	})

	t.Run("ignored tool line write errors are reported when the turn ends", func(t *testing.T) {
		t.Parallel()
		frames := func(turn, messages int) []string {
			if turn == 1 {
				return []string{sseToolCallFrame("call_1", "read_file", map[string]any{"path": "note.txt"}), `data: [DONE]`}
			}
			return []string{`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`, `data: [DONE]`}
		}
		srv := newFakeSSEServer(t, frames)
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		boom := errors.New("stdout broke")
		out := &failingWriter{keep: 1, err: boom}
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "stream-json",
		}, strings.NewReader(""), out, &bytes.Buffer{})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the writer error from the ignored tool lines", err)
		}
		events, _ := decodeNDJSONLines(t, out.String())
		if len(events) != 1 || events[0].Type != "system" {
			t.Errorf("events = %+v, want only the init event", events)
		}
	})

	t.Run("pending assistant text is flushed when the stream breaks", func(t *testing.T) {
		t.Parallel()
		srv := newFakeSSEServer(t, func(int, int) []string {
			return []string{sseDeltaFrame("hopef")}
		})
		homeDir, repoDir := newBashModeRepo(t, srv.URL)
		var stdout, stderr bytes.Buffer
		err := runApp(context.Background(), cliOptions{
			CWD: repoDir, HomeDir: homeDir, PrintPrompt: "hi", OutputFormat: "stream-json",
		}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("expected an error for a stream that ended without [DONE]")
		}
		events, _ := decodeNDJSONLines(t, stdout.String())
		got, _ := streamAssistantDelta(events)
		if got != "hopef" {
			t.Errorf("assistant deltas = %q, want the held text flushed at the end", got)
		}
		last := events[len(events)-1]
		if last.Type != "result" || !last.IsError || last.Subtype != "error_during_execution" {
			t.Errorf("result = %+v, want an error_during_execution result", last)
		}
	})
}

func TestStreamJSONEscapeOnlyDeltaEmitsNothing(t *testing.T) {
	t.Parallel()

	run := runPrintAgainst(t, "stream-json", sseDeltaTurns("\x1b[31m", "visible\n"), nil, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	got, count := streamAssistantDelta(events)
	if got != "visible\n" || count != 1 {
		t.Errorf("assistant deltas = %q in %d events, want one non-empty delta", got, count)
	}
	if last := events[len(events)-1]; last.Result != "visible\n" {
		t.Errorf("result = %q, want the visible text", last.Result)
	}
}

func TestStreamJSONLongTokenStreamsWhole(t *testing.T) {
	t.Parallel()

	token := strings.Repeat("A", 600)
	run := runPrintAgainst(t, "stream-json", sseDeltaTurns(token), nil, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	got, count := streamAssistantDelta(events)
	if got != token {
		t.Errorf("assistant deltas = %d bytes, want the %d byte token", len(got), len(token))
	}
	if count < 2 {
		t.Errorf("assistant events = %d, want the head emitted before the held tail", count)
	}
	if last := events[len(events)-1]; last.Result != token {
		t.Errorf("result = %d bytes, want the whole token", len(last.Result))
	}
}

func TestStreamJSONReasoningDeltaIsNotAssistantText(t *testing.T) {
	t.Parallel()

	frames := func(int, int) []string {
		return []string{
			`data: {"choices":[{"delta":{"reasoning_content":"thinking hard"}}]}`,
			sseDeltaFrame("answer"),
			`data: [DONE]`,
		}
	}
	run := runPrintAgainst(t, "stream-json", frames, nil, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	got, _ := streamAssistantDelta(events)
	if got != "answer" || strings.Contains(got, "thinking") {
		t.Errorf("assistant deltas = %q, want only the answer text", got)
	}
	if last := events[len(events)-1]; last.Result != "answer" {
		t.Errorf("result = %q, want answer", last.Result)
	}
}

func TestStreamJSONSplitAuthHeaderScrubsToken(t *testing.T) {
	t.Parallel()

	const secret = "split-secret-1234"
	run := runPrintAgainst(t, "stream-json",
		sseDeltaTurns("use Authorization: Bearer ", secret+"\n", "done\n"),
		func(homeDir, _, _ string) {
			if err := os.WriteFile(filepath.Join(homeDir, ".env"), []byte("KODE_API_KEY="+secret+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	const want = "use Authorization: Bearer [redacted]\ndone\n"
	events, _ := decodeNDJSONLines(t, run.stdout)
	got, _ := streamAssistantDelta(events)
	if got != want {
		t.Errorf("assistant deltas = %q, want %q", got, want)
	}
	if strings.Contains(run.stdout, secret) || strings.Contains(run.stderr, secret) {
		t.Errorf("the split secret leaked: stdout %q stderr %q", run.stdout, run.stderr)
	}
	if last := events[len(events)-1]; last.Result != want {
		t.Errorf("result = %q, want %q", last.Result, want)
	}
}

func TestStructuredPrintStripsC1AndNestedEscapes(t *testing.T) {
	t.Parallel()

	reply := "START " +
		"\u009d0;osc-title\u009c" +
		"\u0090dcs-payload\u009c" +
		"\u0098sos\u009c\u009epm\u009c\u009fapc\u009c" +
		"\x1b\x1bM" +
		"\x1b(B" +
		"\x1b((B" +
		"\x1b(\x1bM" +
		"\x1b[31\x1bM" +
		"\x1b]0;title\x1b[32m" +
		"KEEP END"
	run := runPrintAgainst(t, "json", sseDeltaTurns(reply), nil, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	last := events[len(events)-1]
	if last.Type != "result" || last.Result != "START KEEP END" {
		t.Errorf("result = %q, want only the visible text", last.Result)
	}
	for _, forbidden := range []string{"\x1b", "\u009d", "\u0090", "\u0098", "\u009e", "\u009f", "\u009c"} {
		if strings.Contains(run.stdout, forbidden) {
			t.Errorf("stdout leaked %q: %s", forbidden, run.stdout)
		}
	}
}

func TestStreamJSONCleansTypedAndDeepToolArguments(t *testing.T) {
	t.Parallel()

	deep := strings.Repeat(`{"level":`, 40) + `"leaf"` + strings.Repeat("}", 40)
	args := `{"path":"note.txt","limit":5,"ok":true,"nothing":null,"erase":"\u001b[31m","deep":` + deep + `}`
	frames := func(turn, messages int) []string {
		if turn == 1 {
			return []string{sseRawToolCallFrame(0, "call_deep", "read_file", args), `data: [DONE]`}
		}
		return sseDeltaFrames("done")
	}
	run := runPrintAgainst(t, "stream-json", frames, func(_, repoDir, _ string) {
		if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("note\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	var use *parsedPrintEvent
	for i := range events {
		if events[i].Type == "tool_use" && events[i].ID == "call_deep" {
			use = &events[i]
			break
		}
	}
	if use == nil {
		t.Fatalf("no tool_use call_deep in:\n%s", run.stdout)
	}
	if use.Input["path"] != "note.txt" || use.Input["limit"] != float64(5) || use.Input["ok"] != true {
		t.Errorf("input = %#v, want the string, number and bool arguments preserved", use.Input)
	}
	if v, ok := use.Input["nothing"]; !ok || v != nil {
		t.Errorf("null argument = %#v, want the key kept as null", use.Input)
	}
	if use.Input["erase"] != "" {
		t.Errorf("escapes-only argument = %#v, want an empty string", use.Input["erase"])
	}
	cur := any(use.Input["deep"])
	for range 40 {
		level, ok := cur.(map[string]any)
		if !ok {
			break
		}
		cur = level["level"]
	}
	if cur != "[truncated-depth]" {
		t.Errorf("deep argument leaf = %#v, want [truncated-depth]", cur)
	}
}

// toolResultOf returns the tool_result event of id.
func toolResultOf(t *testing.T, events []parsedPrintEvent, id string) parsedPrintEvent {
	t.Helper()
	for _, ev := range events {
		if ev.Type == "tool_result" && ev.ID == id {
			return ev
		}
	}
	t.Fatalf("no tool_result %s in %d events", id, len(events))
	return parsedPrintEvent{}
}

// assertBoundedToolResult checks that a large tool result was cut to the
// stream limit with the truncation note and kept its beginning.
func assertBoundedToolResult(t *testing.T, content, head string) {
	t.Helper()
	if len(content) != maxStreamToolResultBytes || !strings.HasSuffix(content, truncatedToolOutputNote) {
		t.Errorf("tool_result content = %d bytes ending %q, want %d bytes with the truncation note",
			len(content), content[max(0, len(content)-30):], maxStreamToolResultBytes)
	}
	if !strings.Contains(content, head) {
		t.Errorf("tool_result lost the beginning of its content: %.80q", content)
	}
}

func TestStreamJSONBoundsLargeReadFileResult(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("x", 700) + "\n"
	content := strings.Repeat(line, 60)
	frames := func(turn, messages int) []string {
		if turn == 1 {
			return []string{sseToolCallFrame("call_big", "read_file", map[string]any{"path": "big.txt"}), `data: [DONE]`}
		}
		return sseDeltaFrames("done")
	}
	run := runPrintAgainst(t, "stream-json", frames, func(_, repoDir, _ string) {
		if err := os.WriteFile(filepath.Join(repoDir, "big.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	assertBoundedToolResult(t, toolResultOf(t, events, "call_big").Content, "\n     1\t")
}

func TestStreamJSONBoundsLargeSubagentAnswer(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("B", maxScrubInputBytes+2048)
	frames := func(turn, messages int) []string {
		switch turn {
		case 1:
			return []string{sseToolCallFrame("call_task", "task", map[string]any{"description": "big", "prompt": "answer"}), `data: [DONE]`}
		case 2:
			return sseDeltaFrames(huge)
		default:
			return sseDeltaFrames("done")
		}
	}
	run := runPrintAgainst(t, "stream-json", frames, nil, nil)
	if run.err != nil {
		t.Fatalf("runApp: %v (stderr %s)", run.err, run.stderr)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	assertBoundedToolResult(t, toolResultOf(t, events, "call_task").Content, strings.Repeat("B", 1000))
}

func TestStreamToolOrdererFlushesEarlySkippedCallsInOrder(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	orderer := newStreamToolOrderer(newJSONLineWriter(&buf), newEventScrubber(config.Config{}))
	orderer.OnStart(agent.ToolEvent{Step: 1, Index: 2, CallID: "c2", ToolName: "read_file", Arguments: `{"path":"two.txt"}`})
	orderer.OnDone(agent.ToolEvent{Step: 1, Index: 2, CallID: "c2"}, agent.ToolResult{Content: "two.txt body"})
	orderer.OnStart(agent.ToolEvent{Step: 1, Index: 1, CallID: "c1", ToolName: "read_file", Arguments: ""})
	orderer.OnDone(agent.ToolEvent{Step: 1, Index: 1, CallID: "c1"}, agent.ToolResult{IsError: true, UserRejected: true})
	if buf.Len() != 0 {
		t.Fatalf("out-of-order calls were written before call 0 arrived:\n%s", buf.String())
	}

	orderer.Flush()
	events, _ := decodeNDJSONLines(t, buf.String())
	if len(events) != 4 {
		t.Fatalf("events = %d, want tool_use and tool_result of both calls:\n%s", len(events), buf.String())
	}
	wantTypes := []string{"tool_use", "tool_use", "tool_result", "tool_result"}
	for i, want := range wantTypes {
		if events[i].Type != want {
			t.Errorf("event %d type = %q, want %q", i, events[i].Type, want)
		}
	}
	if events[0].ID != "c1" || len(events[0].Input) != 0 {
		t.Errorf("first tool_use = %+v, want c1 with an empty arguments object", events[0])
	}
	if events[1].ID != "c2" || events[1].Input["path"] != "two.txt" {
		t.Errorf("second tool_use = %+v, want c2 with its path", events[1])
	}
	if events[2].ID != "c1" || !events[2].IsError || events[2].Content != "declined" {
		t.Errorf("first tool_result = %+v, want c1 declined as an error", events[2])
	}
	if events[3].ID != "c2" || events[3].IsError || events[3].Content != "two.txt body" {
		t.Errorf("second tool_result = %+v, want c2 answered", events[3])
	}
}

func TestIncompleteTurnSubtypeForStoppedByUser(t *testing.T) {
	t.Parallel()

	// No tool in -p mode returns a rejection without feedback, so the
	// stopped-by-user subtype is checked against the mapping directly.
	if got := resultSubtypeForIncomplete(agent.TurnOutcome{StoppedByUser: true}); got != "error_declined" {
		t.Errorf("subtype = %q, want error_declined", got)
	}
}

func TestStructuredPrintReportsMaxStepsSubtype(t *testing.T) {
	t.Parallel()

	frames := func(int, int) []string {
		return []string{sseToolCallFrame("c1", "read_file", map[string]any{"path": "note.txt"}), `data: [DONE]`}
	}
	run := runPrintAgainst(t, "json", frames, nil, func(o *cliOptions) { o.MaxSteps = 1 })
	if run.err == nil || !errors.Is(run.err, errTurnIncomplete) {
		t.Fatalf("err = %v, want errTurnIncomplete", run.err)
	}
	events, _ := decodeNDJSONLines(t, run.stdout)
	last := events[len(events)-1]
	if last.Type != "result" || !last.IsError || last.Subtype != "error_max_turns" {
		t.Errorf("result = %+v, want error_max_turns", last)
	}
	if !strings.Contains(last.Result, "reached maximum 1 steps") {
		t.Errorf("result text = %q, want the step limit notice", last.Result)
	}
}
