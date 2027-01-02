package dap

import (
	"context"
	"fmt"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// StopTool handles the debug_stop tool call.
func (m *Manager) StopTool(ctx context.Context) (tools.CallOutput, error) {
	if denied := m.refusal(ctx, "debug_stop"); denied != nil {
		return *denied, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	// How the target ended is read before the teardown, which ends it itself.
	var rt RuntimeState
	m.mu.Lock()
	cur := m.session
	m.mu.Unlock()
	if cur != nil {
		rt = cur.client.settledState(ctx)
	}

	sess, err := m.stopCurrent()
	if sess == nil {
		return tools.CallOutput{
			Content: "no active debug session",
			Summary: "already stopped",
		}, nil
	}
	body := "debug session stopped and debuggee process group terminated"
	if sess.adapter.Attach {
		body = "detached from process " + sess.target
		if err != nil {
			body = fmt.Sprintf("debugger stopped, but it did not confirm that it let go of process %s, which may have ended: %s", sess.target, sanitizeInline(err.Error(), 200))
		}
	}
	if rt.Terminated || rt.Exited {
		body = "debug session stopped: " + howItEnded(rt)
	}
	if sess.owner != m.agentContext(ctx).Name {
		return tools.CallOutput{Content: body, Summary: "stopped"}, nil // what it printed is for the other agent
	}
	content := sess.client.withOutput(body)
	if content != body {
		content = wrapUntrustedDebuggerOutput("stopped_session", content)
	}
	return tools.CallOutput{Content: content, Summary: "stopped"}, nil
}

// Stop disconnects and kills the active debug session (if any) and clears the
// UI pause block. It returns true when an active session was stopped.
func (m *Manager) Stop(_ context.Context) (bool, error) {
	if m == nil {
		return false, nil
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	sess, _ := m.stopCurrent()
	return sess != nil, nil
}

// stopCurrent tears down the active session, if any, and returns it with the
// error of teardownSession. The caller holds opMu.
func (m *Manager) stopCurrent() (*activeSession, error) {
	m.mu.Lock()
	sess := m.detachSessionLocked()
	m.mu.Unlock()

	m.publishPause(ui.DebugPauseState{})
	return sess, m.teardownSession(sess)
}

// usedByOther refuses what is about the program of another agent. All agents in a worktree
// share one session, and the stack of somebody else's program would look like that of their own.
func (m *Manager) usedByOther(ctx context.Context, sess *activeSession) *tools.CallOutput {
	if sess == nil || sess.owner == m.agentContext(ctx).Name {
		return nil
	}
	out := errorOutput(fmt.Sprintf("the debugger is in use: the agent %s debugs %s, and only one program can be debugged at a time; debug_stop ends that session if nobody needs it any more",
		ui.TermSafe(sess.owner), ui.TermSafe(sess.target)))
	return &out
}

// inUse is usedByOther for the session that there is now.
func (m *Manager) inUse(ctx context.Context) *tools.CallOutput {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	sess := m.session
	m.mu.Unlock()
	return m.usedByOther(ctx, sess)
}

// ended reports whether nothing of a session is left to look at.
func (s *activeSession) ended(ctx context.Context) bool {
	if s.client.Dead() {
		return true
	}
	rt := s.client.settledState(ctx)
	return rt.Terminated || rt.Exited
}

// runningSession is the session whose target runs at the moment, or nil.
func (m *Manager) runningSession(ctx context.Context) *activeSession {
	m.mu.Lock()
	sess := m.session
	m.mu.Unlock()
	if sess == nil || m.usedByOther(ctx, sess) != nil || sess.ended(ctx) || sess.client.State().Paused {
		return nil
	}
	return sess
}

func (m *Manager) requirePausedSession(ctx context.Context) (*activeSession, int, *tools.CallOutput) {
	m.mu.Lock()
	sess := m.session
	m.mu.Unlock()
	if used := m.usedByOther(ctx, sess); used != nil {
		return nil, 0, used
	}
	var rt RuntimeState
	if sess != nil {
		rt = sess.client.settledState(ctx)
		// An ended target is reported also when the adapter is gone with it.
		if rt.Terminated || rt.Exited {
			out := m.finishSession(sess, rt, "debug session has already exited")
			out.IsError = true
			return nil, 0, &out
		}
	}
	if sess == nil {
		out := errorOutput("no active debug session (call debug_start first)")
		return nil, 0, &out
	}
	if sess.client.Dead() {
		m.cleanupFinishedSession(sess)
		out := errorOutput(wrapUntrustedDebuggerOutput("session_ended", sess.client.withOutput("the debugger itself has ended in the middle, and the program with it; debug_start begins anew")))
		return nil, 0, &out
	}
	if !rt.Paused {
		out := errorOutput("debug target is running, not paused; debug_continue waits for its next stop")
		return nil, 0, &out
	}
	threadID := rt.ThreadID
	if threadID <= 0 {
		tCtx, cancel := context.WithTimeout(ctx, m.callWait)
		threads, err := sess.client.Threads(tCtx)
		cancel()
		if err == nil && len(threads) > 0 {
			threadID = threads[0].ID
		} else {
			threadID = 1
		}
	}
	return sess, threadID, nil
}

// resume lets the paused target run and reports its next stop or its end.
func (m *Manager) resume(ctx context.Context, sess *activeSession, tool, action string, request func(context.Context) error) (tools.CallOutput, error) {
	m.mu.Lock()
	pause := sess.pauseState
	m.mu.Unlock()
	m.clearSessionPause(sess)

	callCtx, cancel := context.WithTimeout(ctx, m.callWait)
	sinceSeq, err := sess.client.resume(callCtx, request)
	cancel()
	if err != nil {
		paused := sess.client.State().Paused
		if paused {
			m.setSessionPause(sess, pause)
		}
		if ctx.Err() != nil {
			if !paused { // it may run by now, as in awaitStopAndFormat
				m.cleanupFinishedSession(sess)
			}
			return tools.CallOutput{}, ctx.Err()
		}
		return errorOutput(tool + " failed: " + sanitizeInline(err.Error(), 320)), nil
	}
	return m.awaitStopAndFormat(ctx, sess, sinceSeq, action)
}

// finishSession tears down a session whose target has ended and returns how it
// ended, after label, with the output it printed.
func (m *Manager) finishSession(sess *activeSession, rt RuntimeState, label string) tools.CallOutput {
	if sess.root != nil {
		// The first session ends last, after the rest of the output.
		waitCtx, cancel := context.WithTimeout(sess.procCtx, time.Second)
		_, _ = sess.root.WaitStateSince(waitCtx, 0)
		cancel()
	}
	label = m.withUnplaced(sess, label+": "+howItEnded(rt), true)
	m.cleanupFinishedSession(sess)
	summary := "exited"
	if rt.Exited {
		summary = fmt.Sprintf("exited (%d)", rt.ExitCode)
	}
	return tools.CallOutput{
		Content: wrapUntrustedDebuggerOutput("exited", sess.client.withOutput(label)),
		Summary: summary,
	}
}

func howItEnded(rt RuntimeState) string {
	if rt.Exited {
		return fmt.Sprintf("target exited with code %d", rt.ExitCode)
	}
	return "target exited"
}

func (m *Manager) cleanupFinishedSession(sess *activeSession) {
	m.mu.Lock()
	current := m.session == sess
	if current {
		_ = m.detachSessionLocked()
	}
	m.mu.Unlock()
	if current {
		m.publishPause(ui.DebugPauseState{})
	}
	_ = m.teardownSession(sess)
}
