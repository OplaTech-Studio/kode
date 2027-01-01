package slash

import (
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

// addModelLabel is the last row of the /model picker.
const addModelLabel = "+ Add model…"

// modelKeys are the keys a configured model row answers to in the picker.
var modelKeys = []ui.PickKey{{Key: 'm', Label: "set main"}, {Key: 's', Label: "set strong"}, {Key: 'f', Label: "set fast"}, {Key: 'b', Label: "backup"}, {Key: 'd', Label: "remove"}}

const (
	defaultContextWindow = "128k"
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
	return r.pickModel(ctx)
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

// configuredModels lists what /model offers: the main model in use, the
// configured models.main when the session switched away from it, then every
// models.choices entry, each once.
func (r *Router) configuredModels(snap config.ModelsConfig) []config.ModelSpec {
	out := []config.ModelSpec{snap.Main}
	add := func(s config.ModelSpec) {
		if strings.TrimSpace(s.Model) != "" && !slices.ContainsFunc(out, s.Same) {
			out = append(out, s)
		}
	}
	add(r.config().Models.Main)
	for _, c := range snap.Choices {
		add(c)
	}
	return out
}

func findModel(models []config.ModelSpec, name string) (config.ModelSpec, bool) {
	i := slices.IndexFunc(models, func(m config.ModelSpec) bool { return strings.EqualFold(m.Model, strings.TrimSpace(name)) })
	if i < 0 {
		return config.ModelSpec{}, false
	}
	return models[i], true
}

// pickModel lists the configured models and a final "+ Add model…" row. On a
// model row m, s and f make it the main, the strong and the fast model from now
// on, b a backup of the main one, and d removes it from models.choices. The list
// stays open after a key, as one seldom sets a single tier.
func (r *Router) pickModel(ctx context.Context) (string, error) {
	var done []string
	for title, start := "Select a model", ""; ; {
		m, key, out, err := r.pickModelOnce(ctx, title, start)
		if err != nil {
			return "", err
		}
		if out != pickCancelled {
			done = append(done, out)
			title = "Select a model · " + strings.TrimSpace(strings.SplitN(out, " (saved to ", 2)[0])
		}
		if key == 0 {
			if len(done) == 0 {
				return pickCancelled, nil
			}
			return strings.Join(done, "\n"), nil
		}
		start = m
	}
}

// pickModelOnce shows the list with the cursor on the model start and does what
// the user chose. key is 0 when that closes the list.
func (r *Router) pickModelOnce(ctx context.Context, title, start string) (model string, key rune, out string, err error) {
	snap, atWork := r.chosenModels(), r.opts.Models.ModelsSnapshot().Main
	models := r.configuredModels(snap)
	items := make([]ui.PickItem, 0, len(models)+1)
	for _, m := range models {
		note := modelNote(m)
		if len(r.config().Providers) > 1 {
			note = joinNote(defaultProviderName(m.Provider), note)
		}
		note = joinNote(tiersOf(snap, r.config().Models.Main, m), note)
		items = append(items, ui.PickItem{
			Label:   m.Model,
			Note:    note,
			Current: m.Same(atWork),
			Start:   m.Model == start,
			Keys:    modelKeys,
		})
	}
	items = append(items, ui.PickItem{Label: addModelLabel})
	idx, key, ok, err := r.pickKey(ctx, title, items)
	if err != nil || !ok {
		return "", 0, pickCancelled, err
	}
	if idx == len(models) {
		out, err = r.addModel(ctx, "", "", "")
		return "", 0, out, err
	}
	m := models[idx]
	switch key {
	case 'd':
		out, err = r.removeModel(ctx, snap, m)
	case 'm':
		out, err = r.keepAsMain(ctx, m)
	case 's':
		out, err = r.setTier(ctx, llm.TierStrong, snap.Strong, m)
	case 'f':
		out, err = r.setTier(ctx, llm.TierFast, snap.Fast, m)
	case 'b':
		out, err = r.toggleBackup(snap, m)
	default:
		out, err = r.useModel(ctx, m, "", true)
	}
	return m.Model, key, out, err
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

// typedModel handles /model <name> [level]. A configured model is switched to
// for this session; any other name is offered for adding, since an unknown
// model has no context window or price of its own.
func (r *Router) typedModel(ctx context.Context, name, effort string) (string, error) {
	snap := r.opts.Models.ModelsSnapshot()
	if m, ok := findModel(r.configuredModels(snap), name); ok {
		return r.useModel(ctx, m, effort, false)
	}
	if !r.canAsk() {
		return r.selectUnlisted(snap.Main, name, effort)
	}
	if err := config.CheckModelName(name); err != nil {
		return "", err
	}
	yes, err := r.confirm(ctx, "add "+ui.TermSafe(name)+" to your models?")
	if err != nil {
		return "", err
	}
	if !yes {
		return "model unchanged: " + ui.TermSafe(name) + " is not in your models (/model lists them)", nil
	}
	return r.addModel(ctx, "", name, effort)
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
	yes, err := r.confirm(ctx, "remove "+safe+" from your models?")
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
	levels := make([]ui.PickItem, len(m.Efforts))
	for i, e := range m.Efforts {
		levels[i] = ui.PickItem{Label: e, Current: e == m.ReasoningEffort}
	}
	i, ok, err := r.pick(ctx, "Reasoning level for "+m.Model, levels)
	if err != nil || !ok {
		return "", false, err
	}
	return m.Efforts[i], true, nil
}

// addModel adds a model of provider to models.choices, then switches to it
// like a picked model. Without a provider it is the main model's, or the user
// picks one when there are several. Without a name it lists what GET /models
// offers, or asks for a name when the provider lists nothing. The context
// window, prices and image support come from that list when it has them; a
// missing context window is asked for, the rest stays off.
func (r *Router) addModel(ctx context.Context, provider, name, effort string) (string, error) {
	snap := r.opts.Models.ModelsSnapshot()
	if provider == "" {
		var ok bool
		var err error
		if provider, ok, err = r.pickModelProvider(ctx, defaultProviderName(snap.Main.Provider)); err != nil || !ok {
			return pickCancelled, err
		}
	}
	infos, listErr := r.providerModels(ctx, provider)
	if cancelledByUser(listErr) {
		return pickCancelled, nil
	}
	a := modelAdd{
		r: r, ctx: ctx, snap: snap, provider: provider, name: name, effort: effort,
		infos: infos, listErr: listErr, known: r.configuredModels(snap),
	}
	if out, err := a.chooseModel(); out != "" || err != nil {
		return out, err
	}
	if m, ok := a.has(a.name); ok {
		out, err := r.useModel(ctx, m, effort, true)
		return ui.TermSafe(a.name) + " is already in your models\n" + out, err
	}
	return a.addChoice()
}

// modelAdd is one model being added: the name the user gave or chose, what
// GET /models said of the provider and of the model it names.
type modelAdd struct {
	r        *Router
	ctx      context.Context
	snap     config.ModelsConfig
	provider string
	name     string
	effort   string
	infos    []llm.ModelInfo
	listErr  error
	known    []config.ModelSpec
	info     llm.ModelInfo
}

// has is the model called name of this provider that the user has already. One of
// another provider is another model, and often the best backup.
func (a *modelAdd) has(name string) (config.ModelSpec, bool) {
	i := slices.IndexFunc(a.known, config.ModelSpec{Provider: a.provider, Model: name}.Same)
	if i < 0 {
		return config.ModelSpec{}, false
	}
	return a.known[i], true
}

// providerModels is what the provider lists, or why it lists nothing that can
// be offered: a list that holds no model at all is an error.
func (r *Router) providerModels(ctx context.Context, provider string) ([]llm.ModelInfo, error) {
	infos, err := r.opts.Models.ListModels(ctx, provider)
	if err == nil && len(infos) == 0 {
		return infos, errors.New("GET /models listed no models")
	}
	return infos, err
}

// chooseModel settles the name of the model to add and its entry in the
// provider's list. out is what addModel returns instead when there is no model
// to add, and the name given to the provider is kept as it is for a provider
// that lists no models.
func (a *modelAdd) chooseModel() (out string, err error) {
	switch {
	case a.name == "" && a.listErr == nil:
		return a.chooseListed()
	case a.name == "":
		return a.chooseTyped()
	case a.listErr == nil:
		a.info, a.name = matchProviderModel(a.infos, a.name)
	}
	return "", nil
}

// chooseListed offers what the provider lists and takes the row the user
// picked.
func (a *modelAdd) chooseListed() (string, error) {
	items := make([]ui.PickItem, len(a.infos))
	for i, in := range a.infos {
		note := infoNote(in)
		if _, added := a.has(in.ID); added {
			note = joinNote(note, "added")
		}
		items[i] = ui.PickItem{Label: in.ID, Note: note}
	}
	idx, ok, err := a.r.pick(a.ctx, fmt.Sprintf("Add a model from provider %s", a.provider), items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	a.info = a.infos[idx]
	a.name = a.info.ID
	return "", nil
}

// chooseTyped asks for a name when the provider lists nothing, and checks it.
func (a *modelAdd) chooseTyped() (string, error) {
	typed, ok, err := a.r.askLine(a.ctx, "model name ("+ui.TermSafe(a.listErr.Error())+")", "")
	if err != nil || !ok || typed == "" {
		return pickCancelled, err
	}
	if err := config.CheckModelName(typed); err != nil {
		return "", err
	}
	a.name = typed
	return "", nil
}

// matchProviderModel is the entry of infos that names name, in the spelling of
// the provider. A name the provider does not list is left as it is, without
// an entry.
func matchProviderModel(infos []llm.ModelInfo, name string) (llm.ModelInfo, string) {
	i := slices.IndexFunc(infos, func(in llm.ModelInfo) bool { return strings.EqualFold(in.ID, name) })
	if i < 0 {
		return llm.ModelInfo{}, name
	}
	return infos[i], infos[i].ID
}

// addChoice saves the model as a choice, then switches to it and says what
// neither the provider nor the user told of it.
func (a *modelAdd) addChoice() (string, error) {
	safe := ui.TermSafe(a.name)
	spec := config.ModelSpec{
		Provider:      a.provider,
		Model:         a.name,
		ContextWindow: a.info.ContextWindow,
		Pricing:       a.info.Pricing,
		Efforts:       a.info.Efforts,
		Vision:        a.info.Vision,
	}
	if spec.ContextWindow == 0 {
		cw, ok, err := a.r.askContextWindow(a.ctx, safe)
		if err != nil || !ok {
			return pickCancelled, err
		}
		spec.ContextWindow = cw
	}
	_, note, err := a.r.saveConfig(func(path string) (bool, error) { return config.SaveModelChoice(path, spec) })
	if err != nil {
		return "", err
	}
	a.r.setChoices(append(slices.Clone(a.snap.Choices), spec))

	lines := []string{"added " + safe + " (" + modelNote(spec) + ")" + note}
	if !a.info.HasPricing {
		lines = append(lines, "no price known, so /cost does not count it; add pricing to its models.choices entry to fix that")
	}
	if !a.info.VisionKnown {
		lines = append(lines, "images stay off for it; set vision: true on its entry if it reads images")
	}
	out, err := a.r.useModel(a.ctx, spec, a.effort, true)
	if out == pickCancelled {
		out = "model unchanged"
	}
	// Making it the default saves to the same file; say where only once.
	out = strings.TrimSuffix(out, note)
	return strings.Join(append(lines, out), "\n"), err
}

// pickModelProvider asks which provider a new model comes from when there
// is more than one, offering current first.
func (r *Router) pickModelProvider(ctx context.Context, current string) (string, bool, error) {
	names := r.providerNames()
	if len(names) < 2 {
		return current, true, nil
	}
	if i := slices.Index(names, current); i > 0 {
		names = slices.Insert(slices.Delete(names, i, i+1), 0, current)
	}
	items := make([]ui.PickItem, len(names))
	for i, n := range names {
		items[i] = ui.PickItem{Label: n, Note: ui.TermSafe(ui.URLHost(r.config().Providers[n].BaseURL)), Current: n == current}
	}
	idx, ok, err := r.pick(ctx, "Add a model from which provider?", items)
	if err != nil || !ok {
		return "", false, err
	}
	return names[idx], true, nil
}

// askContextWindow asks for a context window until it reads one.
func (r *Router) askContextWindow(ctx context.Context, safeName string) (int, bool, error) {
	label := "context window of " + safeName + " in tokens"
	for {
		v, ok, err := r.askLine(ctx, label, defaultContextWindow)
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

// saveConfig runs an edit of ~/.kode/config.yaml. note says where the change
// went, or that it holds for this session only because the file is missing.
func (r *Router) saveConfig(edit func(path string) (bool, error)) (saved bool, note string, err error) {
	if r.opts.Workspace.HomeDir == "" {
		return false, " (this session only)", nil
	}
	path := filepath.Join(r.opts.Workspace.HomeDir, "config.yaml")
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

// tiersOf names the tiers that m works for, such as "main · fast". kode starts with byDefault
// the next time, which is not the main model of a session that was given another one.
func tiersOf(snap config.ModelsConfig, byDefault, m config.ModelSpec) string {
	out, main := "", "main"
	if byDefault.Model != "" && !snap.Main.Same(byDefault) {
		if main = "main in this session"; m.Same(byDefault) {
			out = "default"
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

// infoNote describes a model GET /models listed, with what it told.
func infoNote(in llm.ModelInfo) string {
	note := ""
	if in.ContextWindow > 0 {
		note = ui.FormatTokens(in.ContextWindow) + " context"
	}
	if in.HasPricing {
		note = joinNote(note, formatPrice(in.Pricing))
	}
	return note
}

func joinNote(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + " · " + b
}

// formatPrice is "$2/$8 per 1M" (input/output), or "" without prices.
func formatPrice(p config.ModelPricing) string {
	if p.InputPer1M <= 0 && p.OutputPer1M <= 0 {
		return ""
	}
	rate := func(v float64) string {
		text := strconv.FormatFloat(v, 'f', -1, 64)
		if whole, cents, ok := strings.Cut(text, "."); ok && len(cents) == 1 {
			text = whole + "." + cents + "0"
		}
		return "$" + text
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
		out += "\n/model in an interactive session adds models (+ Add model…)"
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
