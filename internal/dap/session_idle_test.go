package dap_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestStopWithNoActiveSessionSaysItIsStopped(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeDefault, false)
	mgr := env.newManager(t, "")
	out, err := mgr.StopTool(t.Context())
	if err != nil || !strings.Contains(out.Content, "no active debug session") || out.Summary != "already stopped" {
		t.Errorf("StopTool with no session = %+v, %v", out, err)
	}
	stopped, err := mgr.Stop(t.Context())
	if err != nil || stopped {
		t.Errorf("Stop with no session = %v, %v; want false, nil", stopped, err)
	}
	var nilMgr *dap.Manager
	stopped, err = nilMgr.Stop(t.Context())
	if err != nil || stopped {
		t.Errorf("Stop on nil = %v, %v; want false, nil", stopped, err)
	}
}

// Two agents that debug at once share the one session. Each has to know whose program it is, or
// it reads the stack of the other one as that of its own, and ends it when it is done.
func TestAnAgentIsKeptFromTheProgramOfAnother(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	reg := env.newRegistry(t, env.newManager(t, ""))
	call := func(name, tool, args string) tools.CallOutput {
		t.Helper()
		out, err := reg.Execute(tools.WithAgentContext(t.Context(), tools.AgentContext{Name: name}), tool, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := call("task-1", "debug_start", `{"program":"."}`); out.IsError {
		t.Fatalf("debug_start = %+v", out)
	}
	for tool, args := range map[string]string{
		"debug_start": `{"program":"."}`, "debug_stack": `{}`, "debug_continue": `{}`, "debug_step": `{"kind":"over"}`, "debug_eval": `{"expr":"x"}`,
		"debug_break": `{"file":"main.go","line":1,"log":"{x}"}`,
	} {
		if out := call("task-2", tool, args); !out.IsError || !strings.Contains(out.Content, "the agent task-1 debugs .") {
			t.Errorf("%s of another agent = %+v, want it refused", tool, out)
		}
	}
	for _, action := range []string{"remove", "list", "exceptions"} {
		if out := call("task-2", "debug_break", `{"action":"`+action+`"}`); !out.IsError || !strings.Contains(out.Content, "the agent task-1 debugs .") {
			t.Errorf("debug_break %s of another agent = %+v, want it refused", action, out)
		}
	}
	if out := call("task-1", "debug_stack", `{}`); out.IsError {
		t.Errorf("debug_stack of the agent itself = %+v", out)
	}
	if out := call("task-2", "debug_stop", `{}`); out.IsError {
		t.Errorf("debug_stop = %+v", out)
	}
	if out := call("task-2", "debug_start", `{"program":"."}`); out.IsError {
		t.Errorf("debug_start after the end of the session = %+v", out)
	}
}
