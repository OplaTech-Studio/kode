package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/config"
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
	// CheckKey asks the provider at baseURL once whether it accepts key; nil
	// skips the check.
	CheckKey func(ctx context.Context, baseURL string, key config.Secret) KeyCheck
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

type onboardingPreset struct {
	Label         string
	ShortName     string
	Description   string
	BaseURL       string
	DefaultModel  string
	FastModel     string
	ContextWindow int
	CacheMode     string
	APIKeyEnv     string
}

var onboardingPresets = []onboardingPreset{
	{
		Label:         "OpenAI",
		ShortName:     "OpenAI",
		Description:   "api.openai.com/v1 · gpt-4.1",
		BaseURL:       "https://api.openai.com/v1",
		DefaultModel:  "gpt-4.1",
		FastModel:     "gpt-4.1-mini",
		ContextWindow: 128000,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	},
	{
		Label:         "OpenRouter",
		ShortName:     "OpenRouter",
		Description:   "openrouter.ai/api/v1 · Claude / GPT / Gemini",
		BaseURL:       "https://openrouter.ai/api/v1",
		DefaultModel:  "anthropic/claude-sonnet-4",
		FastModel:     "anthropic/claude-3.5-haiku",
		ContextWindow: 200000,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	},
	{
		Label:         "DeepSeek",
		ShortName:     "DeepSeek",
		Description:   "api.deepseek.com/v1 · deepseek-chat",
		BaseURL:       "https://api.deepseek.com/v1",
		DefaultModel:  "deepseek-chat",
		ContextWindow: 64000,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	},
	{
		Label:         "Ollama (local)",
		ShortName:     "Ollama",
		Description:   "localhost:11434/v1 · local model, no API key needed",
		BaseURL:       "http://localhost:11434/v1",
		DefaultModel:  "qwen2.5-coder:14b",
		ContextWindow: 32768,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	},
	{
		Label:         "Custom OpenAI-compatible",
		ShortName:     "Custom",
		Description:   "Enter your own base URL (vLLM, LiteLLM, corporate proxy)",
		ContextWindow: 128000,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	},
}

// ProviderPreset is a known provider /provider offers to add.
type ProviderPreset struct {
	Label       string
	Description string
	// Name is the provider name it is saved under unless the user types another.
	Name      string
	BaseURL   string
	CacheMode string
	// Protocol is what the provider speaks, "" for OpenAI chat completions, and
	// SignIn what it takes in place of a key.
	Protocol, SignIn string
}

// ownProtocolPresets are the providers that speak a protocol of their own.
var ownProtocolPresets = []ProviderPreset{
	{
		Label: "Anthropic", Description: "api.anthropic.com · Claude, with an API key", Name: "anthropic",
		BaseURL: "https://api.anthropic.com", Protocol: config.ProtocolAnthropic,
	},
	{
		Label: "Google Gemini", Description: "generativelanguage.googleapis.com · Gemini, with an API key", Name: "gemini",
		BaseURL: "https://generativelanguage.googleapis.com", Protocol: config.ProtocolGemini,
	},
	{
		Label: "ChatGPT plan", Description: "sign in with ChatGPT · Plus, Pro and other plans, no API key", Name: "chatgpt",
		BaseURL: config.OpenAIBaseURL, Protocol: config.ProtocolResponses, SignIn: config.SignInChatGPT,
	},
}

// ProviderPresets lists the providers /provider offers: the presets of setup
// that have a base URL, with NanoGPT after OpenRouter, and those that speak a
// protocol of their own. Setup keeps its list.
func ProviderPresets() []ProviderPreset {
	var out []ProviderPreset
	for _, p := range onboardingPresets {
		if p.BaseURL == "" {
			continue
		}
		out = append(out, ProviderPreset{
			Label: p.Label, Description: p.Description, Name: strings.ToLower(p.ShortName),
			BaseURL: p.BaseURL, CacheMode: p.CacheMode,
		})
		if p.ShortName == "OpenRouter" {
			out = append(out, ProviderPreset{
				Label: "NanoGPT", Description: "api.nano-gpt.com/api/v1 · many open and closed models", Name: "nanogpt",
				BaseURL: "https://api.nano-gpt.com/api/v1", CacheMode: "none",
			})
		}
	}
	return append(out, ownProtocolPresets...)
}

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
		if prompt != "" {
			_, _ = io.WriteString(e.out, prompt)
		}
		line, err := e.bufIn.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				trimmed := strings.TrimRight(line, "\r\n")
				if trimmed == "" {
					return "", true, nil
				}
				return trimmed, false, nil
			}
			return "", true, err
		}
		return strings.TrimRight(line, "\r\n"), false, nil
	}

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return "", true, err
	}
	defer restore()

	var clusters []string
	cursor := 0
	rows := 0 // terminal rows the last frame took
	redraw := func() {
		cols, _, _ := e.tty.Size()
		if cols <= 0 {
			cols = defaultTermWidth
		}
		lines, caret := onboardingLineFrame(prompt, clusters, cursor, mask, cols)
		var b bytes.Buffer
		if rows > 1 {
			_, _ = fmt.Fprintf(&b, "\x1b[%dA", rows-1)
		}
		b.WriteString("\r\x1b[J")
		b.WriteString(strings.Join(lines, "\r\n"))
		b.WriteString("\r")
		if caret > 0 {
			_, _ = fmt.Fprintf(&b, "\x1b[%dC", caret)
		}
		rows = len(lines)
		writeLive(e.out, b.Bytes(), rows)
	}
	// done leaves the last frame in the conversation and moves below it.
	done := func() { writeLive(e.out, []byte("\r\n"), 0) }

	redraw()
	e.screen.paintNow()

	for {
		if err := ctx.Err(); err != nil {
			done()
			return "", true, err
		}
		ev, readErr := e.readInputEvent()
		if readErr != nil {
			done()
			if errors.Is(readErr, io.EOF) {
				return "", true, nil
			}
			return "", true, readErr
		}

		switch ev.kind {
		case keyCtrlC:
			done()
			return "", true, ErrInputInterrupted
		case keyEscape, keyCtrlD:
			done()
			return "", true, nil
		case keyEnter:
			done()
			return strings.Join(clusters, ""), false, nil
		case keyBackspace:
			if cursor > 0 {
				clusters = append(clusters[:cursor-1], clusters[cursor:]...)
				cursor--
			}
		case keyDelete:
			if cursor < len(clusters) {
				clusters = append(clusters[:cursor], clusters[cursor+1:]...)
			}
		case keyLeft:
			if cursor > 0 {
				cursor--
			}
		case keyRight:
			if cursor < len(clusters) {
				cursor++
			}
		case keyHome:
			cursor = 0
		case keyEnd:
			cursor = len(clusters)
		case keyCtrlU:
			clusters = nil
			cursor = 0
		case keyCtrlW:
			if mask {
				clusters = nil
				cursor = 0
			} else if cursor > 0 {
				cut := cursor
				for cut > 0 && strings.TrimSpace(clusters[cut-1]) == "" {
					cut--
				}
				for cut > 0 && strings.TrimSpace(clusters[cut-1]) != "" {
					cut--
				}
				clusters = append(clusters[:cut], clusters[cursor:]...)
				cursor = cut
			}
		case keyText, keyPaste:
			cleaned := sanitizeSingleLineInput(ev.text)
			if cleaned == "" {
				continue
			}
			added := splitGraphemes(cleaned)
			if len(clusters)+len(added) > maxAskCustomBytes {
				added = added[:max(0, maxAskCustomBytes-len(clusters))]
			}
			if len(added) == 0 {
				continue
			}
			next := make([]string, 0, len(clusters)+len(added))
			next = append(next, clusters[:cursor]...)
			next = append(next, added...)
			next = append(next, clusters[cursor:]...)
			clusters = next
			cursor += len(added)
		}
		redraw()
	}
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

	choices := make([]AskOption, len(onboardingPresets))
	for i, preset := range onboardingPresets {
		choices[i] = AskOption{Label: preset.Label, Description: preset.Description}
	}
	askRes, err := p.AskUser(ctx, AskPrompt{
		Questions: []AskQuestion{{
			Header:   "Provider",
			Question: "Choose an OpenAI-compatible provider, or type its base URL:",
			Options:  choices,
		}},
	})
	if err != nil {
		return cancelled(err)
	}
	if askRes.Cancelled || len(askRes.Answers) == 0 {
		return cancelled(nil)
	}

	preset := onboardingPresets[len(onboardingPresets)-1] // Custom
	ans := askRes.Answers[0]
	existingProv := current.Providers["default"]
	baseURL := ""
	defaultURL := strings.TrimSpace(existingProv.BaseURL)
	if custom := strings.TrimSpace(ans.Custom); custom != "" {
		if valErr := validateOnboardingURL(custom); valErr != nil {
			p.setupLine(p.styles.DiffDel, valErr.Error())
			defaultURL = custom
		} else {
			baseURL = custom
		}
	} else if len(ans.Selected) > 0 {
		for _, candidate := range onboardingPresets {
			if candidate.Label == ans.Selected[0] {
				preset = candidate
				baseURL = candidate.BaseURL
				break
			}
		}
	}

	for baseURL == "" {
		val, done, readErr := p.readWithDefault(ctx, "Base URL", defaultURL)
		if !done {
			return cancelled(readErr)
		}
		if valErr := validateOnboardingURL(val); valErr != nil {
			p.setupLine(p.styles.DiffDel, valErr.Error())
			continue
		}
		baseURL = val
	}

	defaultModel := preset.DefaultModel
	if config.SameBaseURL(existingProv.BaseURL, baseURL) && strings.TrimSpace(current.Models.Main.Model) != "" {
		defaultModel = strings.TrimSpace(current.Models.Main.Model)
	}
	var model string
	for model == "" {
		val, done, readErr := p.readWithDefault(ctx, "Main model", defaultModel)
		if !done {
			return cancelled(readErr)
		}
		if val == "" {
			p.setupLine(p.styles.DiffDel, "model name is required")
			continue
		}
		model = val
	}

	ctxWindow := p.setupContextWindow(current, preset, model, home)

	fastModel := ""
	if preset.FastModel != "" && model == preset.DefaultModel {
		fastModel = preset.FastModel
	}

	apiKeyEnv := preset.APIKeyEnv
	if apiKeyEnv == "" {
		apiKeyEnv = "KODE_API_KEY"
	}

	apiKey, done, readErr := p.askSetupKey(ctx, existingProv, baseURL, apiKeyEnv, home, opts.CheckKey)
	if !done {
		return cancelled(readErr)
	}

	remoteIn, remoteOK, remoteErr := p.runOnboardingRemote(ctx, current.Remote, home, opts.CheckRemote)
	if !remoteOK {
		return cancelled(remoteErr)
	}

	return OnboardingResult{
		Input: config.OnboardingInput{
			BaseURL:       baseURL,
			Model:         model,
			FastModel:     fastModel,
			ContextWindow: ctxWindow,
			CacheMode:     preset.CacheMode,
			APIKeyEnv:     apiKeyEnv,
			APIKey:        apiKey,
			Remote:        remoteIn,
		},
		ProviderLabel: preset.ShortName,
	}, nil
}

func (p *Prompter) setupContextWindow(current config.Config, preset onboardingPreset, model, home string) int {
	ctxWindow := preset.ContextWindow
	switch choice, inChoices := current.Models.FindChoice(model); {
	case model == current.Models.Main.Model && current.Models.Main.ContextWindow > 0:
		return current.Models.Main.ContextWindow
	case model == preset.DefaultModel:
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

// askSetupKey asks for the key of the provider at baseURL. The key is empty when
// the current one stays or none is needed, and done is false when the user
// cancelled.
func (p *Prompter) askSetupKey(
	ctx context.Context,
	current config.ProviderConfig,
	baseURL, keyEnv, home string,
	check func(context.Context, string, config.Secret) KeyCheck,
) (key config.Secret, done bool, err error) {
	// Vertex AI takes no key, only a credentials file that config.yaml names.
	keepsFile := current.Protocol == config.ProtocolVertex && config.SameBaseURL(current.BaseURL, baseURL)
	if config.IsLoopbackURL(baseURL) || keepsFile {
		return config.Secret{}, true, nil
	}
	host := TermSafe(urlHost(baseURL))
	// The current key belongs to the current host: sent to another one it
	// would hand that host a credential it never issued.
	canKeep := !current.APIKey.IsEmpty() &&
		(current.APIKeyEnv == "" || current.APIKeyEnv == keyEnv) &&
		config.SameOrigin(current.BaseURL, baseURL)
	key, _, done, err = p.readSetupSecret(ctx, setupSecretOpts{
		label:       "API key for " + host,
		baseURL:     baseURL,
		keyEnv:      keyEnv,
		home:        home,
		canKeep:     canKeep,
		keepHint:    "enter to keep the current key",
		requiredMsg: "API key is required (or press esc to cancel)",
		check:       check,
	})
	return key, done, err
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
