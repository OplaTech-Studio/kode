package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/signin"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// applySessionOverrides applies the command-line flags that change the
// loaded config for this session only: --model, --permission-mode, --allow.
func applySessionOverrides(cfg *config.Config, opts cliOptions) error {
	if strings.TrimSpace(opts.ModelOverride) != "" {
		cfg.Models.Override("main", &cfg.Models.Main, opts.ModelOverride)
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
// models the session uses (a /model pick, --model) stay as they are.
func (a *app) reloadProviders(opts cliOptions) (config.Config, error) {
	live := a.LLMRouter.ModelsSnapshot()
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
	res, err := prompter.RunOnboarding(ctx, a.Config, ui.OnboardingOptions{
		HomeLabel: home,
		CheckKey:  opts.checkKey,
		ListModels: func(ctx context.Context, p config.ProviderConfig) ([]llm.ModelInfo, error) {
			return opts.providerModels(ctx, p, a.chatGPT)
		},
		SignIn: func(ctx context.Context) error {
			ctx, stop := withInterruptCancel(ctx, opts.InterruptCh)
			defer stop()
			return a.chatGPT.SignIn(ctx, a.openSignIn)
		},
		CheckRemote: opts.checkRemote,
	})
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
	notes = append(notes, shadowedChoices(a.Config, res.Input, opts, home)...)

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
			detail += " · memory-zone: " + ui.TermSafe(serverHost(res.Input.Remote.URL))
		} else {
			detail += " · memory-zone: off"
		}
	}
	return fmt.Sprintf("saved %s (%s)", files, detail), notes, true, nil
}

// shadowedChoices names what the reloaded session uses instead of what the
// user just saved: environment variables, ~/.kode/.env and --model are read
// after config.yaml.
func shadowedChoices(cfg config.Config, in config.OnboardingInput, opts cliOptions, home string) []string {
	var notes []string
	if got := cfg.Providers["default"].BaseURL; !config.SameBaseURL(got, in.BaseURL) {
		notes = append(notes, fmt.Sprintf("KODE_BASE_URL (environment or %s/.env) overrides the saved base URL; this session uses %s", home, got))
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
			notes = append(notes, fmt.Sprintf("KODE_REMOTE_URL (environment or %s/.env) overrides the saved remote.url; this session uses %s", home, cfg.Remote.URL))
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
	rt := o.KeyCheckTransport
	if rt == nil {
		rt = httpclient.DefaultTransport(p.Timeout.Std())
	}
	return newProviderClient(p, httpclient.New(httpclient.WithTransport(rt)), chatGPT).ListModels(ctx)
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
		return ui.KeyCheck{}
	}
	if refused, ok := errors.AsType[stream.GetStatusError](err); ok {
		switch status := refused.Status; {
		case status == http.StatusUnauthorized, status == http.StatusForbidden,
			status == http.StatusBadRequest && p.Protocol == config.ProtocolGemini: // what Google says to a wrong key
			return ui.KeyCheck{Rejected: true, Detail: fmt.Sprintf("HTTP %d", status)}
		}
	}
	return ui.KeyCheck{Detail: err.Error()}
}

const remoteCheckTimeout = 5 * time.Second

// checkRemote probes a memory-zone server once with GET {baseURL}/health.
func (o cliOptions) checkRemote(ctx context.Context, baseURL string, key config.Secret) ui.KeyCheck {
	if err := config.CheckBaseURL(baseURL); err != nil {
		return ui.KeyCheck{Detail: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, remoteCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(strings.TrimSpace(baseURL), "/")+"/health", nil)
	if err != nil {
		return ui.KeyCheck{Detail: err.Error()}
	}
	if !key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+key.Value())
	}
	req.Header.Set("Accept", "application/json")
	rt := o.KeyCheckTransport
	if rt == nil {
		rt = httpclient.DefaultTransport(remoteCheckTimeout)
	}
	resp, err := httpclient.New(httpclient.WithTransport(rt)).Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return ui.KeyCheck{Detail: err.Error()}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return ui.KeyCheck{Rejected: true, Detail: fmt.Sprintf("HTTP %d", code)}
	case code >= 200 && code < 300:
		return ui.KeyCheck{}
	default:
		return ui.KeyCheck{Detail: fmt.Sprintf("GET /health answered HTTP %d", code)}
	}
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
		In:       stdin,
		Out:      stdout,
		Styles:   styles,
		Terminal: tty,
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
		renderer.Info("setup cancelled (no files changed)")
		return nil
	}
	showSetup(renderer, summary, notes)
	return nil
}

func showSetup(renderer *ui.Renderer, summary string, notes []string) {
	renderer.Info("✓ " + summary)
	for _, n := range notes {
		renderer.Info(n)
	}
}
