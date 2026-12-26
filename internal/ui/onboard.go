package ui

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// OnboardingResult captures the provider, model, and API key gathered by the
// interactive onboarding wizard.
type OnboardingResult struct {
	Input         config.OnboardingInput
	ProviderLabel string
	Cancelled     bool
}

// OnboardingOptions configures RunOnboarding.
type OnboardingOptions struct {
	// HomeLabel is the kode home as the user should read it (for example
	// ~/.kode), already safe to print.
	HomeLabel string
	// CheckKey asks the provider once whether it accepts its key; nil skips the
	// check.
	CheckKey func(ctx context.Context, p config.ProviderConfig) KeyCheck
	// ListModels returns the models of the provider, to pick one from. Without
	// it, or with an error, the user types a name.
	ListModels func(ctx context.Context, p config.ProviderConfig) ([]llm.ModelInfo, error)
	// SignIn signs the user in with ChatGPT; nil leaves that provider out.
	SignIn func(ctx context.Context) error
	// CheckRemote probes an optional Memory Zone server at baseURL once with
	// key; nil skips the check.
	CheckRemote func(ctx context.Context, baseURL string, key config.Secret) KeyCheck
}

// KeyCheck is what the provider said about an API key.
type KeyCheck struct {
	// Rejected is set when the provider refused the key (401 or 403).
	Rejected bool
	// Detail says why: the status for a rejected key, or why the key could
	// not be checked; empty when the key was accepted.
	Detail string
}

// ProviderPreset is a known provider that setup and /provider offer.
type ProviderPreset struct {
	Label       string
	Description string
	// Name is the provider name /provider saves it under unless the user types
	// another; setup configures the default one.
	Name      string
	BaseURL   string
	CacheMode string
	// Protocol is what the provider speaks, "" for OpenAI chat completions, and
	// SignIn what it takes in place of a key.
	Protocol, SignIn string
	// Model is what setup suggests, with FastModel next to it, and
	// ContextWindow that of a model whose own is not known.
	Model, FastModel string
	ContextWindow    int
}

var providerPresets = []ProviderPreset{
	{
		Label: "OpenAI", Description: "api.openai.com/v1 · GPT, with an API key", Name: "openai",
		BaseURL: config.OpenAIBaseURL, CacheMode: "none", Model: "gpt-4.1", FastModel: "gpt-4.1-mini", ContextWindow: 128000,
	},
	{
		Label: "OpenRouter", Description: "openrouter.ai/api/v1 · Claude / GPT / Gemini", Name: "openrouter",
		BaseURL: "https://openrouter.ai/api/v1", CacheMode: "ephemeral_blocks", Model: "anthropic/claude-sonnet-4", FastModel: "anthropic/claude-3.5-haiku", ContextWindow: 200000,
	},
	{
		Label: "NanoGPT", Description: "api.nano-gpt.com/api/v1 · many open and closed models", Name: "nanogpt",
		BaseURL: "https://api.nano-gpt.com/api/v1", CacheMode: "none", ContextWindow: 128000,
	},
	{
		Label: "DeepSeek", Description: "api.deepseek.com · DeepSeek's own API, with an API key", Name: "deepseek",
		BaseURL: config.DeepSeekBaseURL, Protocol: config.ProtocolDeepSeek, CacheMode: "none", Model: "deepseek-flash", ContextWindow: 1_000_000,
	},
	{
		Label: "Ollama (local)", Description: "localhost:11434/v1 · local model, no API key needed", Name: "ollama",
		BaseURL: "http://localhost:11434/v1", CacheMode: "none", Model: "qwen2.5-coder:14b", ContextWindow: 32768,
	},
	{
		Label: "Anthropic", Description: "api.anthropic.com · Claude, with an API key", Name: "anthropic",
		BaseURL: "https://api.anthropic.com", Protocol: config.ProtocolAnthropic, ContextWindow: 200000,
	},
	{
		Label: "Google Gemini", Description: "generativelanguage.googleapis.com · Gemini, with an API key", Name: "gemini",
		BaseURL: "https://generativelanguage.googleapis.com", Protocol: config.ProtocolGemini, ContextWindow: 1048576,
	},
	{
		Label: "ChatGPT plan", Description: "sign in with ChatGPT · Plus, Pro and other plans, no API key", Name: "chatgpt",
		BaseURL: config.OpenAIBaseURL, Protocol: config.ProtocolResponses, SignIn: config.SignInChatGPT, ContextWindow: 128000,
	},
}

// ProviderPresets lists the known providers, for setup and /provider alike.
func ProviderPresets() []ProviderPreset { return slices.Clone(providerPresets) }

// CustomProviderItem is the row after the presets, for any other endpoint.
var CustomProviderItem = PickItem{Label: "Custom base URL…", Note: "any OpenAI-compatible endpoint, such as vLLM, LiteLLM or a proxy"}

// ReadSecretLine reads a single line of sensitive input (such as an API key) in
// raw TTY mode without echoing the typed or pasted characters, displaying masked
// bullets instead. Esc or Ctrl+D returns cancelled=true with a nil error; Ctrl+C
// returns cancelled=true with ErrInputInterrupted.
func (e *Editor) ReadSecretLine(ctx context.Context, prompt string) (string, bool, error) {
	return e.readOnboardingLine(ctx, prompt, true)
}

// minOnboardingInputCols is the narrowest input field kept on the prompt's
// row; with less room the field gets a row of its own.
const minOnboardingInputCols = 12

func (e *Editor) readOnboardingLine(ctx context.Context, prompt string, mask bool) (string, bool, error) {
	e.lockInput()
	defer e.unlockInput()

	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	e.src.ctx = ctx

	if !e.tty.IsTerminal() {
		return e.readOnboardingLineNotTTY(prompt)
	}

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return "", true, err
	}
	defer restore()

	line := onboardingLine{editor: e, ctx: ctx, prompt: prompt, mask: mask}
	return line.read()
}

// readOnboardingLineNotTTY writes the prompt and reads one line from a pipe or
// a file: no keys, no frame. The last line without a newline is the answer
// unless it is empty, which cancels.
func (e *Editor) readOnboardingLineNotTTY(prompt string) (string, bool, error) {
	if prompt != "" {
		_, _ = io.WriteString(e.out, prompt)
	}
	line, err := e.bufIn.ReadString('\n')
	if err == nil {
		return strings.TrimRight(line, "\r\n"), false, nil
	}
	if !errors.Is(err, io.EOF) {
		return "", true, err
	}
	trimmed := strings.TrimRight(line, "\r\n")
	if trimmed == "" {
		return "", true, nil
	}
	return trimmed, false, nil
}

// onboardingLine is the line of one onboarding prompt as it is typed: the
// clusters so far, the caret in them and the terminal rows the last frame took.
type onboardingLine struct {
	editor   *Editor
	ctx      context.Context
	prompt   string
	mask     bool
	clusters []string
	cursor   int
	rows     int
}

// read draws the line and takes keys until one ends the prompt.
func (l *onboardingLine) read() (string, bool, error) {
	l.redraw()
	l.editor.screen.paintNow()

	for {
		if err := l.ctx.Err(); err != nil {
			l.finish()
			return "", true, err
		}
		ev, readErr := l.editor.readInputEvent()
		if readErr != nil {
			l.finish()
			if errors.Is(readErr, io.EOF) {
				return "", true, nil
			}
			return "", true, readErr
		}

		switch ev.kind {
		case keyCtrlC:
			l.finish()
			return "", true, ErrInputInterrupted
		case keyEscape, keyCtrlD:
			l.finish()
			return "", true, nil
		case keyEnter:
			l.finish()
			return strings.Join(l.clusters, ""), false, nil
		}
		if l.edit(ev) {
			l.redraw()
		}
	}
}

// redraw draws the line as it is now, replacing the rows the last frame took.
func (l *onboardingLine) redraw() {
	cols, _, _ := l.editor.tty.Size()
	if cols <= 0 {
		cols = defaultTermWidth
	}
	lines, caret := onboardingLineFrame(l.prompt, l.clusters, l.cursor, l.mask, cols)
	var b bytes.Buffer
	if l.rows > 1 {
		_, _ = fmt.Fprintf(&b, "\x1b[%dA", l.rows-1)
	}
	b.WriteString("\r\x1b[J")
	b.WriteString(strings.Join(lines, "\r\n"))
	b.WriteString("\r")
	if caret > 0 {
		_, _ = fmt.Fprintf(&b, "\x1b[%dC", caret)
	}
	l.rows = len(lines)
	writeLive(l.editor.out, b.Bytes(), l.rows)
}

// finish leaves the last frame in the conversation and moves below it.
func (l *onboardingLine) finish() { writeLive(l.editor.out, []byte("\r\n"), 0) }

// edit applies a key that moves the caret or changes the text, and reports
// whether the frame is to be drawn again: text with nothing to add leaves it
// as it was.
func (l *onboardingLine) edit(ev inputEvent) (redraw bool) {
	switch ev.kind {
	case keyBackspace:
		l.backspace()
	case keyDelete:
		l.deleteForward()
	case keyLeft:
		l.moveCursor(-1)
	case keyRight:
		l.moveCursor(1)
	case keyHome:
		l.cursor = 0
	case keyEnd:
		l.cursor = len(l.clusters)
	case keyCtrlU:
		l.clear()
	case keyCtrlW:
		l.deleteWordBack()
	case keyText, keyPaste:
		return l.insertText(ev.text)
	}
	return true
}

// clear empties the line and puts the caret at its start.
func (l *onboardingLine) clear() { l.clusters, l.cursor = nil, 0 }

// backspace removes the cluster before the caret.
func (l *onboardingLine) backspace() {
	if l.cursor > 0 {
		l.clusters = append(l.clusters[:l.cursor-1], l.clusters[l.cursor:]...)
		l.cursor--
	}
}

// deleteForward removes the cluster under the caret.
func (l *onboardingLine) deleteForward() {
	if l.cursor < len(l.clusters) {
		l.clusters = append(l.clusters[:l.cursor], l.clusters[l.cursor+1:]...)
	}
}

// moveCursor moves the caret by delta clusters, stopping at either end.
func (l *onboardingLine) moveCursor(delta int) {
	l.cursor = min(max(0, l.cursor+delta), len(l.clusters))
}

// deleteWordBack removes the word before the caret, or the whole line when
// mask is set, so no part of a secret stays behind.
func (l *onboardingLine) deleteWordBack() {
	if l.mask {
		l.clear()
		return
	}
	if l.cursor == 0 {
		return
	}
	cut := l.cursor
	for cut > 0 && strings.TrimSpace(l.clusters[cut-1]) == "" {
		cut--
	}
	for cut > 0 && strings.TrimSpace(l.clusters[cut-1]) != "" {
		cut--
	}
	l.clusters = append(l.clusters[:cut], l.clusters[l.cursor:]...)
	l.cursor = cut
}

// insertText puts the text at the caret, flattened to one line and cut to what
// an answer takes, and reports whether anything went in.
func (l *onboardingLine) insertText(raw string) bool {
	cleaned := sanitizeSingleLineInput(raw)
	if cleaned == "" {
		return false
	}
	added := splitGraphemes(cleaned)
	if len(l.clusters)+len(added) > maxAskCustomBytes {
		added = added[:max(0, maxAskCustomBytes-len(l.clusters))]
	}
	if len(added) == 0 {
		return false
	}
	next := make([]string, 0, len(l.clusters)+len(added))
	next = append(next, l.clusters[:l.cursor]...)
	next = append(next, added...)
	next = append(next, l.clusters[l.cursor:]...)
	l.clusters = next
	l.cursor += len(added)
	return true
}

// onboardingLineFrame lays out an input line for a terminal cols wide. The
// prompt and the field share a row when at least minOnboardingInputCols
// columns are left for the field; otherwise the prompt, cut to fit, takes a
// row and the field is on the next. No row reaches the last column, so the
// terminal never wraps one. caret is the caret's column on the last row.
func onboardingLineFrame(prompt string, clusters []string, cursor int, mask bool, cols int) (lines []string, caret int) {
	width := max(1, cols-1)
	if pw := visibleWidth(prompt); width-pw >= minOnboardingInputCols {
		field, at := inputField(clusters, cursor, mask, width-pw)
		return []string{prompt + field}, pw + at
	}
	indent := "  "
	if width < 10 {
		indent = ""
	}
	field, at := inputField(clusters, cursor, mask, max(1, width-len(indent)))
	return []string{clipStyled(strings.TrimRight(prompt, " "), width), indent + field}, len(indent) + at
}

// inputField shows the typed clusters in at most w columns (bullets when
// mask is set) and returns the caret's column in it. Text wider than w shows
// the part around the caret, with "…" where it was cut.
func inputField(clusters []string, cursor int, mask bool, w int) (string, int) {
	cells := make([]string, len(clusters))
	widths := make([]int, len(clusters))
	total := 0
	for i, cl := range clusters {
		cells[i] = "•"
		if !mask {
			cells[i] = TermSafe(cl)
		}
		widths[i] = max(1, uniseg.StringWidth(cells[i]))
		total += widths[i]
	}
	if total < w {
		at := 0
		for _, cw := range widths[:cursor] {
			at += cw
		}
		return strings.Join(cells, ""), at
	}
	// Keep the caret in view: take clusters back from it, then after it.
	lo, used := cursor, 0
	for lo > 0 && used+widths[lo-1] <= w-2 {
		lo--
		used += widths[lo]
	}
	at := used
	hi := cursor
	for hi < len(cells) && used+widths[hi] <= w-2 {
		used += widths[hi]
		hi++
	}
	var b strings.Builder
	if lo > 0 {
		b.WriteString("…")
		at++
	}
	b.WriteString(strings.Join(cells[lo:hi], ""))
	if hi < len(cells) {
		b.WriteString("…")
	}
	return b.String(), at
}

func sanitizeSingleLineInput(raw string) string {
	s := sanitizeInputText(raw, false)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

// RunOnboarding runs an inline Claude Code-style provider setup wizard directly
// inside the terminal. It writes no files itself; the caller persists the
// returned OnboardingInput via config.SaveOnboarding.
func (p *Prompter) RunOnboarding(ctx context.Context, current config.Config, opts OnboardingOptions) (OnboardingResult, error) {
	if !p.CanAnswer() {
		return OnboardingResult{Cancelled: true}, nil
	}
	cancelled := func(err error) (OnboardingResult, error) { return OnboardingResult{Cancelled: true}, err }
	home := opts.HomeLabel
	if home == "" {
		home = "~/.kode"
	}

	_, _ = io.WriteString(p.out, "\n"+p.styles.Accent("kode setup")+" "+p.styles.Dim("— configure your default AI provider; /provider adds more (esc to cancel)")+"\n")

	const apiKeyEnv = "KODE_API_KEY"
	preset, prov, apiKey, ok, err := p.askSetupProvider(ctx, current.Providers[config.DefaultProvider], apiKeyEnv, home, opts)
	if err != nil || !ok {
		return cancelled(err)
	}
	model, ctxWindow, ok, err := p.pickSetupModel(ctx, current, preset, prov, home, opts.ListModels)
	if err != nil || !ok {
		return cancelled(err)
	}
	fastModel := ""
	if model == preset.Model {
		fastModel = preset.FastModel
	}

	remoteIn, remoteOK, remoteErr := p.runOnboardingRemote(ctx, current.Remote, home, opts.CheckRemote)
	if !remoteOK {
		return cancelled(remoteErr)
	}

	return OnboardingResult{
		Input: config.OnboardingInput{
			BaseURL:       prov.BaseURL,
			Protocol:      prov.Protocol,
			SignIn:        prov.SignIn,
			Model:         model,
			FastModel:     fastModel,
			ContextWindow: ctxWindow,
			CacheMode:     preset.CacheMode,
			APIKeyEnv:     apiKeyEnv,
			APIKey:        apiKey,
			Remote:        remoteIn,
		},
		ProviderLabel: preset.Label,
	}, nil
}

// askSetupProvider asks for the provider and for its key or sign-in. Leaving the
// question for the key goes back to the providers: another one was meant. apiKey
// is the one to save, and prov has the one in use.
func (p *Prompter) askSetupProvider(
	ctx context.Context, current config.ProviderConfig, keyEnv, home string, opts OnboardingOptions,
) (preset ProviderPreset, prov config.ProviderConfig, apiKey config.Secret, ok bool, err error) {
	for {
		if preset, prov, ok, err = p.pickSetupProvider(ctx, current, opts.SignIn != nil); err != nil || !ok {
			return preset, prov, apiKey, false, err
		}
		p.setupLine(p.styles.Dim, "Provider: "+preset.Label)
		if prov.SignIn != "" {
			err = opts.SignIn(ctx)
			return preset, prov, apiKey, err == nil, err
		}
		var kept bool
		if apiKey, kept, ok, err = p.askSetupKey(ctx, current, prov, keyEnv, home, opts.CheckKey); err != nil {
			return preset, prov, apiKey, false, err
		}
		if ok {
			if prov.APIKey = apiKey; kept {
				prov.APIKey = current.APIKey
			}
			return preset, prov, apiKey, true, nil
		}
		p.setupLine(p.styles.Dim, "another provider then, or esc to leave the setup")
	}
}

// pickSetupProvider asks for the provider and, for a custom one, its base URL.
// A custom one at the URL of the current provider is that one.
func (p *Prompter) pickSetupProvider(ctx context.Context, current config.ProviderConfig, signIn bool) (ProviderPreset, config.ProviderConfig, bool, error) {
	var presets []ProviderPreset
	var items []PickItem
	for _, preset := range providerPresets {
		if preset.SignIn == "" || signIn {
			presets = append(presets, preset)
			items = append(items, PickItem{Label: preset.Label, Note: preset.Description})
		}
	}
	idx, ok, err := p.Pick(ctx, "Choose a provider", append(items, CustomProviderItem))
	if err != nil || !ok {
		return ProviderPreset{}, config.ProviderConfig{}, false, err
	}
	if idx < len(presets) {
		preset := presets[idx]
		return preset, config.ProviderConfig{Protocol: cmp.Or(preset.Protocol, config.ProtocolOpenAI), BaseURL: preset.BaseURL, SignIn: preset.SignIn}, true, nil
	}
	custom := ProviderPreset{Label: "Custom", CacheMode: "none", ContextWindow: 128000}
	baseURL := strings.TrimSpace(current.BaseURL)
	for {
		if baseURL, ok, err = p.readWithDefault(ctx, "Base URL", baseURL); err != nil || !ok {
			return custom, config.ProviderConfig{}, false, err
		}
		if err := validateOnboardingURL(baseURL); err != nil {
			p.setupLine(p.styles.DiffDel, err.Error())
			continue
		}
		if config.SameBaseURL(current.BaseURL, baseURL) {
			current.SignIn = "" // the URL of the plan with a key
			return custom, current, true, nil
		}
		return custom, config.ProviderConfig{Protocol: config.ProtocolOpenAI, BaseURL: baseURL}, true, nil
	}
}

// pickSetupModel asks for the main model: from what the provider lists, or by
// name when it lists nothing.
func (p *Prompter) pickSetupModel(
	ctx context.Context,
	current config.Config,
	preset ProviderPreset,
	prov config.ProviderConfig,
	home string,
	list func(context.Context, config.ProviderConfig) ([]llm.ModelInfo, error),
) (model string, contextWindow int, ok bool, err error) {
	suggested := preset.Model
	if old := current.Providers[config.DefaultProvider]; config.SameBaseURL(old.BaseURL, prov.BaseURL) && cmp.Or(old.Protocol, config.ProtocolOpenAI) == prov.Protocol {
		suggested = cmp.Or(strings.TrimSpace(current.Models.Main.Model), suggested)
	}
	var models []llm.ModelInfo
	if list != nil {
		models, _ = list(ctx, prov) // without a list the user types the name
		if err := ctx.Err(); err != nil {
			return "", 0, false, err
		}
	}
	if len(models) > 0 {
		items := make([]PickItem, len(models), len(models)+1)
		for i, m := range models {
			items[i] = PickItem{Label: m.ID, Current: strings.EqualFold(m.ID, suggested)}
			if m.ContextWindow > 0 {
				items[i].Note = FormatTokens(m.ContextWindow) + " context"
			}
		}
		idx, picked, err := p.Pick(ctx, "Choose the main model", append(items, PickItem{Label: "Type a model name…"}))
		if err != nil || !picked {
			return "", 0, false, err
		}
		if idx < len(models) {
			m := models[idx]
			if m.ContextWindow == 0 {
				m.ContextWindow = p.setupContextWindow(current, preset, m.ID, home)
			}
			p.setupLine(p.styles.Dim, "Main model: "+m.ID)
			return m.ID, m.ContextWindow, true, nil
		}
	}
	for {
		if model, ok, err = p.readWithDefault(ctx, "Main model", suggested); err != nil || !ok {
			return "", 0, false, err
		}
		if model != "" {
			return model, p.setupContextWindow(current, preset, model, home), true, nil
		}
		p.setupLine(p.styles.DiffDel, "model name is required")
	}
}

func (p *Prompter) setupContextWindow(current config.Config, preset ProviderPreset, model, home string) int {
	ctxWindow := preset.ContextWindow
	switch choice, inChoices := current.Models.FindChoice(model); {
	case model == current.Models.Main.Model && current.Models.Main.ContextWindow > 0:
		return current.Models.Main.ContextWindow
	case model == preset.Model:
		return ctxWindow
	case inChoices && choice.ContextWindow > 0:
		return choice.ContextWindow
	default:
		p.setupLine(p.styles.Dim, fmt.Sprintf("assuming a %d-token context window for %s; set models.main.context_window in %s/config.yaml if it differs",
			ctxWindow, model, home))
		return ctxWindow
	}
}

type setupSecretOpts struct {
	label       string
	baseURL     string
	keyEnv      string
	home        string
	canKeep     bool
	keepHint    string
	allowEmpty  bool
	requiredMsg string
	check       func(context.Context, string, config.Secret) KeyCheck
}

// askSetupKey asks for the key of prov. The key is empty when the current one is
// kept or none is needed, and done is false when the user cancelled.
func (p *Prompter) askSetupKey(
	ctx context.Context,
	current, prov config.ProviderConfig,
	keyEnv, home string,
	check func(context.Context, config.ProviderConfig) KeyCheck,
) (key config.Secret, kept, done bool, err error) {
	// Vertex AI takes no key, only a credentials file that config.yaml names.
	if prov.Protocol == config.ProtocolVertex {
		return config.Secret{}, false, true, nil
	}
	if config.IsLoopbackURL(prov.BaseURL) {
		// A model on this machine asks for none, a gateway may.
		if check == nil || !check(ctx, prov).Rejected {
			return config.Secret{}, false, true, nil
		}
		p.setupLine(p.styles.Dim, "this server wants a key")
	}
	var checkKey func(context.Context, string, config.Secret) KeyCheck
	if check != nil {
		checkKey = func(ctx context.Context, _ string, key config.Secret) KeyCheck {
			prov.APIKey = key
			return check(ctx, prov)
		}
	}
	host := TermSafe(urlHost(prov.BaseURL))
	// The current key belongs to the current host: sent to another one it
	// would hand that host a credential it never issued.
	canKeep := !current.APIKey.IsEmpty() &&
		(current.APIKeyEnv == "" || current.APIKeyEnv == keyEnv) &&
		config.SameOrigin(current.BaseURL, prov.BaseURL)
	return p.readSetupSecret(ctx, setupSecretOpts{
		label:       "API key for " + host,
		baseURL:     prov.BaseURL,
		keyEnv:      keyEnv,
		home:        home,
		canKeep:     canKeep,
		keepHint:    "enter to keep the current key",
		requiredMsg: "API key is required (or press esc for another provider)",
		check:       checkKey,
	})
}

func (p *Prompter) readSetupSecret(ctx context.Context, cfg setupSecretOpts) (key config.Secret, kept, done bool, err error) {
	rejected := ""
	hint, short := fmt.Sprintf("(%s, saved to %s/.env)", cfg.keyEnv, cfg.home), "("+cfg.keyEnv+")"
	switch {
	case cfg.canKeep:
		hint, short = fmt.Sprintf("(%s, %s)", cfg.keyEnv, cfg.keepHint), "(enter keeps current)"
	case cfg.allowEmpty:
		hint, short = fmt.Sprintf("(%s, enter for no key)", cfg.keyEnv), "(enter for no key)"
	}
	for {
		prompt := "  " + p.styles.Bold(cfg.label) + " " + p.styles.Dim(hint) + ": "
		if visibleWidth(prompt)+minOnboardingInputCols > p.termCols()-1 {
			prompt = "  " + p.styles.Bold(cfg.label) + " " + p.styles.Dim(short) + ": "
		}
		val, cancelledRead, readErr := p.editor.ReadSecretLine(ctx, prompt)
		if readErr != nil || cancelledRead {
			return config.Secret{}, false, false, readErr
		}
		val = strings.TrimSpace(val)
		if val == "" {
			switch {
			case rejected != "":
				return config.NewSecret(rejected), false, true, nil
			case cfg.canKeep:
				return config.Secret{}, true, true, nil
			case cfg.allowEmpty:
				return config.Secret{}, false, true, nil
			default:
				p.setupLine(p.styles.DiffDel, cfg.requiredMsg)
				continue
			}
		}
		if keyErr := config.CheckAPIKeyValue(val); keyErr != nil {
			p.setupLine(p.styles.DiffDel, keyErr.Error())
			continue
		}
		refused := p.checkSetupKey(ctx, cfg.baseURL, config.NewSecret(val), cfg.check)
		if err := ctx.Err(); err != nil {
			return config.Secret{}, false, false, err
		}
		if !refused {
			return config.NewSecret(val), false, true, nil
		}
		rejected = val
		hint, short = "(enter to keep the rejected key)", "(enter keeps it)"
	}
}

// runOnboardingRemote asks an optional, Enter-skippable Memory Zone step at
// the end of onboarding / /setup. Returning (nil, true, nil) leaves remote untouched.
func (p *Prompter) runOnboardingRemote(
	ctx context.Context,
	existing config.RemoteConfig,
	home string,
	checkRemote func(context.Context, string, config.Secret) KeyCheck,
) (*config.RemoteInput, bool, error) {
	existingURL := ""
	if existing.Mode == "sync" {
		existingURL = strings.TrimSpace(existing.URL)
	}
	remoteURL, keepExisting, disableRemote, ok, err := p.readOnboardingRemoteURL(ctx, existingURL)
	if !ok {
		return nil, false, err
	}
	if keepExisting {
		return nil, true, nil
	}
	if disableRemote {
		return &config.RemoteInput{Mode: "local"}, true, nil
	}

	apiKeyEnv := strings.TrimSpace(existing.APIKeyEnv)
	if apiKeyEnv == "" {
		apiKeyEnv = config.DefaultRemoteAPIKeyEnv
	}
	host := TermSafe(urlHost(remoteURL))
	canKeep := !existing.APIKey.IsEmpty() && config.SameOrigin(existing.URL, remoteURL)
	isLoopback := config.IsLoopbackURL(remoteURL)
	key, kept, done, err := p.readSetupSecret(ctx, setupSecretOpts{
		label:       "Memory Zone API key for " + host,
		baseURL:     remoteURL,
		keyEnv:      apiKeyEnv,
		home:        home,
		canKeep:     canKeep,
		keepHint:    "enter to keep current",
		allowEmpty:  isLoopback,
		requiredMsg: "API key is required for non-local Memory Zone (or press esc to cancel)",
		check:       checkRemote,
	})
	if !done {
		return nil, false, err
	}
	setKey := !kept && (!key.IsEmpty() || (!canKeep && isLoopback && !existing.APIKey.IsEmpty()))
	return &config.RemoteInput{
		Mode:      "sync",
		URL:       remoteURL,
		APIKeyEnv: apiKeyEnv,
		SetKey:    setKey,
		APIKey:    key,
	}, true, nil
}

func (p *Prompter) readOnboardingRemoteURL(
	ctx context.Context,
	existingURL string,
) (remoteURL string, keepExisting, disableRemote, ok bool, err error) {
	hint := "(optional, enter to skip)"
	if existingURL != "" {
		hint = fmt.Sprintf("[%s] (enter to keep, 'off' to disable)", TermSafe(existingURL))
	}
	prompt := "  " + p.styles.Bold("Memory Zone URL") + " " + p.styles.Dim(hint) + ": "
	for {
		val, cancelled, readErr := p.editor.readOnboardingLine(ctx, prompt, false)
		if readErr != nil || cancelled {
			return "", false, false, false, readErr
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return "", true, false, true, nil
		}
		if existingURL != "" && (strings.EqualFold(val, "off") || strings.EqualFold(val, "local")) {
			return "", false, true, true, nil
		}
		if valErr := validateOnboardingURL(val); valErr != nil {
			p.setupLine(p.styles.DiffDel, valErr.Error())
			continue
		}
		return val, false, false, true, nil
	}
}

// checkSetupKey tells the user what the provider says to key, and reports
// whether it refuses it.
func (p *Prompter) checkSetupKey(ctx context.Context, baseURL string, key config.Secret, check func(context.Context, string, config.Secret) KeyCheck) bool {
	if check == nil {
		return false
	}
	host := TermSafe(urlHost(baseURL))
	p.setupLine(p.styles.Dim, "checking the key with "+host+"…")
	res := check(ctx, baseURL, key)
	switch {
	case ctx.Err() != nil:
	case res.Rejected:
		p.setupLine(p.styles.DiffDel, fmt.Sprintf("%s rejected this key (%s); type it again, or press enter to keep it", host, res.Detail))
	case res.Detail != "":
		p.setupLine(p.styles.Dim, "could not check the key: "+res.Detail+"; saving it anyway")
	}
	return res.Rejected
}

// setupLine says msg on lines of its own in the wizard.
func (p *Prompter) setupLine(style func(string) string, msg string) {
	var b strings.Builder
	for ln := range strings.SplitSeq(WrapPlainWords(TermSafe(msg), max(10, p.termCols()-3)), "\n") {
		b.WriteString("  " + style(ln) + "\n")
	}
	_, _ = io.WriteString(p.out, b.String())
}

// termCols is the width the wizard lays its lines out for.
func (p *Prompter) termCols() int {
	cols, _, err := p.editor.tty.Size()
	if err != nil || cols <= 0 {
		return defaultTermWidth
	}
	return cols
}

// readWithDefault prompts for label, showing def in brackets, and returns
// the trimmed answer or def for an empty one. done is false when the user
// cancelled; err is then the reason, if any.
func (p *Prompter) readWithDefault(ctx context.Context, label, def string) (val string, done bool, err error) {
	prompt := "  " + p.styles.Bold(label) + ": "
	if def != "" {
		prompt = "  " + p.styles.Bold(label) + " " + p.styles.Dim("["+TermSafe(def)+"]") + ": "
	}
	val, cancelled, err := p.editor.readOnboardingLine(ctx, prompt, false)
	if err != nil || cancelled {
		return "", false, err
	}
	if val = strings.TrimSpace(val); val == "" {
		val = def
	}
	return val, true, nil
}

// validateOnboardingURL applies the rule config.Validate enforces for
// providers.*.base_url, so the wizard never saves a URL kode will refuse.
func validateOnboardingURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("base URL is required")
	}
	return config.CheckBaseURL(raw)
}

func urlHost(raw string) string {
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}
