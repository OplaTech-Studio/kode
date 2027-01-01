package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// modelPicker shows the models of all providers in one list with tabs.
type modelPicker interface {
	PickTabs(ctx context.Context, t ui.Tabs) (ui.TabChoice, bool, error)
}

const (
	recentTab = "Recent"
	// fewModels is how many models the only provider may have to stand in one list with the recent
	// ones.
	fewModels = 20
)

// modelKeys are the keys of a model besides Enter, which uses it in this session.
var modelKeys = []ui.PickKey{
	{Key: 'm', Label: "main", Does: "it answers you from now on, in later sessions too"},
	{Key: 's', Label: "strong", Does: "it does " + tierWork[llm.TierStrong] + ", from now on"},
	{Key: 'f', Label: "fast", Does: "it does " + tierWork[llm.TierFast] + ", from now on"},
	{Key: 'b', Label: "backup", Does: "it takes over while the main model cannot answer, and on the backup it ends that"},
}

var forgetKey = ui.PickKey{Key: 'd', Label: "remove", Does: "it leaves the recent ones and your config"}

// modelMenu is an open /model.
type modelMenu struct {
	r         *Router
	ctx       context.Context
	lists     *modelLists
	providers []string // by name, so that each keeps its place
	effort    string   // typed behind the name

	snap  config.ModelsConfig
	known []config.ModelSpec // those of the config, as Recent has them
	tabs  []ui.PickTab       // nil when they have to be made anew
	made  int                // the version of the lists that tabs are made of
}

func (r *Router) newModelMenu(ctx context.Context) *modelMenu {
	m := &modelMenu{r: r, ctx: ctx, lists: r.newModelLists(ctx)}
	m.providers = slices.DeleteFunc(r.providerNames(), r.neverSetUp)
	if current := r.currentProvider(); !slices.Contains(m.providers, current) {
		m.providers = append(m.providers, current)
	}
	m.look()
	return m
}

// neverSetUp reports whether provider is the one that every config begins with, as it came, and no
// model is from it.
func (r *Router) neverSetUp(provider string) bool {
	its, initial := r.config().Providers[provider], config.DefaultConfig().Providers[provider]
	return provider == config.DefaultProvider && r.providerUsage(provider) == "" && its.BaseURL == initial.BaseURL && its.APIKeyEnv == initial.APIKeyEnv
}

// look reads what the user has set up now.
func (m *modelMenu) look() {
	m.snap, m.tabs = m.r.chosenModels(), nil
	m.known = m.r.configuredModels(m.snap)
	used := m.lists.used()
	rank := func(s config.ModelSpec) int {
		if m.r.roleOf(m.snap, s) != "" {
			return -1
		}
		if i := slices.Index(used, modelID(s)); i >= 0 {
			return i
		}
		return len(used)
	}
	slices.SortStableFunc(m.known, func(a, b config.ModelSpec) int { return cmp.Compare(rank(a), rank(b)) })
}

// run shows the list until the user has chosen a model for the session or leaves. The cursor begins
// at a model of provider, or in Recent for "", and query is searched at once.
func (m *modelMenu) run(picker modelPicker, provider, query string) (string, error) {
	t := ui.Tabs{Title: "Select a model", Hint: "type to search all providers", Keep: 3, Lists: m.shown, Need: m.need, Changed: m.lists.changed, Query: query}
	if i := slices.Index(m.providers, provider); i >= 0 {
		t.Tab = i + 1
	}
	var done []string
	for {
		choice, ok, err := picker.PickTabs(m.ctx, t)
		t.Said = ""
		if err != nil && !cancelledByUser(err) {
			return "", err
		}
		if err != nil || !ok {
			if len(done) == 0 {
				return pickCancelled, nil
			}
			return strings.Join(done, "\n"), nil
		}
		out, err := m.do(choice)
		if err != nil {
			return "", err
		}
		if out != pickCancelled {
			done = append(done, out)
			t.Said = out
		}
		if choice.Key == 0 && out != pickCancelled {
			return strings.Join(done, "\n"), nil
		}
		t.Tab, t.Row, t.Query = choice.Tab, choice.Row, ""
		m.look()
	}
}

// need has the lists come that the user looks at. Recent needs those that know more of a model than
// the config.
func (m *modelMenu) need(tab int) {
	for i, p := range m.providers {
		bare := func(s config.ModelSpec) bool {
			return defaultProviderName(s.Provider) == p && s.Pricing == (config.ModelPricing{})
		}
		if tab == i+1 || tab < 0 || len(m.providers) == 1 || tab == 0 && slices.ContainsFunc(m.known, bare) {
			m.lists.need(p)
		}
	}
}

// shown are the tabs as they are now.
func (m *modelMenu) shown() []ui.PickTab {
	version := m.lists.versionNow()
	if m.tabs != nil && m.made == version {
		return m.tabs
	}
	m.made = version
	recent := ui.PickTab{Name: recentTab, Note: "in use, and then what you used last"}
	for _, s := range m.known {
		info, _ := m.lists.find(defaultProviderName(s.Provider), s.Model)
		row := m.row(s, info)
		if m.snap.Offers(s) {
			row.Keys = append(slices.Clone(modelKeys), forgetKey)
		}
		recent.Rows = append(recent.Rows, row)
	}
	m.tabs = []ui.PickTab{recent}
	for _, p := range m.providers {
		m.tabs = append(m.tabs, m.tabOf(p))
	}
	if only := m.tabs[len(m.tabs)-1]; len(m.providers) == 1 && len(only.Rows) <= fewModels {
		only.Name = recentTab
		more := slices.DeleteFunc(only.Rows, func(row ui.PickRow) bool {
			return slices.ContainsFunc(recent.Rows, func(r ui.PickRow) bool { return r.ID == row.ID })
		})
		only.Rows = append(recent.Rows, more...)
		m.tabs = []ui.PickTab{only}
	}
	return m.tabs
}

func (m *modelMenu) tabOf(provider string) ui.PickTab {
	list := m.lists.of(provider)
	fit := llm.Fit(list.Models)
	tab := ui.PickTab{Name: provider, Note: list.note(provider, time.Now()), Rows: make([]ui.PickRow, 0, len(fit))}
	switch {
	case len(fit) > 0:
		tab.Count = strconv.Itoa(len(fit))
	case list.err != nil:
		tab.Count, tab.Asks, tab.AnyName = "✗", provider+" does not answer", true
	case list.asking:
		tab.Count, tab.Asks = "…", "still asking "+provider
	}
	for _, info := range fit {
		tab.Rows = append(tab.Rows, m.row(m.specOf(provider, info), info))
	}
	return tab
}

// specOf is the model of info as the user has set it up, or as its provider tells of it.
func (m *modelMenu) specOf(provider string, info llm.ModelInfo) config.ModelSpec {
	told := config.ModelSpec{Provider: provider, Model: info.ID, ContextWindow: info.ContextWindow, Pricing: info.Pricing, Efforts: info.Efforts, Vision: info.Vision}
	if i := slices.IndexFunc(m.known, told.Same); i >= 0 {
		return m.known[i]
	}
	return told
}

// row is what the list says of a model: first what the user has set up, then what its provider tells.
func (m *modelMenu) row(s config.ModelSpec, info llm.ModelInfo) ui.PickRow {
	provider := defaultProviderName(s.Provider)
	tags := slices.Clone(info.Tags)
	price := "price ?"
	if free := slices.Index(tags, "free"); free >= 0 {
		price, tags = "free", slices.Delete(tags, free, free+1)
	}
	if info.Unfit != "" { // one that the user has set up, and that answered then
		tags = append([]string{info.Unfit}, tags...)
	}
	rates := s.Pricing
	if rates == (config.ModelPricing{}) {
		rates = info.Pricing
	}
	if rates != (config.ModelPricing{}) {
		price = about(rates.InputPer1M) + "/" + about(rates.OutputPer1M)
	}
	image := ""
	if s.Vision || info.Vision {
		image = "image"
	}
	context := "?"
	if tokens := cmp.Or(s.ContextWindow, info.ContextWindow); tokens > 0 {
		context = ui.FormatTokens(tokens)
	}
	row := ui.PickRow{
		ID: modelID(s), Label: s.Model, From: provider, Keys: modelKeys,
		Cells:   []string{image, context, price, strings.Join(tags, ", ")},
		Role:    m.r.roleOf(m.snap, s),
		Current: s.Same(m.r.opts.Models.ModelsSnapshot().Main),
	}
	row.Facts = modelFacts(provider, rates, cmp.Or(strings.Join(s.Efforts, " "), strings.Join(info.Efforts, " ")), info)
	if unknown := unknownOf(s, info); unknown != "" {
		row.Facts = append(row.Facts, unknown)
	}
	return row
}

// modelFacts is what there is to say of a model that has no room in its row.
func modelFacts(provider string, p config.ModelPricing, levels string, info llm.ModelInfo) []string {
	facts := []string{provider}
	if p != (config.ModelPricing{}) {
		facts = append(facts, rate(p.InputPer1M)+" in, "+rate(p.OutputPer1M)+" out per 1M tokens")
	}
	if p.CachedPer1M > 0 {
		facts = append(facts, rate(p.CachedPer1M)+" in from the cache")
	}
	if p.Peak != nil {
		facts = append(facts, "at peak hours "+rate(p.Peak.InputPer1M)+"/"+rate(p.Peak.OutputPer1M))
	}
	for long := p.LongPrompt; long != nil; long = long.LongPrompt {
		facts = append(facts, "above "+ui.FormatTokens(long.AboveTokens)+" "+rate(long.InputPer1M)+"/"+rate(long.OutputPer1M))
	}
	if info.MaxContext > 0 {
		facts = append(facts, "up to "+ui.FormatTokens(info.MaxContext)+" of context, as your server is set")
	}
	if info.MaxOutput > 0 {
		facts = append(facts, "answers up to "+ui.FormatTokens(info.MaxOutput))
	}
	if levels != "" {
		facts = append(facts, "reasoning "+levels)
	}
	if info.Ends != "" {
		facts = append(facts, "ends on "+info.Ends)
	}
	return facts
}

// unknownOf names what nobody says of a model.
func unknownOf(s config.ModelSpec, info llm.ModelInfo) string {
	var out []string
	if s.ContextWindow+info.ContextWindow == 0 {
		out = append(out, "context")
	}
	if s.Pricing == (config.ModelPricing{}) && !info.HasPricing && !slices.Contains(info.Tags, "free") {
		out = append(out, "price")
	}
	if !s.Vision && !info.VisionKnown {
		out = append(out, "images")
	}
	if len(out) == 0 {
		return ""
	}
	return "not known: " + strings.Join(out, ", ")
}

// do does what the user chose.
func (m *modelMenu) do(choice ui.TabChoice) (string, error) {
	spec, info, err := m.chosen(choice)
	if err != nil {
		return "", err
	}
	if choice.Key == forgetKey.Key {
		return m.r.removeModel(m.ctx, m.snap, spec)
	}
	if spec, err = m.complete(spec, info); err != nil || spec.Model == "" {
		return pickCancelled, err
	}
	switch choice.Key {
	case 'm':
		return m.r.keepAsMain(m.ctx, spec)
	case 's':
		return m.r.setTier(m.ctx, llm.TierStrong, m.snap.Strong, spec)
	case 'f':
		return m.r.setTier(m.ctx, llm.TierFast, m.snap.Fast, spec)
	case 'b':
		return m.r.toggleBackup(m.snap, spec)
	}
	return m.use(spec, info)
}

// chosen is the model of a choice, and what its provider tells of it.
func (m *modelMenu) chosen(choice ui.TabChoice) (config.ModelSpec, llm.ModelInfo, error) {
	if choice.Typed != "" {
		if err := config.CheckModelName(choice.Typed); err != nil {
			return config.ModelSpec{}, llm.ModelInfo{}, err
		}
		return config.ModelSpec{Provider: m.providers[max(0, choice.Tab-1)], Model: choice.Typed}, llm.ModelInfo{}, nil
	}
	if i := slices.IndexFunc(m.known, func(s config.ModelSpec) bool { return modelID(s) == choice.Row }); i >= 0 {
		s := m.known[i]
		info, _ := m.lists.find(defaultProviderName(s.Provider), s.Model)
		return s, info, nil
	}
	provider, name, _ := strings.Cut(choice.Row, "/")
	if info, ok := m.lists.find(provider, name); ok {
		return m.specOf(provider, info), info, nil
	}
	return config.ModelSpec{}, llm.ModelInfo{}, errors.New("this model is not in the list any more")
}

// complete adds to spec what its provider tells and the config does not say, and asks for the size of
// the context when nobody knows it. The model has no name when the user does not say.
func (m *modelMenu) complete(spec config.ModelSpec, info llm.ModelInfo) (config.ModelSpec, error) {
	if spec.ContextWindow == 0 {
		size, ok, err := m.r.askContextWindow(m.ctx, ui.TermSafe(spec.Model), info.MaxContext)
		if err != nil || !ok {
			return config.ModelSpec{}, err
		}
		spec.ContextWindow = size
	}
	isNew := !slices.ContainsFunc(m.known, spec.Same)
	if info.ID == "" || isNew || m.r.configPath() == "" {
		return spec, nil
	}
	told := spec
	if told.Pricing == (config.ModelPricing{}) {
		told.Pricing = info.Pricing
	}
	if len(told.Efforts) == 0 {
		told.Efforts = info.Efforts
	}
	told.Vision = told.Vision || info.Vision
	done, err := config.CompleteModel(m.r.configPath(), told)
	if err != nil {
		return spec, err
	}
	spec.Pricing, spec.Efforts, spec.Vision = done.Pricing, done.Efforts, done.Vision
	if i := slices.IndexFunc(m.snap.Choices, spec.Same); i >= 0 {
		choices := slices.Clone(m.snap.Choices)
		choices[i].Pricing, choices[i].Efforts, choices[i].Vision = spec.Pricing, spec.Efforts, spec.Vision
		m.r.setChoices(choices)
		m.snap.Choices = choices
	}
	return spec, nil
}

// use has spec answer in this session, and keeps it for the next time.
func (m *modelMenu) use(spec config.ModelSpec, info llm.ModelInfo) (string, error) {
	isNew := !slices.ContainsFunc(m.known, spec.Same)
	out, err := m.r.useModel(m.ctx, spec, m.effort, false)
	if err != nil {
		return "", err
	}
	m.lists.use(spec)
	if len(m.providers) > 1 {
		out += " of " + ui.TermSafe(defaultProviderName(spec.Provider))
	}
	out += " for this session"
	if !isNew {
		return out, nil
	}
	_, note, err := m.r.saveConfig(func(path string) (bool, error) { return config.SaveModelChoice(path, spec) })
	if err != nil {
		return out, err
	}
	m.r.setChoices(append(slices.Clone(m.snap.Choices), spec))
	lines := []string{out, "it is kept under " + recentTab + note}
	if spec.Pricing == (config.ModelPricing{}) && !slices.Contains(info.Tags, "free") {
		lines = append(lines, "no price known, so /cost does not count it; add pricing to its models.choices entry to fix that")
	}
	if !spec.Vision && !info.VisionKnown {
		lines = append(lines, "images stay off for it; set vision: true on its entry if it reads images")
	}
	return strings.Join(lines, "\n"), nil
}

// typedModel handles /model <name> [level] and /model <provider>/<name> [level]: a model that is set
// up, one that its provider lists, or else the list with the name searched in it.
func (r *Router) typedModel(ctx context.Context, name, effort string) (string, error) {
	snap := r.opts.Models.ModelsSnapshot()
	if slices.Contains(r.providerNames(), name) && effort != "" && !slices.Contains(config.ReasoningEfforts, effort) {
		name, effort = name+"/"+effort, "" // with a blank between the two
	}
	m := r.newModelMenu(ctx)
	m.effort = effort
	if spec, ok := findModel(m.known, name); ok {
		return m.use(spec, llm.ModelInfo{})
	}
	picker, canShow := r.opts.Picker.(modelPicker)
	if !r.canAsk() || !canShow {
		return r.selectUnlisted(snap.Main, name, effort)
	}
	if err := config.CheckModelName(name); err != nil {
		return "", err
	}
	provider, rest := r.currentProvider(), name
	p, after, _ := strings.Cut(name, "/")
	named := slices.Contains(m.providers, p) && after != ""
	if named {
		provider, rest = p, after
	}
	m.lists.wait(provider)
	info, ok := m.lists.find(provider, rest)
	switch {
	case !ok:
		if !named && len(m.lists.of(provider).Models) > 0 {
			provider = "" // another provider may have it
		}
		return m.run(picker, provider, rest)
	case info.Unfit != "":
		return "", fmt.Errorf("kode cannot work with %s: %s", ui.TermSafe(info.ID), info.Unfit)
	}
	spec, err := m.complete(m.specOf(provider, info), info)
	if err != nil || spec.Model == "" {
		return pickCancelled, err
	}
	return m.use(spec, info)
}
