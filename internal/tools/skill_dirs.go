package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// inSkills lets a tool that only reads also work in the directories of skills.
// The tools that write do not have it: for them those stay outside.
type inSkills struct {
	Tool
	state *sharedFSState
	with  func(*sharedFSState) Tool
}

func readsSkills(st *sharedFSState, with func(*sharedFSState) Tool) Tool {
	return &inSkills{Tool: with(st), state: st, with: with}
}

// Deny implements Denier.
func (t *inSkills) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	st, ctx, done := t.state.forReading(ctx, raw)
	defer done()
	return denial(ctx, t.with(st), raw)
}

func (t *inSkills) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	st, ctx, done := t.state.forReading(ctx, raw)
	defer done()
	return t.with(st).Execute(ctx, raw)
}

// forReading returns s and ctx for a call of a reading tool. When the call names
// a place in a skill, they are a copy in which the directory of that skill
// counts as an added one, with the rules that hold there.
func (s *sharedFSState) forReading(ctx context.Context, raw json.RawMessage) (*sharedFSState, context.Context, func()) {
	var args struct{ Path, Pattern string }
	_ = json.Unmarshal(raw, &args) // the tool itself reports what is wrong
	place := strings.TrimSpace(cmp.Or(args.Path, args.Pattern))
	none := func() { /* nothing was opened */ }
	ac := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker)
	if _, ours := s.fileName(place); ours || !filepath.IsAbs(place) || ac.Authorizer == nil {
		return s, ctx, none
	}
	dir := ac.Authorizer.SkillDirOf(place)
	if dir == "" {
		return s, ctx, none
	}
	skill, err := openAddedDir(s.ws, dir)
	if err != nil {
		return s, ctx, none
	}
	done := func() { _ = skill.root.Close() }
	// A command left running may have put a link there while it was opened.
	opened, openedErr := skill.root.Stat(".")
	now, nowErr := os.Lstat(dir)
	if errors.Join(openedErr, nowErr) != nil || !os.SameFile(opened, now) || ac.Authorizer.SkillDirOf(place) != dir {
		done()
		return s, ctx, none
	}
	ac.Authorizer = ac.Authorizer.InSkillDirs(dir)
	return &sharedFSState{
		cfg: s.cfg, ws: s.ws, wsRoot: s.wsRoot, canonWorktree: s.canonWorktree, guards: s.guards,
		added:       []addedDir{skill},
		defaultAuth: s.defaultAuth, defaultTracker: s.defaultTracker,
		sandboxStatus: s.sandboxStatus, runner: s.runner, sleep: s.sleep,
	}, WithAgentContext(ctx, ac), done
}
