package main

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	suggestTimeout = 20 * time.Second
	// maxSuggestMisses is after how many failed requests in a row no more are
	// made: a model that cannot do it costs the same.
	maxSuggestMisses = 3
)

// suggester offers the user's likely next message once a turn is over, as Claude
// Code does.
type suggester struct {
	app     *app
	loop    *agent.Loop
	editor  *ui.Editor
	loopCmd *promptLoop
	screen  bool   // someone sees the input box
	mode    string // auto, on or off
	misses  atomic.Int32
	model   string // the misses are of
	told    bool   // that no more requests are made
}

func (s *suggester) afterTurn(ctx context.Context, outcome agent.TurnOutcome) {
	if main := s.app.LLMRouter.ModelsSnapshot().Main; main.Provider+" "+main.Model != s.model {
		s.model = main.Provider + " " + main.Model
		s.tryAgain()
	}
	if s.mode != config.SuggestionsOff && s.misses.Load() >= maxSuggestMisses && !s.told {
		s.told = true
		s.editor.SetNotice("suggested messages are paused, as the model gives none · /config sets them again")
	}
	if next := s.app.nextCommand.Load(); next != nil && s.mode != config.SuggestionsOff && s.screen {
		s.app.nextCommand.Store(nil)
		s.editor.Suggest(ctx, func(context.Context) string { return *next })
		return
	}
	if !s.wanted(outcome) {
		return
	}
	s.editor.Suggest(ctx, func(wanted context.Context) string {
		limited, cancel := context.WithTimeout(wanted, suggestTimeout)
		defer cancel()
		text, err := s.loop.SuggestPrompt(limited)
		switch {
		case err == nil:
			s.misses.Store(0)
		case wanted.Err() == nil: // the user did not cut it short
			s.misses.Add(1)
		}
		return text
	})
}

func (s *suggester) tryAgain() {
	s.misses.Store(0)
	s.told = false
}

// wanted leaves out the turns after which the user has something else to do than
// go on, and in auto mode those whose request the provider had not cached: the
// one for the suggestion sends all of it again.
func (s *suggester) wanted(outcome agent.TurnOutcome) bool {
	switch {
	case s.mode == config.SuggestionsOff, !s.screen, s.misses.Load() >= maxSuggestMisses:
		return false
	case outcome.Incomplete, outcome.HandedOver, outcome.StoppedByUser, s.app.Authorizer.Mode() == agent.ModePlan, s.loopCmd.prompt != "":
		return false
	}
	return s.mode == config.SuggestionsOn || outcome.HasUsage && 2*outcome.LastUsage.CachedInputTokens > outcome.LastUsage.InputTokens
}

// setting is the row of /config for it.
func (s *suggester) setting() slash.Setting {
	return slash.Setting{
		Key: "prompt_suggestions", Label: "Suggested messages",
		Choices: []slash.SettingChoice{
			{Value: config.SuggestionsAuto, Does: "after a turn, while the prompt cache makes them cheap"},
			{Value: config.SuggestionsOn, Does: "after every turn"},
			{Value: config.SuggestionsOff, Does: "never"},
		},
		Value: func() string { return s.mode },
		Set:   s.set,
	}
}

func (s *suggester) set(_ context.Context, mode string) (string, error) {
	path := filepath.Join(s.app.Workspace.HomeDir, "config.yaml")
	saved, err := config.SavePromptSuggestions(path, mode)
	s.mode = mode
	s.tryAgain()
	if mode == config.SuggestionsOff {
		s.editor.DropSuggestion()
	}
	msg := "suggested messages: " + mode + savedNote("ui.prompt_suggestions", mode, ui.ShortenPath(path, s.app.Workspace.UserHomeDir, 0), saved, err)
	if env := s.app.Config.UI.SuggestionsEnv; env != "" {
		msg += "\n" + env + " is set and decides at startup"
	}
	return msg, nil
}
