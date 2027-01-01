package ui

import (
	"context"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// OnboardingResult captures the provider, model, and API key gathered by the
// interactive onboarding wizard.
type OnboardingResult struct {
	Input         config.OnboardingInput
	ProviderLabel string
	// Warnings are what will not work as it was set up, and what helps.
	Warnings  []string
	Cancelled bool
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
	// SignIn signs the user in with ChatGPT; nil leaves that provider out. It may
	// print into the conversation.
	SignIn func(ctx context.Context) error
	// CheckRemote probes an optional Memory Zone server at baseURL once with
	// key; nil skips the check.
	CheckRemote func(ctx context.Context, baseURL string, key config.Secret) KeyCheck
}

// KeyCheck is what the provider said about an API key.
type KeyCheck struct {
	// Rejected is set when the provider refused the key (401 or 403).
	Rejected bool
	// Unreachable is set when nothing answered at the address.
	Unreachable bool
	// Stopped is set when the user did not wait for the answer.
	Stopped bool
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
	return e.readOnboardingLine(ctx, func() string { return prompt }, true)
}

// minOnboardingInputCols is the narrowest input field kept on the prompt's
// row; with less room the field gets a row of its own.
const minOnboardingInputCols = 12

func (e *Editor) readOnboardingLine(ctx context.Context, prompt func() string, mask bool) (string, bool, error) {
	e.lockInput()
	defer e.unlockInput()

	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	e.src.ctx = ctx

	if !e.tty.IsTerminal() {
		return e.readOnboardingLineNotTTY(prompt())
	}

	restore, err := e.enterDialogLocked(ctx)
	if err != nil {
		return "", true, err
	}
	defer restore()

	line := onboardingLine{editor: e, ctx: ctx, prompt: prompt, mask: mask}
	line.frame, _ = e.questionFrame()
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

// onboardingLine is the line of one onboarding prompt as it is typed: the text
// so far and the frame that it is drawn in.
type onboardingLine struct {
	editor *Editor
	ctx    context.Context
	prompt func() string // for the width that the terminal has now
	mask   bool
	text   textField
	frame  *inlineFrame
}

// read draws the line and takes keys until one ends the prompt.
func (l *onboardingLine) read() (string, bool, error) {
	if l.editor.setup != nil {
		// What was typed while a key was checked is for another question. Once this one is
		// on the screen, every key is for it.
		_ = l.editor.discardTypeaheadLocked()
	}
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
			return l.text.String(), false, nil
		}
		if l.edit(ev) {
			l.redraw()
		}
	}
}

// redraw draws the line as it is now, with the page of the setup above it and the keys
// below, if it is a question of the setup.
func (l *onboardingLine) redraw() {
	e := l.editor
	e.typed.Store(!l.text.empty())
	cols := e.cols()
	lines, caret := onboardingLineFrame(l.prompt(), l.text.clusters, l.text.cursor, l.mask, cols)
	below := 0
	if e.setup != nil {
		keys, enter := []string{""}, "enter to go on"
		if e.setup.enter != "" && l.text.empty() {
			enter = e.setup.enter
		}
		for _, row := range wrapParts(enter+" · "+e.setup.leave, max(8, cols-5)) {
			keys = append(keys, "    "+e.styles.Dim(row))
		}
		_, rows, _ := e.tty.Size()
		below = len(keys)
		lines = e.withPage(append(lines, keys...), cols, rows)
	}
	l.frame.drawAt(lines, cols, len(lines)-1-below, caret)
}

// finish leaves the last frame in the conversation and moves below it. The page of the
// setup takes the question away: what it says of the answer comes next.
func (l *onboardingLine) finish() {
	l.editor.typed.Store(false)
	if l.editor.setup != nil {
		l.editor.setup.draw()
		return
	}
	writeLive(l.editor.out, []byte("\r\n"), 0)
}

// edit applies a key that moves the caret or changes the text, and reports
// whether the frame is to be drawn again: text with nothing to add leaves it
// as it was.
func (l *onboardingLine) edit(ev inputEvent) (redraw bool) {
	switch {
	case ev.kind == keyText, ev.kind == keyPaste:
		text := sanitizeSingleLineInput(ev.text)
		l.text.insert(text)
		return text != "" || ev.text == "" // the latter comes when the terminal got another size
	case ev.kind == keyCtrlU, ev.kind == keyCtrlW && l.mask:
		l.text.set("") // of a secret no part stays behind
	default:
		l.text.edit(ev)
	}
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

// escAside ends the label of a question that has no row for its keys.
const escAside = " (" + escCancels + ")"

// readWithDefault prompts for label, showing def in brackets, and returns
// the trimmed answer or def for an empty one. done is false when the user
// cancelled; err is then the reason, if any.
func (p *Prompter) readWithDefault(ctx context.Context, label, def string) (val string, done bool, err error) {
	prompt := "  " + p.styles.Bold(label) + ": "
	if def != "" {
		prompt = "  " + p.styles.Bold(label) + " " + p.styles.Dim("["+shownAddress(def)+"]") + ": "
	}
	val, cancelled, err := p.editor.readOnboardingLine(ctx, func() string { return prompt }, false)
	if err != nil || cancelled {
		return "", false, err
	}
	if val = strings.TrimSpace(val); val == "" {
		val = def
	}
	return val, true, nil
}

// shownAddress is s for the screen: without the user and the password where it is an address
// that has them.
func shownAddress(s string) string {
	if strings.Contains(s, "://") {
		s = httpclient.RedactURL(s)
	}
	return TermSafe(s)
}

// validateOnboardingURL applies the rule config.Validate enforces for
// providers.*.base_url, so the wizard never saves a URL kode will refuse.
func validateOnboardingURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("base URL is required")
	}
	return config.CheckBaseURL(raw)
}

// URLHost is the host (and port) of a base URL, without any user info.
func URLHost(raw string) string {
	if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}
