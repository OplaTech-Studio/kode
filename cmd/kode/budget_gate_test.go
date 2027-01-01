package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/desktop"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Resource budgets: every surface that grows with features is measured and
// held to a recorded budget (testdata/resource_budgets.json). The prompt
// surface, which every request pays for, may not grow at all without a
// budget raise in the same change; the binary may drift by its tolerance.

const resourceBudgetsPath = "testdata/resource_budgets.json"

var updateResourceBudgets = flag.Bool("update-resource-budgets", false,
	"lower prompt budgets to the measured values; never raises one")

type promptBudget struct {
	Mode            string `json:"mode"`
	SystemBytes     int    `json:"system_bytes"`
	ToolSchemaBytes int    `json:"tool_schema_bytes"`
	Tools           int    `json:"tools"`
	Reason          string `json:"reason"`
}

// packBudget is the size of one tool pack's schemas in a session that offers
// every pack: what turning the pack on costs each request.
type packBudget struct {
	Pack            string `json:"pack"`
	ToolSchemaBytes int    `json:"tool_schema_bytes"`
	Tools           int    `json:"tools"`
	Reason          string `json:"reason"`
}

type binaryBudget struct {
	Platform        string `json:"platform"`
	StrippedBytes   int64  `json:"stripped_bytes"`
	MaxDriftPercent int    `json:"max_drift_percent"`
	Reason          string `json:"reason"`
}

type resourceBudgets struct {
	Prompt []promptBudget `json:"prompt"`
	Packs  []packBudget   `json:"packs"`
	Binary []binaryBudget `json:"binary"`
}

func readResourceBudgets(path string) (resourceBudgets, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return resourceBudgets{}, err
	}
	var b resourceBudgets
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return resourceBudgets{}, fmt.Errorf("parse %s: %w", path, err)
	}
	for _, p := range b.Prompt {
		if p.Mode == "" || p.Reason == "" {
			return resourceBudgets{}, fmt.Errorf("%s: prompt budget needs a mode and a reason: %+v", path, p)
		}
	}
	for _, p := range b.Packs {
		if p.Pack == "" || p.Reason == "" {
			return resourceBudgets{}, fmt.Errorf("%s: pack budget needs a pack and a reason: %+v", path, p)
		}
	}
	for _, p := range b.Binary {
		if p.Platform == "" || p.Reason == "" || p.StrippedBytes <= 0 || p.MaxDriftPercent < 0 {
			return resourceBudgets{}, fmt.Errorf("%s: binary budget needs a platform, a size, a drift and a reason: %+v", path, p)
		}
	}
	return b, nil
}

// promptSurface is what kode itself puts in front of every request: the
// system prompt and the tool schemas, with the values that depend on the
// machine (temporary paths, platform) replaced by fixed placeholders.
type promptSurface struct {
	SystemBytes, ToolSchemaBytes, Tools int
}

// typedPrompt is what the measured session is asked.
const typedPrompt = "hi"

// measurePromptSurface decodes a captured chat request. replace lists the
// machine-specific strings to neutralize, longest first. system_bytes counts
// every message but the one that is exactly the typed prompt, so text moved
// into a user or developer message is measured like the rest.
func measurePromptSurface(body []byte, replace []string, prompt string) (promptSurface, error) {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return promptSurface{}, fmt.Errorf("decode request: %w", err)
	}
	var s promptSurface
	typed := false
	for _, m := range req.Messages {
		var text string
		if err := json.Unmarshal(m.Content, &text); err != nil {
			text = string(m.Content)
		}
		if !typed && text == prompt {
			typed = true
			continue
		}
		if line := notInstalled(); line != "" {
			text = strings.Replace(text, line, "", 1)
		}
		for _, r := range replace {
			if r != "" {
				text = strings.ReplaceAll(text, r, "<machine>")
			}
		}
		s.SystemBytes += len(text)
	}
	tools, err := json.Marshal(req.Tools)
	if err != nil {
		return promptSurface{}, err
	}
	s.ToolSchemaBytes, s.Tools = len(tools), len(req.Tools)
	return s, nil
}

// measurePacks sums the tool schemas of a captured chat request per pack.
func measurePacks(body []byte) (map[string]promptSurface, error) {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("decode request: %w", err)
	}
	packs := map[string]promptSurface{}
	for _, raw := range req.Tools {
		var spec struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		pack := tools.PackOf(spec.Function.Name)
		if pack == "" {
			return nil, fmt.Errorf("tool %q is in no pack: add it to packTools in internal/tools/packs.go", spec.Function.Name)
		}
		s := packs[pack]
		s.Tools++
		s.ToolSchemaBytes += len(raw)
		packs[pack] = s
	}
	return packs, nil
}

// judgePromptBudget returns growth failures and stale (paid) budgets, and
// the budget lowered to the measurement where it shrank.
func judgePromptBudget(got promptSurface, b promptBudget) (failures, stale []string, lowered promptBudget) {
	lowered = b
	check := func(name string, got int, budget *int) {
		switch {
		case got > *budget:
			failures = append(failures, fmt.Sprintf("%s %s grew from %d to %d: raise it in %s in this change, with the reason",
				b.Mode, name, *budget, got, resourceBudgetsPath))
		case got < *budget:
			stale = append(stale, fmt.Sprintf("%s %s shrank from %d to %d: lower the budget", b.Mode, name, *budget, got))
			*budget = got
		}
	}
	check("system_bytes", got.SystemBytes, &lowered.SystemBytes)
	check("tool_schema_bytes", got.ToolSchemaBytes, &lowered.ToolSchemaBytes)
	check("tools", got.Tools, &lowered.Tools)
	return failures, stale, lowered
}

// captureFirstRequest runs kode against a fake model server and returns the
// body of the first chat request, plus the strings that differ by machine.
// extraConfig is added to the user's config.yaml. It sets HOME, so it must not
// run in parallel with other tests.
func captureFirstRequest(t *testing.T, printMode bool, extraConfig string) ([]byte, []string) {
	t.Helper()
	var mu sync.Mutex
	var first []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		if first == nil {
			first = b
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range []string{
			`data: {"choices":[{"delta":{"content":"ok"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
			`data: [DONE]`,
		} {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	defer srv.Close()

	base := t.TempDir()
	home, kodeHome, repo := filepath.Join(base, "home"), filepath.Join(base, "kode-home"), filepath.Join(base, "repo")
	for _, d := range []string{home, filepath.Join(repo, "."+"git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	writeTestProviderConfig(t, kodeHome, srv.URL)
	appendConfig(t, kodeHome, extraConfig)

	opts := cliOptions{CWD: repo, HomeDir: kodeHome}
	stdin := typedPrompt + "\n"
	if printMode {
		opts.PrintPrompt, stdin = typedPrompt, ""
	}
	if err := runApp(context.Background(), opts, strings.NewReader(stdin), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if first == nil {
		t.Fatal("kode sent no request to the model server")
	}
	canon, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	return first, []string{canon, base, runtime.GOOS + "/" + runtime.GOARCH, "Shell: " + procgroup.DefaultShell().Name}
}

// notInstalled is the line about programs that this machine lacks.
func notInstalled() string {
	if missing := procgroup.Missing(); len(missing) > 0 {
		return "Not installed: " + strings.Join(missing, ", ") + "\n"
	}
	return ""
}

// appsHintBytes is what tool_search says of the tools for the apps of the user. They are not
// there on every system, and the budget is one for all.
const appsHintBytes = 49

func TestPromptSurfaceBudget(t *testing.T) {
	// Not parallel: captureFirstRequest sets HOME.
	budgets, err := readResourceBudgets(resourceBudgetsPath)
	if err != nil {
		t.Fatal(err)
	}
	byMode := map[string]promptBudget{}
	for _, b := range budgets.Prompt {
		byMode[b.Mode] = b
	}
	var stale []string
	for _, mode := range []string{"print", "interactive"} {
		body, machine := captureFirstRequest(t, mode == "print", "")
		got, err := measurePromptSurface(body, machine, typedPrompt)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "interactive" && desktop.Here() != nil {
			got.ToolSchemaBytes -= appsHintBytes
		}
		t.Logf("%s mode: system %d bytes, %d tools, tool schemas %d bytes", mode, got.SystemBytes, got.Tools, got.ToolSchemaBytes)
		b, ok := byMode[mode]
		if !ok {
			t.Errorf("no prompt budget for mode %q in %s; measured %+v", mode, resourceBudgetsPath, got)
			continue
		}
		failures, s, lowered := judgePromptBudget(got, b)
		for _, f := range failures {
			t.Error(f)
		}
		stale = append(stale, s...)
		for i := range budgets.Prompt {
			if budgets.Prompt[i].Mode == mode {
				budgets.Prompt[i] = lowered
			}
		}
	}
	reportStaleBudgets(t, budgets, stale)
}

// maxDeferredServerBytes is how much a deferred MCP server may add to the
// first request, however many tools it has.
const maxDeferredServerBytes = 1024

func TestDeferredMCPServerBarelyGrowsTheFirstRequest(t *testing.T) {
	// Not parallel: captureFirstRequest sets HOME.
	server := testMCPServer(t, "wide", mcpWideServerSubcommand)
	size := func(config string) int {
		body, _ := captureFirstRequest(t, false, config)
		s, err := measurePromptSurface(body, nil, typedPrompt)
		if err != nil {
			t.Fatal(err)
		}
		return s.ToolSchemaBytes
	}
	without, direct, deferred := size("tools:\n  deferred: [debug]\n"), size("tools:\n  deferred: [debug]\n"+server), size("tools:\n  deferred: [debug, mcp]\n"+server)
	t.Logf("tool schemas: %d bytes without the server, %d with it, %d with it deferred", without, direct, deferred)
	if direct-without < 8*maxDeferredServerBytes {
		t.Fatalf("the test server adds only %d bytes; it no longer shows what deferring saves", direct-without)
	}
	if grown := deferred - without; grown <= 0 || grown > maxDeferredServerBytes {
		t.Errorf("a deferred 64-tool server adds %d bytes to the first request, want 1 to %d", grown, maxDeferredServerBytes)
	}
}

// reportStaleBudgets fails on budgets above what was measured, or lowers them
// with -update-resource-budgets.
func reportStaleBudgets(t *testing.T, budgets resourceBudgets, stale []string) {
	t.Helper()
	switch {
	case len(stale) == 0:
	case *updateResourceBudgets:
		writeResourceBudgets(t, budgets)
		t.Logf("lowered %d budgets in %s", len(stale), resourceBudgetsPath)
	default:
		for _, s := range stale {
			t.Errorf("%s (go test ./cmd/kode -run Budget -update-resource-budgets)", s)
		}
	}
}

func TestToolPackBudget(t *testing.T) {
	// Not parallel: captureFirstRequest sets HOME.
	budgets, err := readResourceBudgets(resourceBudgetsPath)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := captureFirstRequest(t, false,
		"tools:\n  packs: [web, browser, terminal, debug, artifacts]\n  deferred: []\nweb:\n  search:\n    provider: searxng\n    url: http://127.0.0.1:1\n")
	got, err := measurePacks(body)
	if err != nil {
		t.Fatal(err)
	}
	var stale []string
	for i, b := range budgets.Packs {
		m, ok := got[b.Pack]
		if !ok {
			t.Errorf("%s has a budget for pack %q, which offers no tool", resourceBudgetsPath, b.Pack)
			continue
		}
		delete(got, b.Pack)
		t.Logf("pack %s: %d tools, %d bytes", b.Pack, m.Tools, m.ToolSchemaBytes)
		failures, s, lowered := judgePromptBudget(m, promptBudget{Mode: "pack " + b.Pack, ToolSchemaBytes: b.ToolSchemaBytes, Tools: b.Tools})
		for _, f := range failures {
			t.Error(f)
		}
		stale = append(stale, s...)
		budgets.Packs[i].ToolSchemaBytes, budgets.Packs[i].Tools = lowered.ToolSchemaBytes, lowered.Tools
	}
	for _, pack := range slices.Sorted(maps.Keys(got)) {
		t.Errorf("no budget for pack %q in %s; measured %d tools, %d bytes", pack, resourceBudgetsPath, got[pack].Tools, got[pack].ToolSchemaBytes)
	}
	reportStaleBudgets(t, budgets, stale)
}

func writeResourceBudgets(t *testing.T, b resourceBudgets) {
	t.Helper()
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resourceBudgetsPath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// judgeBinaryBudget compares a stripped binary size with its platform's
// budget: past the drift above fails, and past it below asks for a lower
// budget so the freed room cannot be spent silently.
func judgeBinaryBudget(size int64, b binaryBudget) error {
	limit := b.StrippedBytes * int64(100+b.MaxDriftPercent) / 100
	floor := b.StrippedBytes * int64(100-b.MaxDriftPercent) / 100
	switch {
	case size > limit:
		return fmt.Errorf("%s binary is %d bytes, over its %d budget by more than %d%%: raise it in %s in this change, with the reason",
			b.Platform, size, b.StrippedBytes, b.MaxDriftPercent, resourceBudgetsPath)
	case size < floor:
		return fmt.Errorf("%s binary is %d bytes, under its %d budget by more than %d%%: lower the budget in %s",
			b.Platform, size, b.StrippedBytes, b.MaxDriftPercent, resourceBudgetsPath)
	}
	return nil
}

const binaryBudgetSubcommand = "binary-budget"

// runBinaryBudget checks the stripped binary named by the argument against
// the budget for this platform. `make binary-budget` builds and passes it.
func runBinaryBudget() {
	fail := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		os.Exit(1)
	}
	if len(os.Args) != 4 {
		fail("usage: %s %s <budgets.json> <binary>", os.Args[0], binaryBudgetSubcommand)
	}
	budgets, err := readResourceBudgets(os.Args[2])
	if err != nil {
		fail("%v", err)
	}
	info, err := os.Stat(os.Args[3])
	if err != nil {
		fail("%v", err)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	for _, b := range budgets.Binary {
		if b.Platform != platform {
			continue
		}
		if err := judgeBinaryBudget(info.Size(), b); err != nil {
			fail("%v", err)
		}
		fmt.Printf("%s binary: %d bytes, budget %d (+/-%d%%)\n", platform, info.Size(), b.StrippedBytes, b.MaxDriftPercent)
		return
	}
	fail("no binary budget for %s in %s; measured %d bytes", platform, os.Args[2], info.Size())
}

func TestResourceBudgetJudges(t *testing.T) {
	t.Parallel()

	t.Run("prompt: growth fails, shrink is stale and lowered, equal passes", func(t *testing.T) {
		b := promptBudget{Mode: "print", SystemBytes: 100, ToolSchemaBytes: 1000, Tools: 10, Reason: "r"}
		failures, stale, lowered := judgePromptBudget(promptSurface{SystemBytes: 101, ToolSchemaBytes: 900, Tools: 10}, b)
		if len(failures) != 1 || !strings.Contains(failures[0], "system_bytes grew from 100 to 101") {
			t.Fatalf("failures = %q", failures)
		}
		if len(stale) != 1 || lowered.ToolSchemaBytes != 900 || lowered.SystemBytes != 100 {
			t.Fatalf("stale = %q, lowered = %+v (growth must never be written back)", stale, lowered)
		}
		if f, s, _ := judgePromptBudget(promptSurface{100, 1000, 10}, b); len(f)+len(s) != 0 {
			t.Fatalf("equal measurement reported %q %q", f, s)
		}
	})
	t.Run("prompt: machine strings are neutralized", func(t *testing.T) {
		body := func(dir string) []byte {
			return []byte(`{"messages":[{"role":"system","content":"Working directory: ` + dir + `/repo\nPlatform: plan9/mips"}],"tools":[{"a":1}]}`)
		}
		short, err := measurePromptSurface(body("/t/1"), []string{"/t/1", "plan9/mips"}, typedPrompt)
		if err != nil {
			t.Fatal(err)
		}
		long, err := measurePromptSurface(body("/private/var/folders/x/T/Test123456789/001"), []string{"/private/var/folders/x/T/Test123456789/001", "plan9/mips"}, typedPrompt)
		if err != nil {
			t.Fatal(err)
		}
		if short != long || short.Tools != 1 {
			t.Fatalf("measurements differ by machine: %+v vs %+v", short, long)
		}
	})
	t.Run("binary: drift band", func(t *testing.T) {
		b := binaryBudget{Platform: "p/a", StrippedBytes: 1000, MaxDriftPercent: 2, Reason: "r"}
		for size, wantErr := range map[int64]string{1020: "", 980: "", 1021: "over its 1000 budget", 979: "under its 1000 budget"} {
			err := judgeBinaryBudget(size, b)
			if (wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wantErr)) {
				t.Errorf("size %d: err = %v, want %q", size, err, wantErr)
			}
		}
	})
}

// Text moved from the system message into another message is still sent with
// every session, so it still counts.
func TestPromptBytesOutsideTheSystemMessageCount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		messages [][2]string // role and content
		want     int
	}{
		{"system and the typed prompt", [][2]string{{"system", "abc"}, {"user", "hi"}}, 3},
		{"a second user message", [][2]string{{"system", "abc"}, {"user", "rules"}, {"user", "hi"}}, 8},
		{"a developer message", [][2]string{{"system", "abc"}, {"developer", "rules"}, {"user", "hi"}}, 8},
		{"text in front of the prompt", [][2]string{{"system", "abc"}, {"user", "rules hi"}}, 11},
		{"the prompt sent twice", [][2]string{{"user", "hi"}, {"user", "hi"}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var messages []map[string]string
			for _, m := range tc.messages {
				messages = append(messages, map[string]string{"role": m[0], "content": m[1]})
			}
			body, err := json.Marshal(map[string]any{"messages": messages})
			if err != nil {
				t.Fatal(err)
			}
			got, err := measurePromptSurface(body, nil, "hi")
			if err != nil {
				t.Fatal(err)
			}
			if got.SystemBytes != tc.want {
				t.Fatalf("bytes = %d, want %d", got.SystemBytes, tc.want)
			}
		})
	}
}
