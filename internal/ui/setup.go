package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// setupRun is one run of the setup: its page and what was answered so far.
type setupRun struct {
	p       *Prompter
	page    *setupPage
	current config.Config
	opts    OnboardingOptions
	home    string
	start   int // where on the page the open step begins

	preset  ProviderPreset
	prov    config.ProviderConfig
	key     setupKey
	silent  string // the address where nothing answered, "" when all is well
	model   string
	window  int
	zone    string // the address typed for the Memory Zone, offered again after a step back
	remote  *config.RemoteInput
	zoneKey setupKey
}

// setupKey is an API key as it was given to the setup.
type setupKey struct {
	value   config.Secret // to be saved, empty when the current one is kept or none is needed
	kept    bool
	refused bool // the provider does not take it, and the user keeps it nonetheless
	unasked bool // the provider could not be reached to ask it
}

// setupMove is how a step of the setup ended.
type setupMove int

const (
	setupOn     setupMove = iota // answered
	setupPassed                  // nothing was asked, so there is nothing to come back to
	setupBack                    // esc: to the step before
)

// keyEnv is the variable that holds the key of the provider of the setup.
const keyEnv = "KODE_API_KEY"

// RunOnboarding asks for the provider, its key, the model and the Memory Zone, one after
// the other; esc goes back by one, and out of the setup at the first. It writes no files
// itself; the caller persists the returned OnboardingInput via config.SaveOnboarding.
func (p *Prompter) RunOnboarding(ctx context.Context, current config.Config, opts OnboardingOptions) (OnboardingResult, error) {
	if !p.CanAnswer() {
		return OnboardingResult{Cancelled: true}, nil
	}
	_, _ = io.WriteString(p.out, "\n")
	s := &setupRun{p: p, current: current, opts: opts, home: cmp.Or(opts.HomeLabel, "~/.kode"), page: p.editor.openSetup()}
	defer s.page.close()
	s.page.lines = append(s.page.lines, setupHeader(p.styles))
	if done, err := s.run(ctx); err != nil || !done {
		return OnboardingResult{Cancelled: true}, err
	}
	return s.result(), nil
}

// run takes the steps until the last one is done, or false when the user left.
func (s *setupRun) run(ctx context.Context) (bool, error) {
	steps := []func(context.Context) (setupMove, error){s.askProvider, s.askKey, s.askModel, s.askMemoryZone}
	starts, passed := make([]int, len(steps)), make([]bool, len(steps))
	for at := 0; at < len(steps); {
		starts[at] = len(s.page.lines)
		s.start, s.page.leave = starts[at], "esc to go back"
		if at == 0 {
			s.page.leave = "esc to leave"
		}
		move, err := steps[at](ctx)
		if err = errors.Join(err, ctx.Err()); err != nil {
			return false, err
		}
		if move != setupBack {
			passed[at] = move == setupPassed
			at++
			continue
		}
		for at--; at >= 0 && passed[at]; {
			at--
		}
		if at < 0 {
			return false, nil
		}
		s.page.cut(starts[at])
	}
	return true, nil
}

func (s *setupRun) result() OnboardingResult {
	fastModel := ""
	if s.model == s.preset.Model {
		fastModel = s.preset.FastModel
	}
	res := OnboardingResult{
		Input: config.OnboardingInput{
			BaseURL:       s.prov.BaseURL,
			Protocol:      s.prov.Protocol,
			SignIn:        s.prov.SignIn,
			Model:         s.model,
			FastModel:     fastModel,
			ContextWindow: s.window,
			CacheMode:     s.preset.CacheMode,
			APIKeyEnv:     keyEnv,
			APIKey:        s.key.value,
			Remote:        s.remote,
		},
		ProviderLabel: s.preset.Label,
	}
	if s.key.refused {
		res.Warnings = append(res.Warnings, URLHost(s.prov.BaseURL)+" does not accept the key that you kept, so no message will be answered. Set another one with /provider.")
	}
	if s.key.unasked {
		res.Warnings = append(res.Warnings, URLHost(s.prov.BaseURL)+" could not be reached, so nobody knows yet whether the key is right. Check your network; /provider changes the address.")
	}
	if s.silent != "" {
		start := "start the model server"
		if s.preset.Name == "ollama" {
			start = "start Ollama (ollama serve)"
		}
		res.Warnings = append(res.Warnings, "Nothing answers at "+s.silent+" yet: "+start+" before your first message, or choose another provider with /setup.")
	}
	if s.zoneKey.refused {
		res.Warnings = append(res.Warnings, "The Memory Zone does not accept the key that you kept. /memory connect takes another one.")
	}
	return res
}

// stopped is for when the user did not wait for an answer: esc goes back, as at every
// question, and Ctrl+C leaves.
func (s *setupRun) stopped() error {
	if s.page.escaped.Load() {
		return nil
	}
	return ErrInputInterrupted
}

// answered replaces what the open step has on the page with its answer.
func (s *setupRun) answered(text string) {
	s.page.cut(s.start)
	s.page.say(s.p.styles.Dim, text)
}

// wrong says in place of all that stood below n what is wrong with an answer.
func (s *setupRun) wrong(n int, msg string) {
	s.page.cut(n)
	s.page.say(s.p.styles.DiffDel, msg)
}

// askProvider asks for the provider and, for a custom one, its base URL. A custom one at
// the URL of the current provider is that one.
func (s *setupRun) askProvider(ctx context.Context) (setupMove, error) {
	current := s.current.Providers[config.DefaultProvider]
	var presets []ProviderPreset
	var items []PickItem
	for _, preset := range providerPresets {
		if preset.SignIn == "" || s.opts.SignIn != nil {
			presets = append(presets, preset)
			items = append(items, PickItem{Label: preset.Label, Note: preset.Description, Start: preset.Label == s.preset.Label})
		}
	}
	items = append(items, CustomProviderItem)
	items[len(items)-1].Start = s.preset.Label == customProvider
	before, address := s.prov, strings.TrimSpace(current.BaseURL)
	if s.preset.Label == customProvider {
		address = before.BaseURL
	}
	// The address is the last thing that was asked for, so it is what a step back leads to.
	for atAddress := s.preset.Label == customProvider; ; atAddress = false {
		idx := len(presets)
		if !atAddress {
			picked, ok, err := s.p.Pick(ctx, "Choose a provider", items)
			if err != nil || !ok {
				return setupBack, err
			}
			idx = picked
		}
		if idx < len(presets) {
			s.preset = presets[idx]
			s.prov = config.ProviderConfig{Protocol: cmp.Or(s.preset.Protocol, config.ProtocolOpenAI), BaseURL: s.preset.BaseURL, SignIn: s.preset.SignIn}
			s.answered("Provider: " + s.preset.Label)
			break
		}
		s.page.leave = "esc to go back"
		address, ok, err := s.askBaseURL(ctx, address)
		if err != nil {
			return setupBack, err
		}
		if !ok {
			s.page.cut(s.start)
			s.page.leave = "esc to leave"
			continue
		}
		s.preset = ProviderPreset{Label: customProvider, CacheMode: "none", ContextWindow: 128000}
		if s.prov = (config.ProviderConfig{Protocol: config.ProtocolOpenAI, BaseURL: address}); config.SameBaseURL(current.BaseURL, address) {
			s.prov = current
			s.prov.SignIn = "" // the URL of the plan with a key
		}
		s.answered("Provider: " + shownAddress(address))
		break
	}
	if !config.SameOrigin(before.BaseURL, s.prov.BaseURL) {
		s.key = setupKey{} // it is no business of another host
	}
	if before.BaseURL != s.prov.BaseURL || before.Protocol != s.prov.Protocol {
		s.model = ""
	}
	return setupOn, nil
}

const customProvider = "Custom"

// askBaseURL asks for an address until it is one that kode may send a key to. A wrong one
// is not offered again: Enter would only bring the same answer.
func (s *setupRun) askBaseURL(ctx context.Context, def string) (string, bool, error) {
	for {
		typed, ok, err := s.p.readWithDefault(ctx, "Base URL", def)
		if err != nil || !ok {
			return "", false, err
		}
		address := config.CompleteURL(typed)
		problem := validateOnboardingURL(address)
		if problem == nil {
			return address, true, nil
		}
		s.wrong(s.start, problem.Error())
	}
}

// askKey asks for the key of the provider, or for the sign-in that takes its place.
func (s *setupRun) askKey(ctx context.Context) (setupMove, error) {
	s.silent = ""
	current := s.current.Providers[config.DefaultProvider]
	host := URLHost(s.prov.BaseURL)
	switch {
	case s.prov.SignIn != "":
		return s.signIn(ctx)
	case s.prov.Protocol == config.ProtocolVertex:
		return setupPassed, nil // it takes a credentials file, which config.yaml names
	case config.IsLoopbackURL(s.prov.BaseURL):
		// A model on this machine asks for no key, a gateway may.
		if s.opts.CheckKey == nil {
			return setupPassed, nil
		}
		var res KeyCheck
		s.page.during(s.p.styles.Dim, "looking for the server at "+host+"…", func() { res = s.opts.CheckKey(ctx, s.prov) })
		if res.Stopped {
			return setupBack, s.stopped()
		}
		if res.Unreachable {
			s.silent = host
			s.page.say(s.p.styles.Warn, "nothing answers at "+host+" yet")
		}
		if !res.Rejected {
			return setupPassed, nil
		}
		s.page.say(s.p.styles.Dim, "this server wants a key")
	}
	// The current key belongs to the current host: sent to another one it
	// would hand that host a credential it never issued.
	canKeep := !current.APIKey.IsEmpty() &&
		(current.APIKeyEnv == "" || current.APIKeyEnv == keyEnv) &&
		config.SameOrigin(current.BaseURL, s.prov.BaseURL)
	ask := secretQuestion{
		label:    "API key for " + TermSafe(host),
		host:     host,
		keyEnv:   keyEnv,
		canKeep:  canKeep,
		given:    s.key,
		required: "API key is required",
	}
	if s.opts.CheckKey != nil {
		ask.check = func(ctx context.Context, key config.Secret) KeyCheck {
			prov := s.prov
			prov.APIKey = key
			return s.opts.CheckKey(ctx, prov)
		}
	}
	key, ok, err := s.askSecret(ctx, ask)
	if err != nil || !ok {
		return setupBack, err
	}
	s.key = key
	if s.prov.APIKey = key.value; key.kept {
		s.prov.APIKey = current.APIKey
	}
	return setupOn, nil
}

// signIn has the user sign in, which nobody does twice: there is no way back to it.
func (s *setupRun) signIn(ctx context.Context) (setupMove, error) {
	s.page.settle() // the address of the sign-in is printed below
	s.page.escaped.Store(false)
	s.page.interrupted.Store(false)
	if err := s.opts.SignIn(ctx); err != nil {
		if errors.Is(err, context.Canceled) && s.page.interrupted.Load() {
			return setupBack, ErrInputInterrupted
		}
		end := "the sign-in failed: " + err.Error()
		if errors.Is(err, context.Canceled) {
			end = "the sign-in was given up"
		}
		s.page.say(s.p.styles.DiffDel, end)
		s.page.settle() // the address above it stays, and would go on asking for a sign-in
		return setupBack, ctx.Err()
	}
	s.page.say(s.p.styles.Dim, "Signed in with "+s.preset.Label)
	return setupPassed, nil
}

// askModel asks for the main model: from what the provider lists, or by
// name when it lists nothing.
func (s *setupRun) askModel(ctx context.Context) (setupMove, error) {
	suggested := s.preset.Model
	if old := s.current.Providers[config.DefaultProvider]; config.SameBaseURL(old.BaseURL, s.prov.BaseURL) && cmp.Or(old.Protocol, config.ProtocolOpenAI) == s.prov.Protocol {
		suggested = cmp.Or(strings.TrimSpace(s.current.Models.Main.Model), suggested)
	}
	var models []llm.ModelInfo
	var listErr error
	if s.opts.ListModels != nil && s.silent == "" {
		s.page.during(s.p.styles.Dim, "asking "+URLHost(s.prov.BaseURL)+" for its models…", func() {
			models, listErr = s.opts.ListModels(ctx, s.prov) // without a list the user types the name
		})
		if err := ctx.Err(); err != nil {
			return setupBack, err
		}
		if errors.Is(listErr, context.Canceled) {
			if err := s.stopped(); err != nil {
				return setupBack, err
			}
		}
	}
	for {
		picked, ok, err := s.pickModel(ctx, models, suggested)
		if err != nil || !ok {
			return setupBack, err
		}
		if picked.ID == "" {
			if picked.ID, ok, err = s.typeModel(ctx, suggested); err != nil {
				return setupBack, err
			}
			if !ok && len(models) > 0 {
				s.page.cut(s.start)
				continue // to the list
			}
			if !ok {
				return setupBack, nil
			}
		}
		s.model = picked.ID
		s.answered("Main model: " + s.model)
		if s.window = picked.ContextWindow; s.window == 0 {
			s.window = s.contextWindow(s.model)
		}
		return setupOn, nil
	}
}

// pickModel asks for one of models. The answer has no ID when the user wants to type a
// name, or has to.
func (s *setupRun) pickModel(ctx context.Context, models []llm.ModelInfo, suggested string) (llm.ModelInfo, bool, error) {
	if len(models) == 0 {
		return llm.ModelInfo{}, true, nil
	}
	items := make([]PickItem, len(models), len(models)+1)
	for i, m := range models {
		items[i] = PickItem{Label: m.ID, Current: strings.EqualFold(m.ID, suggested), Start: s.model != "" && m.ID == s.model}
		if m.ContextWindow > 0 {
			items[i].Note = FormatTokens(m.ContextWindow) + " context"
		}
	}
	idx, ok, err := s.p.Pick(ctx, "Choose the main model", append(items, PickItem{Label: "Type a model name…"}))
	if err != nil || !ok || idx == len(models) {
		return llm.ModelInfo{}, ok, err
	}
	return models[idx], true, nil
}

func (s *setupRun) typeModel(ctx context.Context, suggested string) (name string, ok bool, err error) {
	for name == "" {
		if name, ok, err = s.p.readWithDefault(ctx, "Main model", cmp.Or(s.model, suggested)); err != nil || !ok {
			return "", false, err
		}
		if name == "" {
			s.wrong(s.start, "model name is required")
		}
	}
	return name, true, nil
}

// contextWindow is that of a model whose provider does not tell it.
func (s *setupRun) contextWindow(model string) int {
	switch choice, inChoices := s.current.Models.FindChoice(model); {
	case model == s.current.Models.Main.Model && s.current.Models.Main.ContextWindow > 0:
		return s.current.Models.Main.ContextWindow
	case model == s.preset.Model:
	case inChoices && choice.ContextWindow > 0:
		return choice.ContextWindow
	default:
		s.page.say(s.p.styles.Dim, fmt.Sprintf("assuming a %d-token context window for %s; set models.main.context_window in %s/config.yaml if it differs",
			s.preset.ContextWindow, model, s.home))
	}
	return s.preset.ContextWindow
}

// secretQuestion asks for an API key.
type secretQuestion struct {
	label, host, keyEnv string
	canKeep             bool
	given               setupKey // what was typed here before the user came back
	allowEmpty          bool
	required            string
	check               func(context.Context, config.Secret) KeyCheck
}

// askSecret asks for a key until the provider takes it or the user keeps one that it does
// not take; ok is false when the user wants to go back.
func (s *setupRun) askSecret(ctx context.Context, q secretQuestion) (key setupKey, ok bool, err error) {
	switch {
	case !q.given.value.IsEmpty():
		s.page.enter = "enter to keep the key that you typed"
	case q.canKeep:
		s.page.enter = "enter to keep the current key"
	case q.allowEmpty:
		s.page.enter = "enter for no key"
	}
	defer func() { s.page.enter = "" }()
	n, unchecked := len(s.page.lines), config.Secret{}
	for {
		val, left, err := s.p.editor.readOnboardingLine(ctx, func() string { return s.secretPrompt(q) }, true)
		if err != nil || left {
			return setupKey{}, false, err
		}
		val = cmp.Or(strings.TrimSpace(val), unchecked.Value())
		if val == "" {
			switch {
			case !q.given.value.IsEmpty():
				s.keyAnswered(q, q.given, "")
				return q.given, true, nil
			case q.canKeep:
				s.answered(q.label + ": the current one")
				return setupKey{kept: true}, true, nil
			case q.allowEmpty:
				s.answered(q.label + ": none")
				return setupKey{}, true, nil
			}
			s.wrong(n, q.required)
			continue
		}
		if keyErr := config.CheckAPIKeyValue(val); keyErr != nil {
			s.wrong(n, keyErr.Error())
			continue
		}
		key = setupKey{value: config.NewSecret(val)}
		var res KeyCheck
		if q.check != nil {
			s.page.cut(n)
			s.page.during(s.p.styles.Dim, "checking the key with "+q.host+"…", func() { res = q.check(ctx, key.value) })
		}
		switch {
		case ctx.Err() != nil:
			return setupKey{}, false, ctx.Err()
		case res.Stopped:
			if err := s.stopped(); err != nil {
				return setupKey{}, false, err
			}
			s.page.say(s.p.styles.Dim, "you stopped the check of this key")
			unchecked, s.page.enter = key.value, "enter to check it again"
			continue
		case !res.Rejected:
			key.unasked = res.Unreachable
			s.keyAnswered(q, key, res.Detail)
			return key, true, nil
		}
		s.wrong(n, fmt.Sprintf("%s rejected this key (%s): type it again", q.host, res.Detail))
		key.refused = true
		unchecked, q.given, s.page.enter = config.Secret{}, key, "enter to keep the rejected key"
	}
}

// keyAnswered says on the page what became of a key; unchecked is why it could not be
// checked.
func (s *setupRun) keyAnswered(q secretQuestion, key setupKey, unchecked string) {
	switch {
	case key.refused:
		s.page.cut(s.start)
		s.page.say(s.p.styles.Warn, q.label+": kept, although "+q.host+" rejected it")
	case key.unasked:
		s.page.cut(s.start)
		s.page.say(s.p.styles.Warn, q.label+": not checked, as "+q.host+" could not be reached")
	case unchecked != "":
		s.answered(q.label + ": could not check the key: " + FormatError(unchecked) + "; saving it anyway")
	default:
		s.answered(q.label + ": ••••••••")
	}
}

// secretPrompt is the label of q with where its answer goes, as much of it as there is
// room for.
func (s *setupRun) secretPrompt(q secretQuestion) string {
	label, dim, room := "  "+s.p.styles.Bold(q.label), s.p.styles.Dim, s.p.editor.cols()-1
	prompt := label + " " + dim(fmt.Sprintf("(%s, saved to %s/.env)", q.keyEnv, s.home)) + ": "
	if visibleWidth(prompt)+minOnboardingInputCols <= room {
		return prompt
	}
	if prompt = label + " " + dim("("+q.keyEnv+")") + ": "; visibleWidth(prompt) <= room {
		return prompt
	}
	return label + ": "
}

// askMemoryZone asks for an optional Memory Zone server. An answer of nil leaves the
// one that is configured, if any.
func (s *setupRun) askMemoryZone(ctx context.Context) (setupMove, error) {
	existing := s.current.Remote
	existingURL := ""
	if existing.Mode == "sync" {
		existingURL = strings.TrimSpace(existing.URL)
	}
	for {
		offered := cmp.Or(s.zone, existingURL)
		s.remote, s.zoneKey = nil, setupKey{}
		s.page.cut(s.start)
		s.page.say(s.p.styles.Dim, "A Memory Zone is a server of your own that keeps what kode remembers, for all of your machines. Without one, just press enter.")
		address, ok, err := s.askZoneURL(ctx, offered)
		if address == "" && offered != existingURL {
			address = offered
		}
		switch {
		case err != nil || !ok:
			return setupBack, err
		case existingURL == "" && (address == "" || address == zoneOff):
			s.answered("Memory Zone: none")
			return setupOn, nil
		case address == "":
			s.answered("Memory Zone: " + shownAddress(existingURL))
			return setupOn, nil
		case address == zoneOff:
			s.answered("Memory Zone: off")
			s.remote = &config.RemoteInput{Mode: "local"}
			return setupOn, nil
		}
		s.zone = address
		s.answered("Memory Zone: " + shownAddress(address))
		local := config.IsLoopbackURL(address)
		canKeep := !existing.APIKey.IsEmpty() && config.SameOrigin(existing.URL, address)
		env := cmp.Or(strings.TrimSpace(existing.APIKeyEnv), config.DefaultRemoteAPIKeyEnv)
		ask := secretQuestion{
			label:      "Memory Zone API key for " + TermSafe(URLHost(address)),
			host:       URLHost(address),
			keyEnv:     env,
			canKeep:    canKeep,
			allowEmpty: local,
			required:   "API key is required for a Memory Zone on another machine",
		}
		if s.opts.CheckRemote != nil {
			ask.check = func(ctx context.Context, key config.Secret) KeyCheck { return s.opts.CheckRemote(ctx, address, key) }
		}
		s.start++ // the address stays above the key
		key, ok, err := s.askSecret(ctx, ask)
		s.start--
		if err != nil {
			return setupBack, err
		}
		if !ok {
			continue // to the address
		}
		s.zoneKey = key
		s.remote = &config.RemoteInput{
			Mode:      "sync",
			URL:       address,
			APIKeyEnv: env,
			SetKey:    !key.kept && (!key.value.IsEmpty() || (!canKeep && local && !existing.APIKey.IsEmpty())),
			APIKey:    key.value,
		}
		return setupOn, nil
	}
}

// zoneOff is the answer that ends the use of the Memory Zone that is configured.
const zoneOff = "off"

// askZoneURL asks for the address of a Memory Zone: "" keeps the existing one.
func (s *setupRun) askZoneURL(ctx context.Context, existing string) (address string, ok bool, err error) {
	hint := "(optional)"
	s.page.enter = "enter to skip it"
	if existing != "" {
		hint, s.page.enter = "["+shownAddress(existing)+"]", "enter to keep it, off to go without one"
	}
	defer func() { s.page.enter = "" }()
	n := len(s.page.lines)
	prompt := "  " + s.p.styles.Bold("Memory Zone URL") + " " + s.p.styles.Dim(hint) + ": "
	for {
		val, left, err := s.p.editor.readOnboardingLine(ctx, func() string { return prompt }, false)
		if err != nil || left {
			return "", false, err
		}
		val = strings.TrimSpace(val)
		switch {
		case val == "":
			return "", true, nil
		case existing != "" && (strings.EqualFold(val, zoneOff) || strings.EqualFold(val, "local")):
			return zoneOff, true, nil
		}
		val = config.CompleteURL(val)
		problem := validateOnboardingURL(val)
		if problem == nil {
			return val, true, nil
		}
		s.wrong(n, problem.Error())
	}
}
