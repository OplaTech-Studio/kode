package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Setting is a row of /config: one value of config.yaml that changes at once.
type Setting struct {
	Key     string // as in config.yaml, and in /config key=value
	Label   string
	Choices []SettingChoice
	Value   func() string
	// Set switches to one of Choices, saves it, and returns the line to show.
	Set func(ctx context.Context, value string) (string, error)
	// Waits is for one that a turn must not see change: it is set once that is over.
	Waits bool
	// Grant says whether the model may change it when the user asks for it. One that says nothing
	// needs the yes of the user.
	Grant Grant
}

// SettingChoice is a value of a Setting and what it does.
type SettingChoice struct {
	Value, Does string
	Name        string // what kode calls it on the screen, "" for its value
}

func (c SettingChoice) shown() string { return cmp.Or(c.Name, c.Value) }

// Shown is value, one that s can have, as the user knows it.
func (s Setting) Shown(value string) string {
	for _, c := range s.Choices {
		if c.Value == value {
			return c.shown()
		}
	}
	return value
}

// called reports whether the user means s by name: its key, the last part of that, or
// what the list calls it.
func (s Setting) called(name string) bool {
	return name == s.Key || strings.EqualFold(name, s.Label) || name == s.Key[strings.LastIndexByte(s.Key, '.')+1:]
}

// choice is the one of Choices that value stands for.
func (s Setting) choice(value string) (SettingChoice, bool) {
	value = strings.TrimSpace(value)
	i := slices.IndexFunc(s.Choices, func(c SettingChoice) bool {
		return strings.EqualFold(c.Value, value) || strings.EqualFold(c.Name, value)
	})
	if i < 0 {
		return SettingChoice{}, false
	}
	return s.Choices[i], true
}

func (s Setting) usage() string {
	values := make([]string, len(s.Choices))
	for i, c := range s.Choices {
		values[i] = c.Value
	}
	return "/config " + s.Key + "=" + strings.Join(values, "|")
}

// handleConfig is /config: the settings to pick from, or key=value.
func (r *Router) handleConfig(ctx context.Context, args string) (string, error) {
	settings := r.opts.Settings
	if len(settings) == 0 {
		return "", errors.New("/config needs a terminal; edit ~/.kode/config.yaml instead")
	}
	title := "Settings"
	if r.besideTurn {
		waits := ""
		settings = slices.DeleteFunc(slices.Clone(settings), func(s Setting) bool {
			if s.Waits {
				waits += ", " + s.Label
			}
			return s.Waits
		})
		title += " · without " + strings.TrimPrefix(waits, ", ") + " while kode works"
	}
	if key, value, ok := strings.Cut(args, "="); ok {
		key, value = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)
		for _, s := range settings {
			if !s.called(key) {
				continue
			}
			c, ok := s.choice(value)
			if !ok {
				return "", errors.New("usage: " + s.usage())
			}
			return s.Set(ctx, c.Value)
		}
		args = key
	}
	switch {
	case args != "":
		keys := make([]string, len(settings))
		for i, s := range settings {
			keys[i] = s.Key
		}
		return "", fmt.Errorf("unknown setting %q; there are %s", ui.TermSafe(args), strings.Join(keys, ", "))
	case !r.canPick():
		return settingsText(settings), nil
	}
	return r.pickSetting(ctx, title, settings)
}

// waitsToSet reports whether args are for a setting that a turn must not see change.
func (r *Router) waitsToSet(args string) bool {
	key, _, _ := strings.Cut(args, "=")
	return slices.ContainsFunc(r.opts.Settings, func(s Setting) bool { return s.Waits && s.called(strings.ToLower(strings.TrimSpace(key))) })
}

func settingsText(settings []Setting) string {
	var b strings.Builder
	b.WriteString("settings:")
	for _, s := range settings {
		_, _ = fmt.Fprintf(&b, "\n  %s: %s (%s)", s.Label, s.Shown(s.Value()), s.usage())
	}
	return b.String()
}

func (r *Router) pickSetting(ctx context.Context, title string, settings []Setting) (string, error) {
	items := make([]ui.PickItem, len(settings))
	for i, s := range settings {
		items[i] = ui.PickItem{Label: s.Label, Note: s.Shown(s.Value())}
	}
	i, ok, err := r.pick(ctx, title, items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	s := settings[i]
	choices := make([]ui.PickItem, len(s.Choices))
	for i, c := range s.Choices {
		choices[i] = ui.PickItem{Label: c.shown(), Note: c.Does, Current: c.Value == s.Value()}
	}
	if i, ok, err = r.pick(ctx, s.Label, choices); err != nil || !ok {
		return pickCancelled, err
	}
	return s.Set(ctx, s.Choices[i].Value)
}
