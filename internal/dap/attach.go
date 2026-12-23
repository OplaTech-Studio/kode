package dap

import (
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// detachWait is how long an attached debugger gets to let go of the process.
// Killing it sooner could take the process along.
const detachWait = 5 * time.Second

// Attach debugs a process that is already running. That process is outside the
// sandbox and the debugger can make it do anything, so the user is asked every
// time, in every mode.
func (m *Manager) Attach(ctx context.Context, pid int) (tools.CallOutput, error) {
	if denied := m.refusal(ctx, "debug_attach"); denied != nil {
		return *denied, nil
	}
	proc, err := m.attachable(pid)
	if err != nil {
		return attachRefused(err)
	}
	specs := m.adaptersToAttach(proc.Executable)
	if len(specs) == 0 {
		return attachRefused(errors.New("no debug adapter can attach to it"))
	}
	ac := m.agentContext(ctx)
	attaches := specs[0]
	attaches.Commands = nil
	if _, denied := evaluateStartPolicy("debug_attach", ac.Authorizer, attaches, "attach", strconv.Itoa(pid), nil); denied != nil {
		return *denied, nil
	}
	resolved, err := m.installedAdapter(specs)
	if err != nil {
		return attachRefused(err)
	}
	resolved.Attach = true
	target := fmt.Sprintf("%d (%s)", pid, filepath.Base(proc.Executable))
	if out, err := m.ensureDebugTrusted(ctx, "debug_attach", resolved, "attach "+target); out != nil || err != nil {
		return deref(out), err
	}
	if out, err := m.authorizeAttach(ctx, ac, resolved, proc); out != nil || err != nil {
		return deref(out), err
	}
	// The process may have ended while the user was thinking, and its id may
	// belong to another one now.
	if now, err := m.attachable(pid); err != nil || now.Started != proc.Started || now.Executable != proc.Executable {
		return attachRefused(fmt.Errorf("process %d is no longer the one you were asked about", pid))
	}
	return m.open(ctx, opening{
		tool: "debug_attach", adapter: resolved, request: "attach", args: resolved.Spec.AttachArgs(pid),
		label: "attached to " + target, mode: "attach", target: target,
	})
}

func attachRefused(err error) (tools.CallOutput, error) {
	return errorOutput("debug_attach: " + ui.TermSafe(err.Error())), nil
}

// attachable looks up a process a debugger may attach to: one of this user
// that is not kode or what kode runs in, which would then wait for itself.
func (m *Manager) attachable(pid int) (procgroup.ProcessInfo, error) {
	proc, err := m.inspect(pid)
	if err != nil {
		return proc, err
	}
	if uid := os.Getuid(); proc.UID != uid || proc.EUID != uid {
		return proc, fmt.Errorf("process %d belongs to another user", pid)
	}
	if procgroup.IsSelfOrAncestor(pid) {
		return proc, fmt.Errorf("process %d is kode itself, or the shell or terminal it runs in", pid)
	}
	if proc.Executable == "" {
		return proc, fmt.Errorf("process %d does not tell which program it runs", pid)
	}
	self, err := os.Executable()
	if err != nil {
		return proc, err
	}
	if sameFile(self, proc.Executable) {
		return proc, fmt.Errorf("process %d is another kode", pid)
	}
	return proc, nil
}

func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// adaptersToAttach are the debuggers for a running program: Delve when Go built
// it, LLDB otherwise.
func (m *Manager) adaptersToAttach(executable string) []AdapterSpec {
	language := "native"
	if _, err := buildinfo.ReadFile(executable); err == nil {
		language = "go"
	}
	return slices.DeleteFunc(slices.Clone(m.adapters), func(s AdapterSpec) bool { return s.Language != language || s.AttachArgs == nil })
}

func (m *Manager) authorizeAttach(ctx context.Context, ac tools.AgentContext, resolved ResolvedAdapter, proc procgroup.ProcessInfo) (*tools.CallOutput, error) {
	reason := "this process runs outside the sandbox, and what the debugger reads from it goes to the model"
	if runtime.GOOS == "linux" {
		reason = "this process and the debugger run outside the sandbox, and what the debugger reads goes to the model"
	}
	code, allow := m.allowOutside(resolved.Spec.Language)
	out, err := m.askToStart(ctx, "debug_attach", ui.DebugStartPrompt{
		AgentName:   ac.Name,
		IsSubagent:  ac.IsSubagent,
		PID:         proc.PID,
		Target:      proc.Executable,
		Args:        tools.DescribeCommand(proc.Args),
		Adapter:     resolved.Spec.Name,
		Binary:      resolved.BinaryPath,
		Reason:      tools.HookAskReason(tools.HookForceAskFromContext(ctx), reason),
		Breakpoints: code,
	})
	if out == nil && err == nil {
		allow()
	}
	return out, err
}

// askToStart asks the user whether a debugger may start or attach. It returns
// nil when it may.
func (m *Manager) askToStart(ctx context.Context, tool string, req ui.DebugStartPrompt) (*tools.CallOutput, error) {
	if m.approver == nil || !m.approver.CanAnswer() {
		return &tools.CallOutput{
			Content: fmt.Sprintf("%s requires interactive approval (%s)", tool, ui.TermSafe(req.Reason)),
			Summary: "approval required",
			IsError: true,
		}, nil
	}
	what := strings.TrimSpace(req.Mode + " " + req.Target)
	if req.PID != 0 {
		what = strconv.Itoa(req.PID)
	}
	m.notifyApproval(ctx, fmt.Sprintf("Approve %s %s", tool, what))
	res, err := m.approver.ApproveDebugStart(ctx, req)
	if err != nil || res.Approved {
		return nil, err
	}
	msg := tool + " declined by user"
	if note := strings.TrimSpace(res.Feedback); note != "" {
		msg += ": " + ui.TermSafe(note)
	}
	return &tools.CallOutput{
		Content:      msg,
		Summary:      "declined",
		IsError:      true,
		UserRejected: true,
		Feedback:     res.Feedback,
	}, nil
}

// outsideReason is why an expression needs consent in a session attached to a
// process outside the sandbox. It is empty in any other, and for one that only
// reads.
func (m *Manager) outsideReason(pure bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil || !mayRunCode(m.session.client.attachedTo, pure) {
		return ""
	}
	return fmt.Sprintf("it may run code in process %s, outside the sandbox", m.session.target)
}

// mayRunCode reports whether an expression may run code in the process of that
// language a session is attached to, "" if it is not. Whether one only reads is
// only known for Go: C++ and Swift run functions of the program for plain
// operators.
func mayRunCode(attachedTo string, pure bool) bool {
	return attachedTo != "" && (!pure || attachedTo != "go")
}

// refusedByPolicy is the answer to a debugger start a rule denies.
func refusedByPolicy(tool string, plan agent.ShellPlan) *tools.CallOutput {
	return &tools.CallOutput{
		Content: tool + " denied by policy: " + ui.TermSafe(plan.Reason),
		Summary: "denied",
		IsError: true,
	}
}
