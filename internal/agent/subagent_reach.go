package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// errStoppedByUser ends one sub-agent and not the turn it belongs to.
var errStoppedByUser = errors.New("stopped by the user")

// runningAgents holds the sub-agents that run now, by name, for the user to
// send them a message or stop them.
type runningAgents struct {
	mu   sync.Mutex
	runs map[string]*runningAgent
}

type runningAgent struct {
	stop context.CancelCauseFunc
	said []string // by the user, not read yet
}

// start lists the sub-agent called name until end, or done, takes it off.
func (r *runningAgents) start(ctx context.Context, name string) context.Context {
	ctx, stop := context.WithCancelCause(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[string]*runningAgent)
	}
	r.runs[name] = &runningAgent{stop: stop}
	return ctx
}

func (r *runningAgents) end(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[name]; run != nil {
		run.stop(nil)
		delete(r.runs, name)
	}
}

// take returns what the user said to the sub-agent since the last call.
func (r *runningAgents) take(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.takeLocked(name)
}

func (r *runningAgents) takeLocked(name string) (said []string) {
	if run := r.runs[name]; run != nil {
		said, run.said = run.said, nil
	}
	return said
}

// last is take for a sub-agent that has answered. When there is nothing it
// takes no more messages, so none can be sent that it would never read.
func (r *runningAgents) last(name string) []string {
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
	if s == nil || strings.TrimSpace(text) == "" {
		return false
	}
	s.running.mu.Lock()
	defer s.running.mu.Unlock()
	run := s.running.runs[name]
	if run == nil {
		return false
	}
	run.said = append(run.said, text)
	return true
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
			t.killed = true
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

// runTurns runs the turn of a sub-agent and then one for each message the user
// sent it too late for the turn before. The agent that started it gets the
// answers of all of them: the first is the one it asked for.
func (s *SubagentExecutor) runTurns(parent context.Context, loop *Loop, name, prompt string, hooks TurnHooks) (out childOutcome, err error) {
	ctx := s.running.start(parent, name)
	defer s.running.end(name)
	hooks.TakeUserMessages = func() []string {
		said := s.running.take(name)
		out.told = append(out.told, said...)
		return said
	}
	answers := "" // of the turns before this one
	for steps := 0; ; {
		var turn TurnOutcome
		turn, err = loop.RunTurn(ctx, prompt, hooks)
		steps += turn.Steps
		out.stopped = err != nil && parent.Err() == nil && errors.Is(context.Cause(ctx), errStoppedByUser)
		switch {
		case answers != "" && (out.stopped || err != nil && parent.Err() == nil):
			// It had answered; only what the user asked on top is missing.
			out.stopped = false
			answers += "[it did not get to answer what the user told it last]"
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
		out.told = append(out.told, said...)
		answers = strings.TrimSpace(out.FinalMessage.Content) + "\n\n"
		prompt = strings.Join(said, "\n\n")
	}
}
