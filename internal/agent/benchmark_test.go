package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// meteredGateway simulates an OpenAI-compatible endpoint that computes deterministic
// prompt token counts (~4 bytes/token) and exact prefix-cache hits based on longest
// byte-identical message+tool prefixes across consecutive calls to the same model.
type meteredGateway struct {
	mu              sync.Mutex
	lastWireBlocks  map[string][]string
	totalPromptToks int
	totalCachedToks int
	totalOutputToks int
	calls           int
	responder       func(callNum int, req llm.ChatRequest) llm.Message
}

func newMeteredGateway(responder func(callNum int, req llm.ChatRequest) llm.Message) *meteredGateway {
	return &meteredGateway{
		lastWireBlocks: make(map[string][]string),
		responder:      responder,
	}
}

func (g *meteredGateway) StreamChat(ctx context.Context, req llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.ChatResponse{}, err
	}

	blocks := serializePrefixBlocks(req)
	g.mu.Lock()
	g.calls++
	callNum := g.calls
	prev := g.lastWireBlocks[req.Model]

	promptToks := 0
	cachedToks := 0
	prefixBroken := false
	for i, blk := range blocks {
		toks := (len(blk) + 3) / 4
		promptToks += toks
		if !prefixBroken && i < len(prev) && prev[i] == blk {
			cachedToks += toks
		} else {
			prefixBroken = true
		}
	}
	g.lastWireBlocks[req.Model] = blocks

	msg := g.responder(callNum, cloneChatReq(req))
	outBytes, _ := json.Marshal(msg)
	outToks := max(1, (len(outBytes)+3)/4)

	g.totalPromptToks += promptToks
	g.totalCachedToks += cachedToks
	g.totalOutputToks += outToks
	g.mu.Unlock()

	if onEvent != nil && msg.Content != "" {
		if err := onEvent(llm.StreamEvent{TextDelta: msg.Content}); err != nil {
			return llm.ChatResponse{}, err
		}
	}
	return llm.ChatResponse{
		Message: msg,
		Usage: llm.TokenUsage{
			InputTokens:       promptToks,
			CachedInputTokens: cachedToks,
			OutputTokens:      outToks,
		},
		HasUsage: true,
	}, nil
}

func (*meteredGateway) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func serializePrefixBlocks(req llm.ChatRequest) []string {
	toolsJSON, _ := json.Marshal(req.Tools)
	blocks := make([]string, 0, 1+len(req.Messages))
	blocks = append(blocks, "tools:"+string(toolsJSON))
	for _, m := range req.Messages {
		b, _ := json.Marshal(m)
		blocks = append(blocks, string(b))
	}
	return blocks
}

func seedBenchmarkRepository(tb testing.TB, root string) string {
	tb.Helper()
	for idx, rel := range benchmarkFiles {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			tb.Fatal(err)
		}
		var sb strings.Builder
		_, _ = fmt.Fprintf(&sb, "package pkg%d\n\n", idx)
		for line := 1; line <= 180; line++ {
			if rel == "internal/httpclient/retry.go" && line == 42 {
				sb.WriteString("func RetryWithBackoff(attempt int) int { return attempt * 10 }\n")
			} else {
				_, _ = fmt.Fprintf(&sb, "// module %s documentation and implementation line %03d with realistic payload width\n", rel, line)
			}
		}
		if err := os.WriteFile(full, []byte(sb.String()), 0o644); err != nil {
			tb.Fatal(err)
		}
	}

	var noisyLog []string
	for i := 1; i <= 360; i++ {
		if i == 182 {
			noisyLog = append(noisyLog, benchmarkFailingLine)
		} else {
			noisyLog = append(noisyLog, fmt.Sprintf("=== RUN   TestPackageSuiteCase%03d\n--- PASS: TestPackageSuiteCase%03d (0.01s)", i, i))
		}
	}
	return strings.Join(noisyLog, "\n") + "\n"
}

// TestTokenSavingsAgainstStablePrefixBaseline runs the same 6-turn coding task
// (find a symbol across 8 files, edit it, run a noisy failing test, read two more
// files, two closing turns) twice against the metering gateway:
//
//   - baseline: the plain ReAct loop with the same stable DefaultSystemPrompt, so
//     its prefix caches exactly like kode's; no output truncation, no sub-agent,
//     no batch pruning;
//   - kode: explore_codebase on an isolated sub-agent context, the Smart Output
//     Truncator on the bash log, and 60% batch pruning.
//
// Raw prompt tokens and uncached prompt tokens are asserted separately because
// the optimizations trade them differently: sub-agent isolation, truncation and
// pruning shrink what is sent, but against a baseline whose stable prefix
// already caches well they do not lower what is billed uncached (see the
// constants for the measured numbers). The thresholds sit outside the measured
// values with margin; the fixture was not tuned to reach them.
func TestTokenSavingsAgainstStablePrefixBaseline(t *testing.T) {
	t.Parallel()

	baseline := runBaselineTraditionalWorkflow(t)
	kode := runOptimizedKodeWorkflow(t)

	rawReductionPct := (1.0 - float64(kode.raw)/float64(baseline.raw)) * 100.0
	uncachedReductionPct := (1.0 - float64(kode.uncached())/float64(baseline.uncached())) * 100.0

	t.Logf("token benchmark, 6-turn coding task, stable system prompt on both sides:")
	t.Logf("  baseline: prompt_tokens=%d cached=%d uncached=%d", baseline.raw, baseline.cached, baseline.uncached())
	t.Logf("  kode:     prompt_tokens=%d cached=%d uncached=%d prunes=%d", kode.raw, kode.cached, kode.uncached(), kode.prunes)
	t.Logf("  reduction: raw=%.1f%% uncached=%.1f%%", rawReductionPct, uncachedReductionPct)

	// The bash step must really run in both workflows: the full log in the
	// baseline, the truncated log with the failing line kept in kode.
	if !strings.Contains(baseline.bashOutput, "TestPackageSuiteCase200") || strings.Contains(baseline.bashOutput, "[output truncated") {
		t.Fatalf("baseline bash result is not the full test log:\n%.400s", baseline.bashOutput)
	}
	if !strings.Contains(kode.bashOutput, "[output truncated") ||
		!strings.Contains(kode.bashOutput, benchmarkFailingLine) ||
		strings.Contains(kode.bashOutput, "TestPackageSuiteCase200") {
		t.Fatalf("kode bash result is not the truncated log with the failing line kept:\n%s", kode.bashOutput)
	}
	if len(kode.bashOutput)*4 > len(baseline.bashOutput) {
		t.Fatalf("truncated bash log = %d bytes, want under a quarter of the full %d bytes", len(kode.bashOutput), len(baseline.bashOutput))
	}
	// The 14,000-token window is what makes Turn 4's reads cross 60%.
	if kode.prunes == 0 {
		t.Fatalf("kode workflow never batch-pruned; the context window no longer exercises pruning")
	}
	if baseline.prunes != 0 {
		t.Fatalf("baseline pruned %d times, want 0 (auto budget disabled)", baseline.prunes)
	}

	if rawReductionPct < minRawReductionPct {
		t.Fatalf("raw prompt token reduction = %.1f%%, want >= %.1f%% (baseline=%d, kode=%d)",
			rawReductionPct, minRawReductionPct, baseline.raw, kode.raw)
	}
	if -uncachedReductionPct > maxUncachedIncreasePct {
		t.Fatalf("uncached prompt tokens = %.1f%% above the baseline, want at most +%.1f%% (baseline=%d, kode=%d)",
			-uncachedReductionPct, maxUncachedIncreasePct, baseline.uncached(), kode.uncached())
	}
}

func runSteadyStatePromptCacheSession(tb testing.TB, freezePrefix bool) (totalPromptTokens, cachedTokens int) {
	tb.Helper()
	base := tb.TempDir()
	repo := filepath.Join(base, "repo")
	home := filepath.Join(base, "home", ".kode")
	_ = os.MkdirAll(repo, 0o755)
	_ = os.MkdirAll(home, 0o700)
	seedBenchmarkRepository(tb, repo)

	ws, err := config.ResolveWorkspace(repo, home)
	if err != nil {
		tb.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = wsRoot.Close() })

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:            "zsh",
		Config:           config.PermissionsConfig{DefaultMode: "acceptEdits"},
		WorktreeRoot:     ws.WorktreeRoot,
		HomeKodeDir:      ws.HomeDir,
		SandboxAvailable: true,
	})
	if err != nil {
		tb.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = reg.Close() })

	gw := newMeteredGateway(func(callNum int, req llm.ChatRequest) llm.Message {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == llm.RoleUser && strings.Contains(last.Content, "Step 1") {
			return llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{
					{ID: "c_read", Name: "read_file", Arguments: `{"path":"internal/httpclient/retry.go","start_line":1,"end_line":80}`},
				},
			}
		}
		return llm.Message{Role: llm.RoleAssistant, Content: fmt.Sprintf("Acknowledged step call %d.", callNum)}
	})

	router := newFakeModelRouter(gw, gw, 128000)
	exec := tools.AsAgentExecutor(reg)
	if freezePrefix {
		sess, err := agent.NewSession(agent.SessionOptions{
			Prefix: agent.PrefixOptions{
				BaseSystemPrompt: agent.DefaultSystemPrompt,
				Tools:            exec.Specs(),
			},
		})
		if err != nil {
			tb.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
		for step := 1; step <= 10; step++ {
			if _, err := loop.RunTurn(context.Background(), fmt.Sprintf("Step %d: analyze retry behavior", step), agent.TurnHooks{}); err != nil {
				tb.Fatalf("frozen step %d: %v", step, err)
			}
		}
		return gw.totalPromptToks, gw.totalCachedToks
	}

	var history []llm.Message
	for step := 1; step <= 10; step++ {
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
			BaseSystemPrompt: fmt.Sprintf("%s\nTurn timestamp: 2026-12-16T10:00:%02dZ", agent.DefaultSystemPrompt, step),
			Tools:            exec.Specs(),
		})
		if err != nil {
			tb.Fatal(err)
		}
		sess, err := agent.NewSession(agent.SessionOptions{
			PrebuiltSnapshot: &snap,
			InitialHistory:   history,
		})
		if err != nil {
			tb.Fatal(err)
		}
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
		if _, err := loop.RunTurn(context.Background(), fmt.Sprintf("Step %d: analyze retry behavior", step), agent.TurnHooks{}); err != nil {
			tb.Fatalf("mutated step %d: %v", step, err)
		}
		history = sess.History()
	}
	return gw.totalPromptToks, gw.totalCachedToks
}

func BenchmarkPromptCacheHitRatio(b *testing.B) {
	var sumPrompt, sumCached float64
	b.ResetTimer()
	for range b.N {
		p, c := runSteadyStatePromptCacheSession(b, true)
		sumPrompt += float64(p)
		sumCached += float64(c)
	}
	b.StopTimer()
	if b.N > 0 && sumPrompt > 0 {
		b.ReportMetric((sumCached/sumPrompt)*100.0, "cache_hit_pct")
		b.ReportMetric(sumPrompt/float64(b.N), "prompt_toks/session")
	}
}

func BenchmarkPromptCacheAndTokenSavings(b *testing.B) {
	var sumBaseRaw, sumBaseUncached, sumOptRaw, sumOptCached, sumOptUncached float64
	b.ResetTimer()
	for range b.N {
		base := runBaselineTraditionalWorkflow(b)
		opt := runOptimizedKodeWorkflow(b)
		sumBaseRaw += float64(base.raw)
		sumBaseUncached += float64(base.uncached())
		sumOptRaw += float64(opt.raw)
		sumOptCached += float64(opt.cached)
		sumOptUncached += float64(opt.uncached())
	}
	b.StopTimer()
	if b.N > 0 && sumBaseRaw > 0 && sumOptRaw > 0 {
		b.ReportMetric((sumOptCached/sumOptRaw)*100.0, "cache_hit_pct")
		b.ReportMetric((1.0-sumOptRaw/sumBaseRaw)*100.0, "raw_savings_pct")
		b.ReportMetric((1.0-sumOptUncached/sumBaseUncached)*100.0, "uncached_savings_pct")
		b.ReportMetric(sumOptRaw/float64(b.N), "opt_prompt_toks/op")
	}
}

const (
	// benchmarkFailingLine is the one diagnostic buried in the noisy test log;
	// the truncator must keep it.
	benchmarkFailingLine = "internal/httpclient/retry_test.go:182:14: error: expected ctx.Err() check before backoff timer"

	// Measured on this fixture: raw prompt tokens 77.4% lower than the
	// baseline, uncached prompt tokens 10.2% higher. With pruning off the
	// uncached totals are level (kode 0.7% lower: the truncated log offsets the
	// sub-agent's own prefix and the second read of the edited file); the prune
	// rewrites history once, and that cache miss is the 10%.
	minRawReductionPct     = 60.0
	maxUncachedIncreasePct = 25.0
)

var benchmarkFiles = []string{
	"internal/httpclient/retry.go",
	"internal/httpclient/sse.go",
	"internal/httpclient/client.go",
	"internal/llm/router.go",
	"internal/llm/openai/stream.go",
	"internal/procgroup/runner.go",
	"internal/config/loader.go",
	"internal/sqlite/store.go",
}

// workflowResult is what one 6-turn run cost and what its bash step returned.
type workflowResult struct {
	raw        int
	cached     int
	prunes     int
	bashOutput string
}

func (r workflowResult) uncached() int { return r.raw - r.cached }

// benchmarkEnv is the seeded repository, authorizer and core tool registry a
// workflow runs against. The OS sandbox is reported available and the command
// runner is stubbed with the noisy test log, so the bash tool takes its normal
// allow path and its output goes through the registry's Truncator.
type benchmarkEnv struct {
	ws   config.WorkspacePaths
	auth *agent.Authorizer
	reg  *tools.Registry
}

func newBenchmarkEnv(tb testing.TB, trunc tools.TruncatorOptions) benchmarkEnv {
	tb.Helper()
	base := tb.TempDir()
	repo := filepath.Join(base, "repo")
	home := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		tb.Fatal(err)
	}
	noisyTestLog := seedBenchmarkRepository(tb, repo)

	ws, err := config.ResolveWorkspace(repo, home)
	if err != nil {
		tb.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = wsRoot.Close() })

	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Shell:            "zsh",
		Config:           config.PermissionsConfig{DefaultMode: "acceptEdits", AllowCommands: []string{"go test"}},
		WorktreeRoot:     ws.WorktreeRoot,
		HomeKodeDir:      ws.HomeDir,
		SandboxAvailable: true,
	})
	if err != nil {
		tb.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		ReadTracker:   tools.NewReadTracker(),
		SandboxStatus: sandbox.Status{Available: true, Backend: "benchmark-stub"},
		Truncator:     trunc,
		Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte(noisyTestLog), ExitCode: 1}, nil
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = reg.Close() })
	return benchmarkEnv{ws: ws, auth: auth, reg: reg}
}

// runTurns drives 6 user turns and collects the bash result and prune count.
func runTurns(tb testing.TB, loop *agent.Loop, gw *meteredGateway) workflowResult {
	tb.Helper()
	var (
		mu  sync.Mutex
		res workflowResult
	)
	hooks := agent.TurnHooks{
		OnToolDone: func(ev agent.ToolEvent, out agent.ToolResult) {
			if ev.ToolName == "bash" {
				mu.Lock()
				res.bashOutput = out.Content
				mu.Unlock()
			}
		},
		OnBudgetAction: func(a agent.BudgetAction) {
			if a.Kind == agent.BudgetActionPruned {
				mu.Lock()
				res.prunes++
				mu.Unlock()
			}
		},
	}
	for turn := 1; turn <= 6; turn++ {
		if _, err := loop.RunTurn(context.Background(), fmt.Sprintf("Turn %d user task", turn), hooks); err != nil {
			tb.Fatalf("turn %d: %v", turn, err)
		}
	}
	res.raw, res.cached = gw.totalPromptToks, gw.totalCachedToks
	return res
}

func readAllCalls(idPrefix string) []llm.ToolCall {
	calls := make([]llm.ToolCall, len(benchmarkFiles))
	for i, f := range benchmarkFiles {
		calls[i] = llm.ToolCall{
			ID:        fmt.Sprintf("%s_%d", idPrefix, i),
			Name:      "read_file",
			Arguments: fmt.Sprintf(`{"path":%q,"start_line":1,"end_line":200}`, f),
		}
	}
	return calls
}

const benchmarkEditArgs = `{"path":"internal/httpclient/retry.go","old_text":"func RetryWithBackoff(attempt int) int { return attempt * 10 }","new_text":"func RetryWithBackoff(attempt int) int { return attempt * 20 }"}`

// runBaselineTraditionalWorkflow is the plain ReAct loop: the main context reads
// all 8 files itself, tool output is effectively untruncated, and the auto
// budget (pruning, compaction) is off. Its system prompt is the same stable
// DefaultSystemPrompt kode uses, so prefix caching is equal on both sides.
func runBaselineTraditionalWorkflow(tb testing.TB) workflowResult {
	tb.Helper()
	env := newBenchmarkEnv(tb, tools.TruncatorOptions{MaxBytes: 1 << 20, MaxLines: 100000})

	gw := newMeteredGateway(func(_ int, req llm.ChatRequest) llm.Message {
		last := req.Messages[len(req.Messages)-1]
		if last.Role != llm.RoleUser {
			return llm.Message{Role: llm.RoleAssistant, Content: "Completed step analysis."}
		}
		switch {
		case strings.Contains(last.Content, "Turn 1"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: readAllCalls("b1")}
		case strings.Contains(last.Content, "Turn 2"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "b2_edit", Name: "edit_file", Arguments: benchmarkEditArgs},
			}}
		case strings.Contains(last.Content, "Turn 3"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "b3_test", Name: "bash", Arguments: `{"command":"go test ./..."}`},
			}}
		case strings.Contains(last.Content, "Turn 4"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "b4_read1", Name: "read_file", Arguments: `{"path":"internal/llm/router.go","start_line":1,"end_line":200}`},
				{ID: "b4_read2", Name: "read_file", Arguments: `{"path":"internal/sqlite/store.go","start_line":1,"end_line":200}`},
			}}
		default:
			return llm.Message{Role: llm.RoleAssistant, Content: "Completed step analysis."}
		}
	})

	router := newFakeModelRouter(gw, gw, 200000)
	exec := tools.AsAgentExecutor(env.reg)
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: agent.DefaultSystemPrompt,
			Tools:            exec.Specs(),
		},
		DisableAutoBudget: true,
	})
	if err != nil {
		tb.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
	return runTurns(tb, loop, gw)
}

// runOptimizedKodeWorkflow does the same work with kode's optimizations on:
// explore_codebase reads the same 8 files inside an isolated fast-model
// context and returns only its answer, the bash log is cut to 30 lines with the
// failing line kept, and 60% batch pruning runs.
func runOptimizedKodeWorkflow(tb testing.TB) workflowResult {
	tb.Helper()
	env := newBenchmarkEnv(tb, tools.TruncatorOptions{MaxBytes: 2048, MaxLines: 30})

	gw := newMeteredGateway(func(_ int, req llm.ChatRequest) llm.Message {
		sys := req.Messages[0].Content
		last := req.Messages[len(req.Messages)-1]

		if strings.Contains(sys, "read-only codebase explorer") {
			if last.Role == llm.RoleUser {
				return llm.Message{Role: llm.RoleAssistant, ToolCalls: readAllCalls("exp")}
			}
			return llm.Message{Role: llm.RoleAssistant, Content: "RetryWithBackoff is defined at internal/httpclient/retry.go:42."}
		}

		switch {
		case last.Role == llm.RoleUser && strings.Contains(last.Content, "Turn 1"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "k1_exp", Name: "explore_codebase", Arguments: `{"query":"locate RetryWithBackoff"}`},
			}}
		case last.Role == llm.RoleUser && strings.Contains(last.Content, "Turn 2"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "k2_read", Name: "read_file", Arguments: `{"path":"internal/httpclient/retry.go","start_line":1,"end_line":200}`},
			}}
		case last.Role == llm.RoleTool && last.ToolCallID == "k2_read":
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "k2_edit", Name: "edit_file", Arguments: benchmarkEditArgs},
			}}
		case last.Role == llm.RoleUser && strings.Contains(last.Content, "Turn 3"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "k3_test", Name: "bash", Arguments: `{"command":"go test ./..."}`},
			}}
		case last.Role == llm.RoleUser && strings.Contains(last.Content, "Turn 4"):
			return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "k4_read1", Name: "read_file", Arguments: `{"path":"internal/llm/router.go","start_line":1,"end_line":200}`},
				{ID: "k4_read2", Name: "read_file", Arguments: `{"path":"internal/sqlite/store.go","start_line":1,"end_line":200}`},
			}}
		default:
			return llm.Message{Role: llm.RoleAssistant, Content: "Completed step analysis."}
		}
	})

	// A 14,000-token window makes Turn 4's two full reads cross the 60% batch
	// prune threshold; the test asserts that a prune happened.
	router := newFakeModelRouter(gw, gw, 14000)
	fullExec := agent.NewExecutorWithSubagents(tools.AsAgentExecutor(env.reg), agent.SubagentOptions{
		Router:           router,
		ParentAuthorizer: env.auth,
		WorktreeRoot:     env.ws.WorktreeRoot,
		ScopeBinder:      tools.BindSubagentScope,
	})
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix: agent.PrefixOptions{
			BaseSystemPrompt: agent.DefaultSystemPrompt,
			Tools:            fullExec.Specs(),
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: fullExec})
	return runTurns(tb, loop, gw)
}
