package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultContextWindow = "128k"
	atHomeContextWindow  = 32768
	minContextWindow     = 1_000
	maxContextWindow     = 100_000_000
)

func (r *Router) handleModel(ctx context.Context, args string) (string, error) {
	if r.opts.Models == nil {
		return "", errors.New("model router is not initialized")
	}
	if fields := strings.Fields(args); len(fields) > 0 {
		effort := ""
		if len(fields) > 1 {
			effort = strings.ToLower(fields[1])
		}
		return r.typedModel(ctx, fields[0], effort)
	}
	if !r.canAsk() {
		return r.modelStatus(r.opts.Models.ModelsSnapshot()), nil
	}
	return r.pickModel(ctx, "")
}

// pickModel shows the models of all providers, those of provider first when it has a name.
func (r *Router) pickModel(ctx context.Context, provider string) (string, error) {
	picker, ok := r.opts.Picker.(modelPicker)
	if !ok {
		return r.modelStatus(r.opts.Models.ModelsSnapshot()), nil
	}
	return r.newModelMenu(ctx).run(picker, provider, "")
}

// handleEffort changes the reasoning level of the model in use.
func (r *Router) handleEffort(ctx context.Context, args string) (string, error) {
	if r.opts.Models == nil {
		return "", errors.New("model router is not initialized")
	}
	m, effort := r.opts.Models.ModelsSnapshot().Main, strings.ToLower(strings.TrimSpace(args))
	switch {
	case len(m.Efforts) == 0:
		return "", errNoLevels(m)
	case effort == "" && !r.canAsk():
		return ui.TermSafe(modelLabel(m)) + ", one of " + strings.Join(m.Efforts, ", "), nil
	}
	return r.useModel(ctx, m, effort, effort == "")
}

func errNoLevels(m config.ModelSpec) error {
	return fmt.Errorf("%s has no reasoning levels to choose", ui.TermSafe(m.Model))
}

func (r *Router) canAsk() bool {
	return r.opts.Picker != nil && r.opts.Picker.CanAnswer()
}

// configuredModels are the models that are set up: those in use, the configured models.main when the
// session switched away from it, then every models.choices entry, the last one added first, each once.
func (r *Router) configuredModels(snap config.ModelsConfig) []config.ModelSpec {
	out := []config.ModelSpec{snap.Main}
	add := func(s config.ModelSpec) {
		if strings.TrimSpace(s.Model) != "" && !slices.ContainsFunc(out, s.Same) {
			out = append(out, s)
		}
	}
	add(snap.Strong)
	add(snap.Fast)
	for _, name := range snap.Main.Fallbacks {
		backup, _ := snap.Backup(name)
		add(backup)
	}
	add(r.config().Models.Main)
	for _, c := range slices.Backward(snap.Choices) {
		add(c)
	}
	return out
}

// findModel is the model called name, or provider/name.
func findModel(models []config.ModelSpec, name string) (config.ModelSpec, bool) {
	name = strings.TrimSpace(name)
	i := slices.IndexFunc(models, func(m config.ModelSpec) bool { return strings.EqualFold(m.Model, name) })
	if i < 0 {
		i = slices.IndexFunc(models, func(m config.ModelSpec) bool { return strings.EqualFold(modelID(m), name) })
	}
	if i < 0 {
		return config.ModelSpec{}, false
	}
	return models[i], true
}

// keepAsMain makes m the main model, now and in later sessions.
func (r *Router) keepAsMain(ctx context.Context, m config.ModelSpec) (string, error) {
	if len(m.Efforts) > 0 {
		level, ok, err := r.pickLevel(ctx, m)
		if err != nil || !ok {
			return pickCancelled, err
		}
		m.ReasoningEffort = level
	}
	note, err := r.saveMain(m)
	if err != nil {
		return "", err
	}
	return "main model set to " + ui.TermSafe(modelLabel(m)) + note, nil
}

// selectUnlisted keeps the switch to an unknown model working where nobody
// can be asked to add it, and says plainly what it costs.
func (r *Router) selectUnlisted(old config.ModelSpec, name, effort string) (string, error) {
	spec, listed, err := r.opts.Models.SelectMain(name, effort)
	if err != nil {
		return "", err
	}
	out := "model set to " + ui.TermSafe(modelLabel(spec))
	if !listed {
		out += fmt.Sprintf("\nwarning: %s is not in your models (models.choices in ~/.kode/config.yaml), so it borrows the %s context window of %s "+
			"and has no price: /cost leaves it out. /model in an interactive session adds it.",
			ui.TermSafe(spec.Model), ui.FormatTokens(spec.ContextWindow), ui.TermSafe(old.Model))
	}
	return out, nil
}

// useModel switches the main model to m. A typed effort is checked against
// m's levels; otherwise, when ask is set, the user picks a level (if m has
// any) and whether m is for this session only or becomes models.main.
func (r *Router) useModel(ctx context.Context, m config.ModelSpec, effort string, ask bool) (string, error) {
	safe := ui.TermSafe(m.Model)
	switch {
	case effort != "":
		if !slices.Contains(m.Efforts, effort) {
			if len(m.Efforts) == 0 {
				return "", errNoLevels(m)
			}
			return "", fmt.Errorf("%s reasoning level must be one of: %s", safe, strings.Join(m.Efforts, ", "))
		}
		m.ReasoningEffort = effort
	case ask && len(m.Efforts) > 0:
		level, ok, err := r.pickLevel(ctx, m)
		if err != nil || !ok {
			return pickCancelled, err
		}
		m.ReasoningEffort = level
	}

	makeDefault := false
	if ask {
		si, ok, err := r.pick(ctx, "Use "+modelLabel(m), []ui.PickItem{
			{Label: "Use for this session"},
			{Label: "Make default", Note: "saved as models.main"},
		})
		if err != nil || !ok {
			return pickCancelled, err
		}
		makeDefault = si == 1
	}

	note := ""
	if makeDefault {
		n, err := r.saveMain(m)
		if err != nil {
			return "", err
		}
		note = " as the default" + n
	} else if err := r.opts.Models.SetMain(m); err != nil {
		return "", err
	}
	return "model set to " + ui.TermSafe(modelLabel(m)) + note, nil
}

// saveMain makes m the main model of this session and of the config. note says
// where that was saved.
func (r *Router) saveMain(m config.ModelSpec) (note string, err error) {
	saved, note, err := r.saveConfig(func(path string) (bool, error) { return config.SaveMainModel(path, m) })
	if err != nil {
		return "", err
	}
	if err := r.opts.Models.SetMain(m); err != nil {
		return "", err
	}
	if saved {
		// The file keeps the replaced main in choices; so does the session.
		snap, prev := r.opts.Models.ModelsSnapshot(), r.config().Models.Main
		if prev.Model != "" && !prev.Same(m) && !snap.Offers(prev) {
			r.setChoices(append(slices.Clone(snap.Choices), prev))
		}
		r.changeConfig(func(c *config.Config) { c.Models.Main = m })
	}
	return note, nil
}

// removeModel drops m from models.choices after a yes. The model in use, that of
// another tier and a models.main that is not also a choice cannot be removed.
func (r *Router) removeModel(ctx context.Context, snap config.ModelsConfig, m config.ModelSpec) (string, error) {
	safe := ui.TermSafe(m.Model)
	if m.Same(snap.Main) {
		return safe + " is the model in use; switch to another model before removing it", nil
	}
	for tier, spec := range map[string]config.ModelSpec{llm.TierStrong: snap.Strong, llm.TierFast: snap.Fast} {
		if spec.Model != "" && m.Same(spec) {
			return safe + " is the " + tier + " model; make another one " + tier + " before removing it", nil
		}
	}
	if !snap.Offers(m) {
		return safe + " is models.main in your config; make another model the default before removing it", nil
	}
	from := ""
	if len(r.config().Providers) > 1 {
		from = " of " + ui.TermSafe(defaultProviderName(m.Provider))
	}
	yes, err := r.confirm(ctx, "remove "+safe+from+" from your models?")
	if err != nil || !yes {
		return pickCancelled, err
	}
	_, note, err := r.saveConfig(func(path string) (bool, error) { return config.RemoveModelChoice(path, m) })
	if err != nil {
		return "", err
	}
	r.setChoices(slices.DeleteFunc(slices.Clone(snap.Choices), m.Same))
	if i := backupIndex(snap, m); i >= 0 {
		r.opts.Models.SetFallbacks(slices.Delete(slices.Clone(snap.Main.Fallbacks), i, i+1))
	}
	return "removed " + safe + " from your models" + note, nil
}

// tierWork is what each tier does in place of the main model.
var tierWork = map[string]string{
	llm.TierStrong: "plans in plan mode, and the plan, the challenges and the audits of /teamwork",
	llm.TierFast:   "searches, small chores and the judge of auto mode",
}

// setTier makes m models.<tier>, whose model is old. The strong one is asked how
// much it shall think when it has levels.
func (r *Router) setTier(ctx context.Context, tier string, old, m config.ModelSpec) (string, error) {
	safe := ui.TermSafe(m.Model)
	switch {
	case tier == llm.TierFast:
		if m.Same(old) {
			return safe + " is already the fast model", nil
		}
		m.Vision, m.Efforts = false, nil
	case len(m.Efforts) > 0:
		level, ok, err := r.pickLevel(ctx, m)
		if err != nil || !ok {
			return pickCancelled, err
		}
		m.ReasoningEffort = level
	}
	_, note, err := r.saveConfig(func(path string) (bool, error) { return config.SaveTierModel(path, tier, m) })
	if err != nil {
		return "", err
	}
	r.opts.Models.SetTier(tier, m)
	r.changeConfig(func(c *config.Config) {
		if tier == llm.TierStrong {
			c.Models.Strong = m
		} else {
			c.Models.Fast = m
		}
	})
	return tier + " model set to " + ui.TermSafe(modelLabel(m)) + note + "\nit does " + tierWork[tier], nil
}

// pickLevel asks how much m shall think.
func (r *Router) pickLevel(ctx context.Context, m config.ModelSpec) (string, bool, error) {
	efforts := m.Efforts
	if m.ReasoningEffort == "" { // enter alone does not make it think the least
		efforts = append([]string{""}, efforts...)
	}
	levels := make([]ui.PickItem, len(efforts))
	for i, e := range efforts {
		levels[i] = ui.PickItem{Label: cmp.Or(e, "as its provider has it"), Current: e == m.ReasoningEffort}
	}
	i, ok, err := r.pick(ctx, "Reasoning level for "+m.Model, levels)
	if err != nil || !ok {
		return "", false, err
	}
	return efforts[i], true, nil
}

// askContextWindow asks for a context window until it reads one. most is what a server at home could
// give the model, which does not say what it gives; 0 when nobody knows that either.
func (r *Router) askContextWindow(ctx context.Context, safeName string, most int) (int, bool, error) {
	label, suggested := "context window of "+safeName+" in tokens", defaultContextWindow
	if most > 0 {
		label = "how many tokens does your server give " + safeName + "? It could have up to " + ui.FormatTokens(most)
		suggested = strconv.Itoa(min(most, atHomeContextWindow))
	}
	for {
		v, ok, err := r.askLine(ctx, label, suggested)
		if err != nil || !ok {
			return 0, false, err
		}
		if n, ok := parseTokenCount(v); ok {
			return n, true, nil
		}
		label = "context window of " + safeName + " (a number such as 128000 or 128k)"
	}
}

// parseTokenCount reads "128000", "128k", "1m" or "1,000,000" within the
// context window bounds kode accepts.
func parseTokenCount(s string) (int, bool) {
	s = strings.ToLower(strings.NewReplacer(",", "", "_", "", " ", "").Replace(s))
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		s, mult = strings.TrimSuffix(s, "k"), 1_000
	case strings.HasSuffix(s, "m"):
		s, mult = strings.TrimSuffix(s, "m"), 1_000_000
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	n := math.Round(v * mult)
	if n < minContextWindow || n > maxContextWindow {
		return 0, false
	}
	return int(n), true
}

// configPath is the config of the user, "" in a session without a home.
func (r *Router) configPath() string {
	if r.opts.Workspace.HomeDir == "" {
		return ""
	}
	return filepath.Join(r.opts.Workspace.HomeDir, "config.yaml")
}

// saveConfig runs an edit of ~/.kode/config.yaml. note says where the change
// went, or that it holds for this session only because the file is missing.
func (r *Router) saveConfig(edit func(path string) (bool, error)) (saved bool, note string, err error) {
	path := r.configPath()
	if path == "" {
		return false, " (this session only)", nil
	}
	if saved, err = edit(path); err != nil {
		return false, "", err
	}
	if !saved {
		return false, " (this session only: " + r.shortPath(path) + " does not exist; kode init creates it)", nil
	}
	return true, " (saved to " + r.shortPath(path) + ")", nil
}

// setChoices updates models.choices for the session and /doctor's snapshot.
func (r *Router) setChoices(choices []config.ModelSpec) {
	r.opts.Models.SetChoices(choices)
	r.changeConfig(func(c *config.Config) { c.Models.Choices = choices })
}

// confirm asks a yes/no question; Ctrl+C means no.
func (r *Router) confirm(ctx context.Context, question string) (bool, error) {
	yes, err := r.opts.Picker.Confirm(ctx, question)
	if cancelledByUser(err) {
		return false, nil
	}
	return yes, err
}

// askLine reads a line; ok is false when the user cancelled.
func (r *Router) askLine(ctx context.Context, label, def string) (string, bool, error) {
	v, ok, err := r.opts.Picker.AskLine(ctx, label, def)
	if cancelledByUser(err) {
		return "", false, nil
	}
	return strings.TrimSpace(v), ok && err == nil, err
}

// roleOf is what m is in use for, "" for nothing.
func (r *Router) roleOf(snap config.ModelsConfig, m config.ModelSpec) string {
	return tiersOf(snap, r.config().Models.Main, m)
}

// tiersOf names the tiers that m works for, such as "main · fast". kode starts with byDefault
// the next time, which is not the main model of a session that was given another one.
func tiersOf(snap config.ModelsConfig, byDefault, m config.ModelSpec) string {
	out, main := "", "main"
	if byDefault.Model != "" && !snap.Main.Same(byDefault) {
		if main = "in this session"; m.Same(byDefault) {
			out = "main"
		}
	}
	for _, t := range []struct {
		name string
		spec config.ModelSpec
	}{{main, snap.Main}, {llm.TierStrong, snap.Strong}, {llm.TierFast, snap.Fast}} {
		if t.spec.Model != "" && m.Same(t.spec) {
			out = joinNote(out, t.name)
		}
	}
	if i := backupIndex(snap, m); i >= 0 {
		name := "backup"
		if len(snap.Main.Fallbacks) > 1 {
			name += " " + strconv.Itoa(i+1)
		}
		out = joinNote(out, name)
	}
	return out
}

// modelNote is a row's dim note: context window, price and reasoning level.
func modelNote(m config.ModelSpec) string {
	note := ui.FormatTokens(m.ContextWindow) + " context"
	if p := formatPrice(m.Pricing); p != "" {
		note = joinNote(note, p)
	}
	if m.ReasoningEffort != "" {
		note = joinNote(note, m.ReasoningEffort)
	}
	return note
}

func joinNote(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + " · " + b
}

// rate is an amount of dollars, with two digits for the cents or none.
func rate(v float64) string {
	text := strconv.FormatFloat(v, 'f', -1, 64)
	if whole, cents, ok := strings.Cut(text, "."); ok && len(cents) == 1 {
		text = whole + "." + cents + "0"
	}
	return "$" + text
}

// about is rate without the digits that nobody compares models by: $0.44 for 0.435.
func about(v float64) string {
	digits := 100.0
	if v < 0.1 {
		digits = 1000
	}
	if round := math.Round(v*digits) / digits; round > 0 {
		return rate(round)
	}
	return rate(v)
}

// formatPrice is "$2/$8 per 1M" (input/output), or "" without prices.
func formatPrice(p config.ModelPricing) string {
	if p.InputPer1M <= 0 && p.OutputPer1M <= 0 {
		return ""
	}
	text := rate(p.InputPer1M) + "/" + rate(p.OutputPer1M) + " per 1M"
	if p.Peak != nil {
		text += ", " + rate(p.Peak.InputPer1M) + "/" + rate(p.Peak.OutputPer1M) + " at peak hours"
	}
	return text
}

// modelLabel is "model (effort)", or the model alone without a level.
func modelLabel(spec config.ModelSpec) string {
	if spec.ReasoningEffort == "" {
		return spec.Model
	}
	return spec.Model + " (" + spec.ReasoningEffort + ")"
}

func (r *Router) modelStatus(snap config.ModelsConfig) string {
	tier := func(m config.ModelSpec) string {
		if strings.TrimSpace(m.Model) == "" {
			return ui.TermSafe(snap.Main.Model) + " (same as main)"
		}
		return ui.TermSafe(modelLabel(m)) + " · provider " + ui.TermSafe(defaultProviderName(m.Provider))
	}
	embedLabel := snap.Embedding.Model
	if strings.TrimSpace(embedLabel) == "" {
		embedLabel = "off"
	}

	out := fmt.Sprintf(
		"models:\n  main       %s · %s context · provider %s\n  strong     %s\n  fast       %s\n  compact    %s\n  embedding  %s",
		ui.TermSafe(modelLabel(snap.Main)),
		ui.FormatTokens(snap.Main.ContextWindow),
		ui.TermSafe(defaultProviderName(snap.Main.Provider)),
		tier(snap.Strong),
		tier(snap.Fast),
		tier(snap.Compact),
		ui.TermSafe(embedLabel),
	)
	if len(snap.Choices) == 0 {
		return out + "\n/model in an interactive session shows the models of your providers"
	}
	out += "\n/model <name> switches to one of"
	for _, m := range r.configuredModels(snap) {
		out += "\n  " + ui.TermSafe(m.Model) + "  " + modelNote(m)
	}
	return out
}

// ModelItem is a model that /model offers, with what it says of it.
type ModelItem struct{ Name, Note string }

// ModelItems lists the models that the user has set up.
func (r *Router) ModelItems() (out []ModelItem) {
	for _, m := range r.configuredModels(r.opts.Models.ModelsSnapshot()) {
		out = append(out, ModelItem{Name: m.Model, Note: modelNote(m)})
	}
	return out
}

// UseModel is /model with the name of one of them: for this session only, from the next request on.
func (r *Router) UseModel(name string) (config.ModelSpec, error) {
	m, ok := findModel(r.configuredModels(r.opts.Models.ModelsSnapshot()), name)
	if !ok {
		return m, fmt.Errorf("%s is not among your models", ui.TermSafe(name))
	}
	return m, r.opts.Models.SetMain(m)
}
