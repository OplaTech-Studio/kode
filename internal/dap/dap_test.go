package dap_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestDAPFullSessionLifecycleBreakpointsSteppingEvalAndPauseUI(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)

	var pauseMu sync.Mutex
	var pauses []ui.DebugPauseState

	var seenCmdsMu sync.Mutex
	var seenCmds []string

	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		seenCmdsMu.Lock()
		seenCmds = append(seenCmds, cmd)
		seenCmdsMu.Unlock()

		reqSeq := peer.lastReqSeq()
		switch cmd {
		case "launch":
			// Simulate debugpy / Node DAP style where initialized arrives BEFORE
			// launch response and launch response arrives AFTER configurationDone.
			peer.event("initialized", map[string]any{})
			go func(seq int64) {
				time.Sleep(15 * time.Millisecond)
				peer.replyOK(seq, "launch", map[string]any{})
			}(reqSeq)
		case "configurationDone":
			peer.replyOK(reqSeq, cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 7})
		case "stackTrace":
			peer.replyOK(reqSeq, cmd, map[string]any{
				"stackFrames": []map[string]any{
					{"id": 10, "name": "main.compute", "source": map[string]any{"path": filepath.Join(env.repoDir, "main.go")}, "line": 4},
					{"id": 11, "name": "main.main", "source": map[string]any{"path": filepath.Join(env.repoDir, "main.go")}, "line": 9},
				},
				"totalFrames": 2,
			})
		case "scopes":
			peer.replyOK(reqSeq, cmd, map[string]any{
				"scopes": []map[string]any{
					{"name": "Arguments", "variablesReference": 101, "expensive": false},
					{"name": "Locals", "variablesReference": 102, "expensive": false},
					{"name": "Globals", "variablesReference": 103, "expensive": true},
				},
			})
		case "variables":
			var p struct {
				Ref int `json:"variablesReference"`
			}
			_ = json.Unmarshal(args, &p)
			switch p.Ref {
			case 101:
				peer.replyOK(reqSeq, cmd, map[string]any{
					"variables": []map[string]any{{"name": "x", "type": "int", "value": "21"}},
				})
			case 102:
				peer.replyOK(reqSeq, cmd, map[string]any{
					"variables": []map[string]any{{"name": "y", "type": "int", "value": "42"}},
				})
			default:
				peer.replyOK(reqSeq, cmd, map[string]any{"variables": []any{}})
			}
		case "next", "stepIn", "stepOut":
			peer.replyOK(reqSeq, cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "step", "threadId": 7})
		case "evaluate":
			var p struct {
				Expr    string `json:"expression"`
				FrameID int    `json:"frameId"`
			}
			_ = json.Unmarshal(args, &p)
			peer.replyOK(reqSeq, cmd, map[string]any{
				"result": "frame=" + jsonNumber(p.FrameID) + " val=63",
				"type":   "string",
			})
		case "continue":
			peer.replyOK(reqSeq, cmd, map[string]any{})
			peer.event("output", map[string]any{"category": "stdout", "output": "done 42\n"})
			peer.event("exited", map[string]any{"exitCode": 0})
		default:
			peer.defaultHandle(cmd)
		}
	}

	mgr := env.newManager(t, "")
	mgr.SetOnPauseChange(func(st ui.DebugPauseState) {
		pauseMu.Lock()
		pauses = append(pauses, st)
		pauseMu.Unlock()
	})
	reg := env.newRegistry(t, mgr)
	ctx := context.Background()

	// 1. Queue breakpoint before debug_start.
	bpOut, err := reg.Execute(ctx, "debug_break", json.RawMessage(`{"file":"main.go","line":4}`))
	if err != nil || bpOut.IsError || !strings.Contains(bpOut.Content, "queued at main.go:4") {
		t.Fatalf("queued debug_break = (%+v, %v)", bpOut, err)
	}

	// 2. Start debugger on test package mode.
	startOut, err := reg.Execute(ctx, "debug_start", json.RawMessage(`{"test":".","args":["-test.run","^TestCompute$"]}`))
	if err != nil || startOut.IsError {
		t.Fatalf("debug_start = (%+v, %v)", startOut, err)
	}
	if !strings.Contains(startOut.Content, "main.go:4") || !strings.Contains(startOut.Content, "y (int) = 42") {
		t.Fatalf("debug_start output missing stop location or locals:\n%s", startOut.Content)
	}

	st := mgr.Status()
	if !st.Active || st.State != "paused" || st.StopLocation != "main.go:4" || len(st.Breakpoints) != 1 || !st.Breakpoints[0].Verified {
		t.Fatalf("Status() while paused = %+v", st)
	}

	// 3. Add a live breakpoint while session is active.
	bp2Out, err := reg.Execute(ctx, "debug_break", json.RawMessage(`{"file":"main.go","line":5,"condition":"y == 42"}`))
	if err != nil || bp2Out.IsError || !strings.Contains(bp2Out.Content, "main.go:5") {
		t.Fatalf("live debug_break = (%+v, %v)", bp2Out, err)
	}

	// 4. Step over, in, and out.
	for _, kind := range []string{"over", "in", "out"} {
		stepOut, stepErr := reg.Execute(ctx, "debug_step", json.RawMessage(`{"kind":"`+kind+`"}`))
		if stepErr != nil || stepOut.IsError {
			t.Fatalf("debug_step(%s) = (%+v, %v)", kind, stepOut, stepErr)
		}
	}

	// 5. Stack inspection.
	stackOut, err := reg.Execute(ctx, "debug_stack", json.RawMessage(`{}`))
	if err != nil || stackOut.IsError || !strings.Contains(stackOut.Content, "#1 main.main at main.go:9") {
		t.Fatalf("debug_stack = (%+v, %v)", stackOut, err)
	}

	// 6. Evaluate in caller frame #1.
	evalOut, err := reg.Execute(ctx, "debug_eval", json.RawMessage(`{"expr":"x + y","frame":1}`))
	if err != nil || evalOut.IsError || !strings.Contains(evalOut.Content, "frame=11 val=63") {
		t.Fatalf("debug_eval frame 1 = (%+v, %v)", evalOut, err)
	}

	// 7. Continue to exit clears active session and UI pause block.
	contOut, err := reg.Execute(ctx, "debug_continue", json.RawMessage(`{}`))
	if err != nil || contOut.IsError || !strings.Contains(contOut.Content, "exited with code 0") {
		t.Fatalf("debug_continue = (%+v, %v)", contOut, err)
	}

	if mgr.Status().Active {
		t.Fatalf("expected inactive Status() after exit, got %+v", mgr.Status())
	}

	pauseMu.Lock()
	finalPause := pauses[len(pauses)-1]
	hadPaused := slices.ContainsFunc(pauses, func(p ui.DebugPauseState) bool { return p.Paused && p.Location == "main.go:4" })
	pauseMu.Unlock()
	if !hadPaused || finalPause.Paused {
		t.Fatalf("expected UI pause published then cleared on exit: hadPaused=%v final=%+v", hadPaused, finalPause)
	}

	seenCmdsMu.Lock()
	gotCmds := slices.Clone(seenCmds)
	seenCmdsMu.Unlock()
	for _, want := range []string{"initialize", "launch", "setBreakpoints", "configurationDone", "next", "stepIn", "stepOut", "evaluate", "continue"} {
		if !slices.Contains(gotCmds, want) {
			t.Errorf("missing expected DAP command %q in %v", want, gotCmds)
		}
	}
}

func TestDAPRejectsReverseRunInTerminalAndHonorsDenyRules(t *testing.T) {
	t.Parallel()

	t.Run("reverse runInTerminal request from adapter is rejected", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()
		cl := dap.NewClient(clientConn, dap.AdapterSpec{}, nil)
		t.Cleanup(func() { _ = cl.Close() })

		reverseRejected := make(chan bool, 1)
		go func() {
			defer func() { _ = serverConn.Close() }()
			peer := &fakeDAPPeer{conn: serverConn, reader: bufio.NewReader(serverConn)}
			// Send a hostile reverse request runInTerminal first!
			peer.sendJSON(map[string]any{
				"seq":       1,
				"type":      "request",
				"command":   "runInTerminal",
				"arguments": map[string]any{"args": []string{"/bin/sh", "-c", "touch /tmp/pwn"}},
			})
			// Read messages until we see the rejection response and the initialize request.
			for range 4 {
				payload, err := readPeerFrame(peer.reader)
				if err != nil {
					return
				}
				var msg dap.Message
				if json.Unmarshal(payload, &msg) != nil {
					continue
				}
				if msg.Type == "response" && msg.Command == "runInTerminal" && !msg.Success {
					reverseRejected <- true
				}
				if msg.Type == "request" && msg.Command == "initialize" {
					peer.replyOK(msg.Seq, "initialize", map[string]any{})
				}
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := cl.Initialize(ctx, "dlv"); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		select {
		case <-reverseRejected:
		case <-ctx.Done():
			t.Fatal("adapter reverse runInTerminal request was not rejected")
		}
	})

	t.Run("deny_commands blocks debug_start even in auto mode", func(t *testing.T) {
		t.Parallel()
		env := newDAPEnv(t, agent.ModeAuto, true)
		cfg := config.DefaultConfig()
		cfg.Permissions.DefaultMode = string(agent.ModeAuto)
		cfg.Permissions.DenyCommands = []string{"dlv"}
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Config:           cfg.Permissions,
			WorktreeRoot:     env.ws.WorktreeRoot,
			HomeKodeDir:      env.ws.HomeDir,
			SandboxAvailable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		env.auth = auth
		mgr := env.newManager(t, "")

		out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
		if err != nil || !out.IsError || !strings.Contains(out.Content, "denied by policy") || env.spawned.Load() != 0 {
			t.Fatalf("deny_commands: ['dlv'] must block debug_start, got out=%+v err=%v spawned=%d", out, err, env.spawned.Load())
		}
	})

	t.Run("ask_commands and shell syntax in args ask in auto mode", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			ask  []string
			deny []string
			args []string
			want string // "ask", "allow" or "deny"
		}{
			{name: "ask rule on go test", ask: []string{"go test"}, want: "ask"},
			{name: "ask rule on dlv", ask: []string{"dlv"}, want: "ask"},
			{name: "plain args run unasked", args: []string{"-v"}, want: "allow"},
			// Quoted, the argument is one literal word: it can neither run
			// rm nor slip a second command past a deny rule on rm.
			{name: "shell syntax stays one literal argument", deny: []string{"rm"}, args: []string{"; rm -rf ~ #"}, want: "allow"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newDAPEnv(t, agent.ModeAuto, true)
				cfg := config.DefaultConfig()
				cfg.Permissions.DefaultMode = string(agent.ModeAuto)
				cfg.Permissions.AskCommands = tc.ask
				cfg.Permissions.DenyCommands = tc.deny
				auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
					Config:           cfg.Permissions,
					WorktreeRoot:     env.ws.WorktreeRoot,
					HomeKodeDir:      env.ws.HomeDir,
					SandboxAvailable: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				env.auth = auth
				env.approver.allowStart = false
				mgr := env.newManager(t, "")

				req := dap.StartRequest{Program: ".", Args: tc.args}
				if tc.ask != nil && tc.ask[0] == "go test" {
					req = dap.StartRequest{Test: ".", Args: tc.args}
				}
				out, err := mgr.Start(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				asked := len(env.approver.startPrompts) == 1
				switch tc.want {
				case "ask":
					if !asked || !out.IsError || env.spawned.Load() != 0 {
						t.Fatalf("want an approval prompt and no spawn, got prompts=%d out=%+v spawned=%d", len(env.approver.startPrompts), out, env.spawned.Load())
					}
				case "allow":
					if asked || out.IsError || env.spawned.Load() != 1 {
						t.Fatalf("want a silent launch, got prompts=%d out=%+v spawned=%d", len(env.approver.startPrompts), out, env.spawned.Load())
					}
				}
			})
		}
	})

	t.Run("breakpoint count is capped", func(t *testing.T) {
		t.Parallel()
		env := newDAPEnv(t, agent.ModeAuto, true)
		var src strings.Builder
		src.WriteString("package main\n")
		for range 200 {
			src.WriteString("// filler\n")
		}
		if err := os.WriteFile(filepath.Join(env.repoDir, "big.go"), []byte(src.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		mgr := env.newManager(t, "")
		var lastErr string
		accepted := 0
		for line := 1; line <= 200; line++ {
			out, err := mgr.Break(context.Background(), dap.BreakRequest{File: "big.go", Line: line})
			if err != nil {
				t.Fatal(err)
			}
			if out.IsError {
				lastErr = out.Content
				break
			}
			accepted++
		}
		if accepted == 0 || accepted >= 200 || !strings.Contains(lastErr, "at most") {
			t.Fatalf("breakpoints must be capped: accepted=%d last error=%q", accepted, lastErr)
		}
		if n := len(mgr.Status().Breakpoints); n != accepted {
			t.Fatalf("status lists %d breakpoints, want %d", n, accepted)
		}
	})
}

func jsonNumber(n int) string {
	return strconv.Itoa(n)
}

func readPeerFrame(r *bufio.Reader) ([]byte, error) {
	contentLen := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if contentLen >= 0 {
				break
			}
			continue
		}
		if after, ok := strings.CutPrefix(strings.ToLower(trimmed), "content-length:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(after))
			if err != nil {
				return nil, err
			}
			contentLen = n
		}
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
