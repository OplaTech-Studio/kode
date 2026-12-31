package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// addProviderLabel is the last row of the /provider picker.
const addProviderLabel = "+ Add provider…"

// baseURLOther starts what /provider asks and says about a provider's base
// URL, which it names.
const baseURLOther = "base URL of "

// providerKeys are the keys a provider row answers to in the picker.
var providerKeys = []ui.PickKey{{Key: 'e', Label: "edit URL"}, {Key: 'k', Label: "replace key"}, {Key: 'd', Label: "delete"}}

func (r *Router) handleProvider(ctx context.Context, args string) (string, error) {
	if strings.TrimSpace(args) != "" {
		return "", errors.New("usage: /provider")
	}
	if r.opts.Models == nil {
		return "", errors.New("model router is not initialized")
	}
	if !r.canAsk() {
		return r.providerStatus(), nil
	}
	return r.pickProvider(ctx)
}

// providerNames lists the configured providers by name.
func (r *Router) providerNames() []string {
	return slices.Sorted(maps.Keys(r.opts.Config.Providers))
}

// currentProvider is the provider of the main model in use.
func (r *Router) currentProvider() string {
	return defaultProviderName(r.opts.Models.ModelsSnapshot().Main.Provider)
}

// providerNote is a provider row's note: host, what uses it (in this session
// or in the saved config) and where its key comes from. The key itself is
// never shown.
func (r *Router) providerNote(name string) string {
	p := r.opts.Config.Providers[name]
	return ui.TermSafe(ui.URLHost(p.BaseURL)) + " · " + cmp.Or(r.providerUsage(name), "unused") + " · " + r.keyStatus(p)
}

// providerUsage tells what uses a provider, in this session or in the saved config, and is
// "" when nothing does.
func (r *Router) providerUsage(name string) string {
	roles, choices := config.ProviderUsers(r.opts.Models.ModelsSnapshot(), name)
	savedRoles, savedChoices := config.ProviderUsers(r.opts.Config.Models, name)
	all := append(roles, savedRoles...)
	roles = slices.DeleteFunc([]string{"main", "strong", "fast", "compact", "embedding"}, func(r string) bool { return !slices.Contains(all, r) })
	for _, c := range savedChoices {
		if !slices.ContainsFunc(choices, func(x string) bool { return strings.EqualFold(x, c) }) {
			choices = append(choices, c)
		}
	}
	usage := strings.Join(roles, ", ")
	if n := len(choices); n > 0 {
		usage = joinUsage(usage, strconv.Itoa(n)+" "+textutil.Plural(n, "choice", "choices"))
	}
	return usage
}

func joinUsage(a, b string) string {
	if a == "" {
		return b
	}
	return a + " + " + b
}

func (r *Router) keyStatus(p config.ProviderConfig) string {
	switch {
	case p.SignIn != "":
		return r.signInStatus()
	case p.Protocol == config.ProtocolVertex && p.APIKey.IsEmpty():
		return "no credentials file"
	case p.Protocol == config.ProtocolVertex:
		return "credentials file"
	case !p.AWS.AccessKeyID.IsEmpty():
		return "AWS access key"
	case p.APIKey.IsEmpty():
		return "no key"
	case p.KeyFromEnv:
		return "key from env " + ui.TermSafe(p.APIKeyEnv)
	}
	return "key set"
}

// providerStatus is /provider where nobody can pick: one line per provider.
func (r *Router) providerStatus() string {
	names := r.providerNames()
	width := 0
	for _, n := range names {
		width = max(width, len(ui.TermSafe(n)))
	}
	cur := r.currentProvider()
	var b strings.Builder
	b.WriteString("providers:")
	for _, n := range names {
		line := fmt.Sprintf("\n  %-*s  %s", width, ui.TermSafe(n), r.providerNote(n))
		if n == cur {
			line += " (current)"
		}
		b.WriteString(line)
	}
	b.WriteString("\n/provider in an interactive session adds, edits or removes providers")
	return b.String()
}

// pickProvider lists the providers and a final "+ Add provider…" row. On a
// provider row e edits its base URL, k replaces its key and d deletes it;
// Enter offers the same actions and adding a model from it.
func (r *Router) pickProvider(ctx context.Context) (string, error) {
	names := r.providerNames()
	cur := r.currentProvider()
	items := make([]ui.PickItem, 0, len(names)+1)
	for _, n := range names {
		keys := providerKeys
		if !r.opts.Config.Providers[n].TakesKey() {
			keys = providerKeys[2:]
		}
		items = append(items, ui.PickItem{Label: n, Note: r.providerNote(n), Current: n == cur, Keys: keys})
	}
	items = append(items, ui.PickItem{Label: addProviderLabel})
	idx, key, ok, err := r.pickKey(ctx, "Providers", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if idx == len(names) {
		return r.addProvider(ctx)
	}
	name := names[idx]
	if key == 0 {
		return r.pickProviderAction(ctx, name)
	}
	switch key {
	case 'e':
		return r.editProviderURL(ctx, name)
	case 'k':
		return r.replaceProviderKey(ctx, name)
	default:
		return r.deleteProvider(ctx, name)
	}
}

type providerAction struct {
	ui.PickItem
	run func(ctx context.Context, name string) (string, error)
}

// pickProviderAction asks what to do with a provider.
func (r *Router) pickProviderAction(ctx context.Context, name string) (string, error) {
	p := r.opts.Config.Providers[name]
	actions := []providerAction{{ui.PickItem{Label: "Add a model from " + name}, func(ctx context.Context, name string) (string, error) {
		return r.addModel(ctx, name, "", "")
	}}}
	switch {
	case p.SignIn != "":
		actions = append(actions,
			providerAction{ui.PickItem{Label: "Sign in with ChatGPT", Note: r.signInStatus()}, func(ctx context.Context, _ string) (string, error) { return r.signIn(ctx) }},
			providerAction{ui.PickItem{Label: "Sign out", Note: "also to use another account"}, func(ctx context.Context, _ string) (string, error) { return r.signOut(ctx) }})
	case p.TakesKey():
		actions = append(actions,
			providerAction{ui.PickItem{Label: "Edit base URL", Note: ui.URLHost(p.BaseURL)}, r.editProviderURL},
			providerAction{ui.PickItem{Label: "Replace API key", Note: r.keyStatus(p)}, r.replaceProviderKey})
	}
	actions = append(actions, providerAction{ui.PickItem{Label: "Delete"}, r.deleteProvider})
	items := make([]ui.PickItem, len(actions))
	for i, a := range actions {
		items[i] = a.PickItem
	}
	idx, ok, err := r.pick(ctx, "Provider "+name, items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	return actions[idx].run(ctx, name)
}

// userConfigReady is nil when ~/.kode/config.yaml exists, which every
// provider change edits; setup creates it.
func (r *Router) userConfigReady() error {
	home := r.opts.Workspace.HomeDir
	if home == "" {
		return errors.New("this session has no kode home directory to save providers in")
	}
	path := filepath.Join(home, "config.yaml")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s does not exist; /setup creates it", r.shortPath(path))
	} else if err != nil {
		return err
	}
	return nil
}

// addProvider adds a provider from a preset or a typed base URL under a name
// the user can change, with its own key, then offers to add a model from it.
func (r *Router) addProvider(ctx context.Context) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	presets := ui.ProviderPresets()
	items := make([]ui.PickItem, 0, len(presets)+1)
	for _, p := range presets {
		note := p.Description
		for _, n := range r.providerNames() {
			if samePreset(r.opts.Config.Providers[n], p) {
				note = joinNote(note, "configured as "+n)
				break
			}
		}
		items = append(items, ui.PickItem{Label: p.Label, Note: note})
	}
	items = append(items, ui.CustomProviderItem)
	idx, ok, err := r.pick(ctx, "Add a provider", items)
	if err != nil || !ok {
		return pickCancelled, err
	}
	var preset ui.ProviderPreset
	if idx < len(presets) {
		preset = presets[idx]
	} else {
		if preset.BaseURL, ok, err = r.askBaseURL(ctx, "base URL", ""); err != nil || !ok {
			return pickCancelled, err
		}
		preset.Name = nameFromURL(preset.BaseURL)
	}
	name, ok, err := r.askProviderName(ctx, r.uniqueProviderName(preset.Name))
	if err != nil || !ok {
		return pickCancelled, err
	}
	in := config.ProviderInput{BaseURL: preset.BaseURL, Protocol: preset.Protocol, SignIn: preset.SignIn, CacheMode: preset.CacheMode}
	var notes []string
	if in.SignIn != "" {
		note, err := r.signIn(ctx)
		if err != nil || note == pickCancelled {
			return note, err
		}
		notes = []string{note}
	} else if in.APIKey, notes, ok, err = r.askProviderKey(ctx, config.ProviderConfig{Protocol: cmp.Or(in.Protocol, config.ProtocolOpenAI), BaseURL: in.BaseURL}); err != nil || !ok {
		return pickCancelled, err
	}
	keyEnv, err := config.AddProvider(r.opts.Workspace.HomeDir, name, in)
	if err != nil {
		r.signOutOfUnused(ctx)
		return "", err
	}
	safe := ui.TermSafe(name)
	lines := []string{"added provider " + safe + " (" + ui.TermSafe(ui.URLHost(in.BaseURL)) + ")" + r.savedNote(keyEnv)}
	lines = append(lines, notes...)
	reloadNotes, err := r.reloadProviders(name, in.BaseURL, in.APIKey, keyEnv)
	if err != nil {
		return strings.Join(lines, "\n"), err
	}
	lines = append(lines, reloadNotes...)
	if r.opts.Reload == nil {
		return strings.Join(lines, "\n"), nil
	}
	yes, err := r.confirm(ctx, "add a model from "+safe+" now?")
	if err != nil || !yes {
		return strings.Join(lines, "\n"), err
	}
	out, err := r.addModel(ctx, name, "", "")
	return strings.Join(append(lines, out), "\n"), err
}

// editProviderURL changes a provider's base URL. A new scheme, host or port
// needs a new key: the old one was issued for the old host and must not be
// sent anywhere else.
func (r *Router) editProviderURL(ctx context.Context, name string) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	safe := ui.TermSafe(name)
	prov := r.opts.Config.Providers[name]
	old := prov.BaseURL
	baseURL, ok, err := r.askBaseURL(ctx, baseURLOther+safe, old)
	if err != nil || !ok {
		return pickCancelled, err
	}
	if config.SameBaseURL(baseURL, old) {
		return baseURLOther + safe + " unchanged", nil
	}
	in := config.ProviderInput{BaseURL: baseURL}
	prov.BaseURL = baseURL
	var notes []string
	if !config.SameOrigin(old, baseURL) {
		if in.APIKey, notes, ok, err = r.askProviderKey(ctx, prov); err != nil || !ok {
			return pickCancelled, err
		}
		in.SetKey = true
	}
	keyEnv, err := config.UpdateProvider(r.opts.Workspace.HomeDir, name, in)
	if err != nil {
		return "", err
	}
	note := r.savedNote("")
	if in.SetKey {
		note = r.keyNote(keyEnv, in.APIKey)
	}
	lines := append([]string{baseURLOther + safe + " set to " + ui.TermSafe(baseURL) + note}, notes...)
	reloadNotes, err := r.reloadProviders(name, baseURL, in.APIKey, keyEnv)
	return strings.Join(append(lines, reloadNotes...), "\n"), err
}

// replaceProviderKey stores a new key for a provider, checked against it.
func (r *Router) replaceProviderKey(ctx context.Context, name string) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	key, notes, ok, err := r.askProviderKey(ctx, r.opts.Config.Providers[name])
	if err != nil || !ok {
		return pickCancelled, err
	}
	keyEnv, err := config.UpdateProvider(r.opts.Workspace.HomeDir, name, config.ProviderInput{SetKey: true, APIKey: key})
	if err != nil {
		return "", err
	}
	what := "replaced the key of "
	if key.IsEmpty() {
		what = "removed the key of "
	}
	lines := append([]string{what + ui.TermSafe(name) + r.keyNote(keyEnv, key)}, notes...)
	reloadNotes, err := r.reloadProviders(name, "", key, keyEnv)
	return strings.Join(append(lines, reloadNotes...), "\n"), err
}

// deleteProvider removes a provider nothing uses, after a yes, and offers to
// remove its key from .env when no other provider reads it.
func (r *Router) deleteProvider(ctx context.Context, name string) (string, error) {
	if err := r.userConfigReady(); err != nil {
		return "", err
	}
	safe := ui.TermSafe(name)
	if name == config.DefaultProvider {
		return "default is the provider /setup configures; it cannot be removed", nil
	}
	for _, models := range []config.ModelsConfig{r.opts.Models.ModelsSnapshot(), r.opts.Config.Models} {
		if err := config.ProviderInUse(models, name); err != nil {
			return ui.TermSafe(err.Error()), nil
		}
	}
	yes, err := r.confirm(ctx, "delete provider "+safe+"?")
	if err != nil || !yes {
		return pickCancelled, err
	}
	env := r.opts.Config.Providers[name].APIKeyEnv
	shared := ""
	dropKey := false
	if env != "" && slices.Contains(r.opts.Config.DotEnvKeys, env) {
		if shared = config.KeyEnvUser(r.opts.Config, env, name); shared == "" {
			home := r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env"))
			idx, ok, err := r.pick(ctx, "Its key "+ui.TermSafe(env)+" in "+home, []ui.PickItem{{Label: "Remove the key too"}, {Label: "Keep the key"}})
			if err != nil || !ok {
				return pickCancelled, err
			}
			dropKey = idx == 0
		}
	}
	dropped, _, err := config.RemoveProvider(r.opts.Workspace.HomeDir, name, dropKey)
	if err != nil {
		return "", err
	}
	lines := []string{"deleted provider " + safe + r.savedNote("")}
	switch {
	case dropped != "":
		lines = append(lines, "removed "+dropped+" from "+r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env")))
	case shared != "":
		lines = append(lines, "kept "+ui.TermSafe(env)+": "+ui.TermSafe(shared)+" reads it too")
	}
	reloadNotes, err := r.reloadProviders("", "", config.Secret{}, "")
	if err == nil {
		reloadNotes = append(reloadNotes, r.signOutOfUnused(ctx)...)
	}
	return strings.Join(append(lines, reloadNotes...), "\n"), err
}

// savedNote says where a provider change went; keyEnv names the .env
// variable a key was written to.
func (r *Router) savedNote(keyEnv string) string {
	home := r.opts.Workspace.HomeDir
	note := " (saved to " + r.shortPath(filepath.Join(home, "config.yaml"))
	if keyEnv != "" {
		note += " and " + r.shortPath(filepath.Join(home, ".env")) + " as " + keyEnv
	}
	return note + ")"
}

// keyNote is savedNote for a key that was set, or dropped when key is empty.
func (r *Router) keyNote(keyEnv string, key config.Secret) string {
	if key.IsEmpty() {
		return r.savedNote("")
	}
	return r.savedNote(keyEnv)
}

// reloadProviders makes the session use the saved providers, and says when
// the environment overrides what was saved for provider name.
func (r *Router) reloadProviders(name, baseURL string, key config.Secret, keyEnv string) ([]string, error) {
	if r.opts.Reload == nil {
		return []string{"the change applies from the next start"}, nil
	}
	cfg, err := r.opts.Reload()
	if err != nil {
		return nil, fmt.Errorf("saved, but reloading the config failed: %w", err)
	}
	r.opts.Config = cfg
	p := cfg.Providers[name]
	dotEnv := r.shortPath(filepath.Join(r.opts.Workspace.HomeDir, ".env"))
	var notes []string
	if baseURL != "" && !config.SameBaseURL(p.BaseURL, baseURL) {
		notes = append(notes, "KODE_BASE_URL (environment or "+dotEnv+") overrides the saved base URL; this session uses "+ui.TermSafe(redactURL(p.BaseURL)))
	}
	if !key.IsEmpty() && p.APIKey.Value() != key.Value() {
		notes = append(notes, keyEnv+" is set in the environment and overrides the key saved in "+dotEnv)
	}
	return notes, nil
}

// askBaseURL reads a base URL until it is one kode may send a key to.
func (r *Router) askBaseURL(ctx context.Context, label, def string) (string, bool, error) {
	prompt := label
	for {
		v, ok, err := r.askLine(ctx, prompt, def)
		if err != nil || !ok {
			return "", false, err
		}
		if v == "" {
			prompt = label + " (required)"
			continue
		}
		v = config.CompleteURL(v)
		if err := config.CheckBaseURL(v); err != nil {
			prompt = label + " (" + ui.TermSafe(err.Error()) + ")"
			continue
		}
		return v, true, nil
	}
}

// askProviderName reads a new provider's name, offering def.
func (r *Router) askProviderName(ctx context.Context, def string) (string, bool, error) {
	prompt := "provider name"
	for {
		v, ok, err := r.askLine(ctx, prompt, def)
		if err != nil || !ok {
			return "", false, err
		}
		v = strings.ToLower(v)
		if err := r.checkNewProviderName(v); err != nil {
			prompt = "provider name (" + ui.TermSafe(err.Error()) + ")"
			continue
		}
		return v, true, nil
	}
}

// checkNewProviderName accepts a valid name no provider has, whose key
// variable nothing reads yet.
func (r *Router) checkNewProviderName(name string) error {
	if err := config.CheckProviderName(name); err != nil {
		return err
	}
	for _, n := range r.providerNames() {
		if strings.EqualFold(n, name) {
			return fmt.Errorf("%s already exists", n)
		}
	}
	if user := config.KeyEnvUser(r.opts.Config, config.ProviderKeyEnv(name), ""); user != "" {
		return fmt.Errorf("%s already reads %s", user, config.ProviderKeyEnv(name))
	}
	return nil
}

// uniqueProviderName is base, or base-2, base-3… when it is taken.
func (r *Router) uniqueProviderName(base string) string {
	name := base
	for i := 2; i < 100 && r.checkNewProviderName(name) != nil; i++ {
		name = base + "-" + strconv.Itoa(i)
	}
	return name
}

// nameFromURL suggests a provider name for a typed base URL: the first label
// of its host after "api." or "www.", or local for this machine.
func nameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "custom"
	}
	host := strings.ToLower(u.Hostname())
	if config.IsLoopbackURL(raw) || net.ParseIP(host) != nil {
		return "local"
	}
	host = strings.TrimPrefix(strings.TrimPrefix(host, "api."), "www.")
	label, _, _ := strings.Cut(host, ".")
	name := strings.Trim(strings.Map(func(c rune) rune {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			return c
		}
		return '-'
	}, label), "-")
	if len(name) > 24 {
		name = strings.Trim(name[:24], "-")
	}
	if name == "" {
		return "custom"
	}
	return name
}

// askProviderKey reads an API key for p, masked, and checks it with the
// provider once. A rejected key can be typed again or kept with Enter; a check
// that could not run only adds a note. A provider on this machine may go
// without a key.
func (r *Router) askProviderKey(ctx context.Context, p config.ProviderConfig) (config.Secret, []string, bool, error) {
	var check func(context.Context, string, config.Secret) ui.KeyCheck
	if r.opts.CheckKey != nil {
		check = func(ctx context.Context, _ string, key config.Secret) ui.KeyCheck {
			p.APIKey = key
			return r.opts.CheckKey(ctx, p)
		}
	}
	key, _, notes, ok, err := r.askEndpointKey(ctx, p.BaseURL, false, check)
	return key, notes, ok, err
}

// askEndpointKey reads a masked API key for baseURL, optionally allowing Enter
// to keep an existing key (canKeep) or skip a key on loopback hosts, and
// verifies it once with check when non-nil.
func (r *Router) askEndpointKey(
	ctx context.Context,
	baseURL string,
	canKeep bool,
	check func(ctx context.Context, baseURL string, key config.Secret) ui.KeyCheck,
) (key config.Secret, kept bool, notes []string, ok bool, err error) {
	host := ui.TermSafe(ui.URLHost(baseURL))
	optional := config.IsLoopbackURL(baseURL)
	label := "API key for " + host
	switch {
	case canKeep:
		label += " (enter to keep current)"
	case optional:
		label += " (enter for none)"
	}
	prompt := label
	var rejected config.Secret
	for {
		val, answered, askErr := r.opts.Picker.AskSecret(ctx, prompt)
		if cancelledByUser(askErr) || (askErr == nil && !answered) {
			return config.Secret{}, false, nil, false, nil
		}
		if askErr != nil {
			return config.Secret{}, false, nil, false, askErr
		}
		switch {
		case val.IsEmpty() && !rejected.IsEmpty():
			return rejected, false, []string{"kept a key " + host + " rejected"}, true, nil
		case val.IsEmpty() && canKeep:
			return config.Secret{}, true, nil, true, nil
		case val.IsEmpty() && optional:
			return config.Secret{}, false, nil, true, nil
		case val.IsEmpty():
			prompt = label + ", which is required"
			continue
		}
		if keyErr := config.CheckAPIKeyValue(val.Value()); keyErr != nil {
			prompt = label + " (" + keyErr.Error() + ")"
			continue
		}
		if check == nil {
			return val, false, nil, true, nil
		}
		res := check(ctx, baseURL, val)
		if err := ctx.Err(); err != nil {
			return config.Secret{}, false, nil, false, err
		}
		if res.Rejected {
			rejected = val
			prompt = fmt.Sprintf("%s rejected this key (%s); type it again, or enter to keep it", host, ui.TermSafe(res.Detail))
			continue
		}
		var outNotes []string
		if res.Detail != "" {
			outNotes = append(outNotes, "could not check the key: "+ui.TermSafe(ui.FormatError(res.Detail))+"; saved it anyway")
		}
		return val, false, outNotes, true, nil
	}
}
