package agent

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// errStoppedByUser ends one sub-agent and not the turn it belongs to.
var errStoppedByUser = errors.New("stopped by the user")

// runningAgents holds the sub-agents that run now, by name, for the user to
// send them a message or stop them, and for the main agent to send one to those
// it does not wait for.
type runningAgents struct {
	mu   sync.Mutex
	runs map[string]*runningAgent
}

type runningAgent struct {
	ctx  context.Context
	stop context.CancelCauseFunc
	said []remark // not read yet
}

// remark is what a sub-agent is told while it runs, by the user or by the agent
// that started it.
type remark struct {
	text   string
	byUser bool
}

// start lists the sub-agent called name until end, or last, takes it off. One in
// the background is listed before its place is ready and once more when its turns
// begin: what it was told in between waits for it.
func (r *runningAgents) start(ctx context.Context, name string) context.Context {
	ctx, stop := context.WithCancelCause(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[string]*runningAgent)
	}
	run := r.runs[name]
	if run == nil {
		run = &runningAgent{}
		r.runs[name] = run
	}
	run.ctx, run.stop = ctx, stop
	return ctx
}

// end takes the sub-agent off the list and returns what it has not read.
func (r *runningAgents) end(name string) (unread []remark) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[name]; run != nil {
		unread = run.said
		run.stop(nil)
		delete(r.runs, name)
	}
	return unread
}

// tell has the sub-agent read what after its current step. It reports false when
// none runs under that name that will have another one.
func (r *runningAgents) tell(name string, what remark) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.runs[name]
	if run == nil || run.ctx.Err() != nil {
		return false
	}
	run.said = append(run.said, what)
	return true
}

// take returns what the sub-agent was told since the last call.
func (r *runningAgents) take(name string) []remark {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeLocked(name)
}

func (r *runningAgents) takeLocked(name string) (said []remark) {
	if run := r.runs[name]; run != nil {
		said, run.said = run.said, nil
	}
	return said
}

// last is take for a sub-agent that has answered. When there is nothing it
// takes no more messages, so none can be sent that it would never read.
func (r *runningAgents) last(name string) []remark {
	r.mu.Lock()
	defer r.mu.Unlock()
	said := r.takeLocked(name)
	if run := r.runs[name]; run != nil && len(said) == 0 {
		run.stop(nil)
		delete(r.runs, name)
	}
	return said
}

// TellSubagent sends text to the running sub-agent called name, which reads it
// after its current step. It reports false when none runs under that name.
func (s *SubagentExecutor) TellSubagent(name, text string) bool {
	return s != nil && strings.TrimSpace(text) != "" && s.running.tell(name, remark{text: text, byUser: true})
}

// StopSubagent stops the running sub-agent called name and nothing else: the
// agent that started it is told and goes on. It reports false when none runs
// under that name.
func (s *SubagentExecutor) StopSubagent(name string) bool {
	if s == nil {
		return false
	}
	s.background.update(func() {
		if t := s.background.find(name); t != nil {
			t.killed = t.killed || t.Running
		}
	})
	s.running.mu.Lock()
	defer s.running.mu.Unlock()
	run := s.running.runs[name]
	if run != nil {
		run.stop(errStoppedByUser)
	}
	return run != nil
}

// childOutcome is how a sub-agent ended.
type childOutcome struct {
	TurnOutcome
	stopped  bool     // by the user, who let the turn it belongs to go on
	lastSaid string   // its last reply
	told     []string // what the user said to it
}

// runTurns runs the turn of a sub-agent and then one for each message that was
// sent to it too late for the turn before. The agent that started it gets the
// answers of all of them: the first is the one it asked for.
func (s *SubagentExecutor) runTurns(parent context.Context, loop *Loop, start childStart, hooks TurnHooks) (out childOutcome, err error) {
	name, prompt := start.name, start.prompt
	ctx := s.running.start(parent, name)
	if !start.background { // runInBackground ends that one, and says what it has not read
		defer s.running.end(name)
	}
	hear := func(said []remark) (texts []string) {
		for _, what := range said {
			texts = append(texts, what.text)
			if what.byUser {
				out.told = append(out.told, what.text)
			}
		}
		return texts
	}
	// What the agent that started it says counts as much as what the user does: an
	// answer to it does not end the work.
	hooks.TakeUserMessages = func() []string { return hear(s.running.take(name)) }
	answers := "" // of the turns before this one
	for steps := 0; ; {
		var turn TurnOutcome
		turn, err = loop.RunTurn(llm.ForPart(ctx, "sub-agents"), prompt, hooks)
		steps += turn.Steps
		out.stopped = err != nil && parent.Err() == nil && errors.Is(context.Cause(ctx), errStoppedByUser)
		switch {
		case answers != "" && (out.stopped || err != nil && parent.Err() == nil):
			// It had answered; only what it was asked on top is missing.
			out.stopped = false
			answers += "[it did not get to answer what it was told last]"
			out.FinalMessage.Content, out.Steps = answers, steps
			return out, nil
		case out.stopped:
			out.TurnOutcome = turn
			out.Steps = steps
			return out, nil
		}
		out.TurnOutcome = turn
		out.FinalMessage.Content, out.Steps = answers+turn.FinalMessage.Content, steps
		if err != nil || out.StoppedByUser {
			return out, err
		}
		said := s.running.last(name)
		if len(said) == 0 {
			return out, nil
		}
		answers = strings.TrimSpace(out.FinalMessage.Content) + "\n\n"
		prompt = strings.Join(hear(said), "\n\n")
	}
}
