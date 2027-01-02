package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/desktop"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// applySessionOverrides applies the command-line flags that change the
// loaded config for this session only: --model, --permission-mode, --allow.
func applySessionOverrides(cfg *config.Config, opts cliOptions) error {
	if desktop.Here() == nil { // nothing to find on this operating system
		cfg.Tools.Deferred = slices.DeleteFunc(cfg.Tools.Deferred, func(p string) bool { return p == config.PackDesktop })
	}
	if strings.TrimSpace(opts.ModelOverride) != "" {
		was := cfg.Models.Main
		cfg.Models.Override("main", &cfg.Models.Main, opts.ModelOverride)
		if !was.Same(cfg.Models.Main) && !cfg.Models.Offers(was) { // so that /model has a way back
			was.Fallbacks = nil // they stay with the main model, and no other may have any
			cfg.Models.Choices = append(slices.Clone(cfg.Models.Choices), was)
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("validate model override: %w", err)
		}
	}
	if opts.EffortOverride != "" {
		cfg.Models.Main.ReasoningEffort = opts.EffortOverride
	}
	if opts.Background != nil {
		// A terminal that attaches gets the whole screen drawn, which the classic
		// renderer cannot do, and nobody may be there to take a suggestion.
		cfg.UI.TUI, cfg.UI.PromptSuggestions = config.TUIFullscreen, config.SuggestionsOff
	}
	if opts.PermissionMode != "" {
		cfg.Permissions.DefaultMode = opts.PermissionMode
	}
	cfg.Permissions.AllowCommands = append(slices.Clone(cfg.Permissions.AllowCommands), opts.Allow...)
	return nil
}

// reloadConfig reloads ~/.kode/config.yaml, project .kode.yaml, and ~/.kode/.env
// in-process after onboarding or /setup, reconfiguring the live LLMRouter without
// restarting the CLI or losing session usage totals.
func (a *app) reloadConfig(opts cliOptions) error {
	return a.reload(opts, nil)
}

// reloadProviders is reloadConfig after /provider changed a provider: every
// provider client is rebuilt from the saved file, while the main and fast
// models the session uses (a /model pick, --model) stay as they are. A backup that
// answers meanwhile goes: its time was over as soon as the user repaired something.
func (a *app) reloadProviders(opts cliOptions) (config.Config, error) {
	live := a.LLMRouter.ModelsSnapshot()
	live.Main = a.LLMRouter.Chosen()
	if err := a.reload(opts, &live); err != nil {
		return config.Config{}, err
	}
	return a.Config, nil
}

// reload is reloadConfig that, given live models, keeps their main and fast
// roles while their providers still exist.
func (a *app) reload(opts cliOptions, live *config.ModelsConfig) error {
	cfg, err := config.Load(
		config.WithGlobalConfigPath(filepath.Join(a.Workspace.HomeDir, "config.yaml")),
		config.WithProjectConfigPath(filepath.Join(a.Workspace.WorktreeRoot, ".kode.yaml")),
		config.WithDotEnvPath(filepath.Join(a.Workspace.HomeDir, ".env")),
	)
	if err != nil {
		return err
	}
	if err := applySessionOverrides(&cfg, opts); err != nil {
		return err
	}

	models := cfg.Models
	if live != nil {
		for _, role := range []struct {
			spec config.ModelSpec
			dst  *config.ModelSpec
		}{{live.Main, &models.Main}, {live.Strong, &models.Strong}, {live.Fast, &models.Fast}} {
			name := role.spec.Provider
			if name == "" {
				name = config.DefaultProvider
			}
			if _, ok := cfg.Providers[name]; ok {
				*role.dst = role.spec
			}
		}
	}
	httpClients, llmClients := buildProviderClients(cfg, a.chatGPT)
	if err := a.LLMRouter.Reconfigure(llmClients, models); err != nil {
		return err
	}
	prevRemote := a.Config.Remote
	a.Config = cfg
	a.HTTPClients = httpClients
	a.reconfigureRemote(prevRemote)
	return nil
}

// runInteractiveOnboarding runs the inline setup wizard, atomically persists
// ~/.kode/config.yaml and ~/.kode/.env, and hot-reloads the live router.
// notes are one-line warnings to show the user after the summary.
func (a *app) runInteractiveOnboarding(
	ctx context.Context,
	prompter *ui.Prompter,
	opts cliOptions,
) (summary string, notes []string, completed bool, err error) {
	home := ui.TermSafe(ui.ShortenPath(a.Workspace.HomeDir, a.Workspace.UserHomeDir, 0))
	first := config.NeedsOnboarding(a.Workspace.HomeDir, a.Config)
	// Whoever does not want to wait for an answer presses esc or Ctrl+C, and is asked again.
	stoppable := func(parent context.Context, work func(context.Context)) (stopped bool) {
		drainSignals(opts.InterruptCh) // pressed before there was something to stop
		ctx, stop := withInterruptCancel(parent, opts.InterruptCh)
		defer stop()
		work(ctx)
		return ctx.Err() != nil && parent.Err() == nil
	}
	res, err := prompter.RunOnboarding(ctx, a.Config, ui.OnboardingOptions{
		HomeLabel: home,
		CheckKey: func(ctx context.Context, p config.ProviderConfig) (res ui.KeyCheck) {
			if stoppable(ctx, func(ctx context.Context) { res = opts.checkKey(ctx, p) }) {
				return ui.KeyCheck{Stopped: true}
			}
			return res
		},
		ListModels: func(ctx context.Context, p config.ProviderConfig) (models []llm.ModelInfo, err error) {
			stoppable(ctx, func(ctx context.Context) { models, err = opts.providerModels(ctx, p, a.chatGPT) })
			return models, err
		},
		SignIn: func(ctx context.Context) (err error) {
			if stoppable(ctx, func(ctx context.Context) { err = a.chatGPT.SignIn(ctx, a.openSignIn) }) {
				return context.Canceled
			}
			return err
		},
		CheckRemote: func(ctx context.Context, baseURL string, key config.Secret) (res ui.KeyCheck) {
			if stoppable(ctx, func(ctx context.Context) { res = opts.checkRemote(ctx, baseURL, key) }) {
				return ui.KeyCheck{Stopped: true}
			}
			return res
		},
	})
	drainSignals(opts.InterruptCh)
	defer a.dropUnusedSignIn(ctx)
	if errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	if res.Cancelled {
		return "", nil, false, nil
	}
	notes, err = config.SaveOnboarding(a.Workspace.HomeDir, res.Input)
	if err != nil {
		return "", nil, false, err
	}
	if err := a.reloadConfig(opts); err != nil {
		return "", nil, false, err
	}
	notes = slices.Concat(res.Warnings, notes, shadowedChoices(a.Config, res.Input, opts, home))

	label := res.ProviderLabel
	if label == "" {
		label = "default"
	}
	files := home + "/config.yaml"
	wroteEnv := !res.Input.APIKey.IsEmpty() || (res.Input.Remote != nil && res.Input.Remote.SetKey && !res.Input.Remote.APIKey.IsEmpty())
	if wroteEnv {
		files += " and " + home + "/.env"
	}
	detail := fmt.Sprintf("%s · %s", label, ui.TermSafe(res.Input.Model))
	if res.Input.Remote != nil {
		if res.Input.Remote.Mode == "sync" {
			detail += " · Memory Zone: " + ui.TermSafe(serverHost(res.Input.Remote.URL))
		} else {
			detail += " · Memory Zone: off"
		}
	}
	summary = fmt.Sprintf("saved %s: %s", files, detail)
	if first && slash.HasForeignHome(a.Workspace.UserHomeDir) {
		summary += "\n  /import takes over your skills and MCP servers from Claude Code"
	}
	return summary, notes, true, nil
}

// shadowedChoices names what the reloaded session uses instead of what the
// user just saved: environment variables, ~/.kode/.env and --model are read
// after config.yaml.
func shadowedChoices(cfg config.Config, in config.OnboardingInput, opts cliOptions, home string) []string {
	var notes []string
	if got := cfg.Providers["default"].BaseURL; !config.SameBaseURL(got, in.BaseURL) {
		notes = append(notes, fmt.Sprintf("KODE_BASE_URL (environment or %s/.env) overrides the saved base URL; this session uses %s", home, httpclient.RedactURL(got)))
	}
	if got := cfg.Models.Main.Model; got != in.Model {
		src := "KODE_MAIN_MODEL or the project .kode.yaml"
		if strings.TrimSpace(opts.ModelOverride) != "" {
			src = "--model"
		}
		notes = append(notes, fmt.Sprintf("%s overrides the saved model; this session uses %s", src, got))
	}
	if !in.APIKey.IsEmpty() && cfg.Providers["default"].APIKey.Value() != in.APIKey.Value() {
		notes = append(notes, fmt.Sprintf("%s is set in the environment and overrides the key saved in %s/.env", in.APIKeyEnv, home))
	}
	if in.Remote != nil {
		if cfg.Remote.Mode != in.Remote.Mode {
			notes = append(notes, fmt.Sprintf("KODE_REMOTE_MODE (environment or %s/.env) overrides the saved remote.mode; this session uses %s", home, cfg.Remote.Mode))
		}
		if in.Remote.Mode == "sync" && !config.SameBaseURL(cfg.Remote.URL, in.Remote.URL) {
			notes = append(notes, fmt.Sprintf("KODE_REMOTE_URL (environment or %s/.env) overrides the saved remote.url; this session uses %s", home, httpclient.RedactURL(cfg.Remote.URL)))
		}
		if in.Remote.Mode == "sync" && in.Remote.SetKey && !in.Remote.APIKey.IsEmpty() && cfg.Remote.APIKey.Value() != in.Remote.APIKey.Value() {
			envName := in.Remote.APIKeyEnv
			if envName == "" {
				envName = config.DefaultRemoteAPIKeyEnv
			}
			notes = append(notes, fmt.Sprintf("%s is set in the environment and overrides the key saved in %s/.env", envName, home))
		}
	}
	return notes
}

// providerModels asks a provider that is not in use yet for its models.
func (o cliOptions) providerModels(ctx context.Context, p config.ProviderConfig, chatGPT *signin.ChatGPT) ([]llm.ModelInfo, error) {
	models, err := o.keyCheckClient(p, chatGPT).ListModels(ctx)
	return llm.Fit(models), err
}

func (o cliOptions) keyCheckClient(p config.ProviderConfig, chatGPT *signin.ChatGPT) providerClient {
	rt := o.KeyCheckTransport
	if rt == nil {
		rt = httpclient.DefaultTransport(p.Timeout.Std())
	}
	return newProviderClient(p, httpclient.New(httpclient.WithTransport(rt)), chatGPT)
}

// dropUnusedSignIn ends a sign-in with ChatGPT that no provider in the config
// uses, as after a setup that was cancelled or left it for a key.
func (a *app) dropUnusedSignIn(ctx context.Context) {
	for _, p := range a.Config.Providers {
		if p.SignIn != "" {
			return
		}
	}
	if a.chatGPT.SignedIn() {
		_ = a.chatGPT.SignOut(ctx)
	}
}

// checkKey asks the provider for its models once, to see whether it accepts the
// key. The key is sent only where config.Validate lets kode send it (https, or
// http to this machine), and redirects are not followed.
func (o cliOptions) checkKey(ctx context.Context, p config.ProviderConfig) ui.KeyCheck {
	_, err := o.providerModels(ctx, p, nil)
	if err == nil {
		return o.checkKeyAtWork(ctx, p)
	}
	if refused, ok := errors.AsType[stream.GetStatusError](err); ok {
		switch status := refused.Status; {
		case status == http.StatusUnauthorized, status == http.StatusForbidden,
			status == http.StatusBadRequest && p.Protocol == config.ProtocolGemini: // what Google says to a wrong key
			return ui.KeyCheck{Rejected: true, Detail: fmt.Sprintf("HTTP %d", status)}
		}
	}
	_, noConnection := errors.AsType[*net.OpError](err)
	return ui.KeyCheck{Detail: err.Error(), Unreachable: noConnection}
}

// checkKeyAtWork is for a provider that shows its models to everybody, so that the list
// tells nothing about the key. Such a one looks at the key of a message before it looks at
// the message, and an empty one costs nothing.
func (o cliOptions) checkKeyAtWork(ctx context.Context, p config.ProviderConfig) ui.KeyCheck {
	if p.APIKey.IsEmpty() || cmp.Or(p.Protocol, config.ProtocolOpenAI) != config.ProtocolOpenAI {
		return ui.KeyCheck{}
	}
	ctx, cancel := context.WithTimeout(ctx, remoteCheckTimeout)
	defer cancel()
	anyone := p
	anyone.APIKey = config.Secret{}
	if _, err := o.providerModels(ctx, anyone, nil); err != nil {
		return ui.KeyCheck{}
	}
	_, err := o.keyCheckClient(p, nil).StreamChat(ctx, llm.ChatRequest{}, func(llm.StreamEvent) error { return nil })
	if refused, ok := errors.AsType[*llm.APIError](err); ok && (refused.StatusCode == http.StatusUnauthorized || refused.StatusCode == http.StatusForbidden) {
		return ui.KeyCheck{Rejected: true, Detail: fmt.Sprintf("HTTP %d", refused.StatusCode)}
	}
	return ui.KeyCheck{}
}

func checkingKey(baseURL string) string {
	return "checking the key with " + ui.URLHost(baseURL) + "…"
}

const remoteCheckTimeout = 5 * time.Second

// checkRemote asks a memory-zone server once for its projects, which it answers
// only to a key that it knows.
func (o cliOptions) checkRemote(ctx context.Context, baseURL string, key config.Secret) ui.KeyCheck {
	if err := config.CheckBaseURL(baseURL); err != nil {
		return ui.KeyCheck{Detail: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, remoteCheckTimeout)
	defer cancel()
	rt := o.KeyCheckTransport
	if rt == nil {
		rt = httpclient.DefaultTransport(remoteCheckTimeout)
	}
	err := remotesync.NewClient(remotesync.ClientOptions{
		BaseURL: baseURL, APIKey: key, HTTPClient: httpclient.New(httpclient.WithTransport(rt)),
	}).DoJSON(ctx, http.MethodGet, "/projects", nil, nil)
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		code := status.StatusCode
		return ui.KeyCheck{
			Rejected: code == http.StatusUnauthorized || code == http.StatusForbidden,
			Detail:   fmt.Sprintf("HTTP %d", code),
		}
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	if err != nil {
		return ui.KeyCheck{Detail: err.Error()}
	}
	return ui.KeyCheck{}
}

func runInitCommand(
	ctx context.Context,
	instance *app,
	renderer *ui.Renderer,
	styles ui.Styles,
	stdin io.Reader,
	stdout io.Writer,
	opts cliOptions,
) error {
	tty := opts.Terminal
	if tty == nil {
		tty = ui.NewOSTerminal(stdin, stdout)
	}
	if !tty.IsTerminal() {
		return errors.New("kode init requires an interactive terminal")
	}

	editor := ui.NewEditor(ui.EditorOptions{
		In:          stdin,
		Out:         stdout,
		Styles:      styles,
		Terminal:    tty,
		OnInterrupt: opts.Interrupt,
	})
	defer func() {
		if p := recover(); p != nil {
			editor.RestoreTerminal()
			panic(p)
		}
	}()

	prompter := ui.NewPrompter(ui.PrompterOptions{
		Editor: editor,
		Out:    stdout,
		Styles: styles,
	})
	instance.activity = ui.NewActivity(renderer, false, nil) // shows the address of a sign-in
	summary, notes, completed, err := instance.runInteractiveOnboarding(ctx, prompter, opts)
	if err != nil {
		return err
	}
	if !completed {
		renderer.Info(setupCancelled)
		return nil
	}
	showSetup(renderer, summary, notes)
	return nil
}

func showSetup(renderer *ui.Renderer, summary string, notes []string) {
	renderer.Info("✓ " + summary)
	for _, n := range notes {
		renderer.Warn(n)
	}
}
