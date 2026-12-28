package config

import (
	"errors"
	"fmt"
	"strings"
)

// Terminal renderers for ui.tui.
const (
	TUIFullscreen = "fullscreen"
	TUIClassic    = "classic"
)

// UIConfig holds terminal display settings. Only ~/.kode/config.yaml sets it.
type UIConfig struct {
	// TUI picks the renderer of an interactive session on a terminal:
	// fullscreen (the default) or classic, the inline one. -p and output that
	// is not a terminal always use classic.
	TUI string `yaml:"tui"`
	// TUIEnv names the environment variable that forced TUI, if any.
	TUIEnv string `yaml:"-"`
	// PromptSuggestions offers the user's likely next message in the input box
	// after a turn: auto (the default) while the provider's prompt cache makes it
	// cheap, on after every turn, or off.
	PromptSuggestions string `yaml:"prompt_suggestions"`
	// SuggestionsEnv names the environment variable that decided it, if any.
	SuggestionsEnv string `yaml:"-"`
	// Bell rings when a long turn ends or a question opens and no key was
	// pressed for a while.
	Bell bool `yaml:"bell"`
	// MemoryGraph is how /memory graph looks: classic (the default), of characters,
	// or modern, a picture, where the terminal shows pictures.
	MemoryGraph string `yaml:"memory_graph"`
}

// Values of ui.memory_graph.
const (
	MemoryGraphClassic = "classic"
	MemoryGraphModern  = "modern"
)

// Values of ui.prompt_suggestions.
const (
	SuggestionsAuto = "auto"
	SuggestionsOn   = "on"
	SuggestionsOff  = "off"
)

// suggestionsMode reads a value of ui.prompt_suggestions, where true and false
// stand for on and off.
func suggestionsMode(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "":
		return SuggestionsAuto, nil
	case SuggestionsAuto, SuggestionsOn, SuggestionsOff:
		return v, nil
	case "true", "1":
		return SuggestionsOn, nil
	case "false", "0":
		return SuggestionsOff, nil
	}
	return "", fmt.Errorf("ui.prompt_suggestions %q: want auto, on or off", raw)
}

func (u UIConfig) validate() error {
	var errs []error
	switch u.TUI {
	case "", TUIFullscreen, TUIClassic:
	default:
		errs = append(errs, fmt.Errorf("ui.tui %q: want fullscreen or classic", u.TUI))
	}
	if _, err := suggestionsMode(u.PromptSuggestions); err != nil {
		errs = append(errs, err)
	}
	switch u.MemoryGraph {
	case "", MemoryGraphClassic, MemoryGraphModern:
	default:
		errs = append(errs, fmt.Errorf("ui.memory_graph %q: want classic or modern", u.MemoryGraph))
	}
	return errors.Join(errs...)
}
