package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultProvider is the provider /setup configures and every role uses
// when it names none. kode always has it, so it cannot be removed.
const DefaultProvider = "default"

const maxProviderNameLen = 32

// CheckProviderName accepts a name /provider can add: 1 to 32 of a-z, 0-9
// and '-', not starting or ending with '-'. The name becomes part of an
// environment variable name (ProviderKeyEnv), so nothing else is allowed.
func CheckProviderName(name string) error {
	if name == "" {
		return errors.New("provider name must not be empty")
	}
	if len(name) > maxProviderNameLen {
		return fmt.Errorf("provider name is longer than %d characters", maxProviderNameLen)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return errors.New("provider name may only use a-z, 0-9 and -")
		}
	}
	if name[0] == '-' || name[len(name)-1] == '-' {
		return errors.New("provider name must not start or end with -")
	}
	return nil
}

// ProviderKeyEnv is the variable that holds the API key of provider name in
// ~/.kode/.env: KODE_<NAME>_API_KEY, upper case with '-' as '_'.
func ProviderKeyEnv(name string) string {
	return "KODE_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_API_KEY"
}

// SameOrigin reports whether a and b have the same scheme, host and port: an
// API key issued for one is only ever sent to the other when this holds.
func SameOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	return errA == nil && errB == nil && ua.Host != "" &&
		strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// ProviderUsers lists what in models uses provider name: the roles (main,
// fast, compact, embedding) that have a model, and the models.choices
// entries, by model name. A role or choice without a provider uses default.
func ProviderUsers(models ModelsConfig, name string) (roles, choices []string) {
	uses := func(s ModelSpec) bool {
		p := s.Provider
		if p == "" {
			p = DefaultProvider
		}
		return p == name && strings.TrimSpace(s.Model) != ""
	}
	for _, r := range []struct {
		role string
		spec ModelSpec
	}{{"main", models.Main}, {"strong", models.Strong}, {"fast", models.Fast}, {"compact", models.Compact}, {"embedding", models.Embedding}} {
		if uses(r.spec) {
			roles = append(roles, r.role)
		}
	}
	for _, c := range models.Choices {
		if uses(c) {
			choices = append(choices, c.Model)
		}
	}
	return roles, choices
}

// KeyEnvUser names who else reads the API key variable env: a provider
// other than except, the remote server, the web search or an MCP server; "" when
// nobody does.
func KeyEnvUser(cfg Config, env, except string) string {
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		if name != except && cfg.Providers[name].APIKeyEnv == env {
			return "provider " + name
		}
	}
	if cfg.Remote.APIKeyEnv == env {
		return "remote"
	}
	return otherKeyEnvUser(cfg, env)
}

// otherKeyEnvUser names what reads the variable env and is neither a provider nor the
// remote server.
func otherKeyEnvUser(cfg Config, env string) string {
	if cfg.Web.Search.APIKeyEnv != "" && cfg.Web.Search.APIKeyEnv == env {
		return "web.search"
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP.Servers)) {
		if srv := cfg.MCP.Servers[name]; env != "" && (srv.APIKeyEnv == env || slices.Contains(srv.EnvKeys, env) || slices.Contains(srv.Variables(), env)) {
			return "MCP server " + name
		}
	}
	return ""
}

// ProviderInput is what /provider saves for one provider.
type ProviderInput struct {
	// BaseURL is the provider's endpoint; for an update "" keeps it.
	BaseURL string
	// Protocol, SignIn and CacheMode apply when the provider is added; "" is the
	// default.
	Protocol, SignIn, CacheMode string
	// SetKey stores APIKey in ~/.kode/.env, or drops the provider's key when
	// APIKey is empty. An added provider takes a key only when one is given.
	SetKey bool
	APIKey Secret
}

// AddProvider adds providers.<name> to <homeDir>/config.yaml and, when a key
// is given, stores it in <homeDir>/.env under ProviderKeyEnv(name), a
// variable no other provider reads. Existing providers and keys stay as they
// were. config.yaml is edited in place like SaveModelChoice (comments and a
// symlink kept, the result checked through the Load path) and is never
// created: setup has not run without it. keyEnv is the variable the key went
// to, "" without a key.
func AddProvider(homeDir, name string, in ProviderInput) (keyEnv string, err error) {
	if err := CheckProviderName(name); err != nil {
		return "", err
	}
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if err := CheckBaseURL(in.BaseURL); err != nil {
		return "", fmt.Errorf("base_url: %w", err)
	}
	if err := CheckAPIKeyValue(in.APIKey.Value()); err != nil {
		return "", err
	}
	if !in.APIKey.IsEmpty() {
		keyEnv = ProviderKeyEnv(name)
	}
	err = editProviders(homeDir, "adding provider "+name, func(providers *yaml.Node, old Config) error {
		for existing := range old.Providers {
			if strings.EqualFold(existing, name) {
				return fmt.Errorf("provider %s already exists", existing)
			}
		}
		if user := KeyEnvUser(old, ProviderKeyEnv(name), name); user != "" {
			return fmt.Errorf("%s already reads %s; pick another name", user, ProviderKeyEnv(name))
		}
		p := &yaml.Node{Kind: yaml.MappingNode}
		for _, field := range [][2]string{
			{"protocol", in.Protocol}, {"base_url", in.BaseURL}, {"api_key_env", keyEnv}, {"sign_in", in.SignIn}, {"cache_mode", in.CacheMode},
		} {
			if field[1] != "" {
				setScalar(p, field[0], "!!str", field[1])
			}
		}
		providers.Content = append(providers.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, p)
		return nil
	}, &envChange{key: keyEnv, value: in.APIKey})
	if err != nil {
		return "", err
	}
	return keyEnv, nil
}

// UpdateProvider changes the base URL and/or the key of provider name. A key
// goes to the variable the provider already reads when no other provider or
// the remote server reads it too; otherwise the provider gets its own
// ProviderKeyEnv(name), so a shared key is never changed or removed. An
// empty APIKey with SetKey drops the provider's key line from .env. keyEnv
// is the variable written or dropped, "" when the key was left alone.
func UpdateProvider(homeDir, name string, in ProviderInput) (keyEnv string, err error) {
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if in.BaseURL != "" {
		if err := CheckBaseURL(in.BaseURL); err != nil {
			return "", fmt.Errorf("base_url: %w", err)
		}
	}
	if err := CheckAPIKeyValue(in.APIKey.Value()); err != nil {
		return "", err
	}
	change := envChange{value: in.APIKey}
	err = editProviders(homeDir, "changing provider "+name, func(providers *yaml.Node, old Config) error {
		prev, ok := old.Providers[name]
		if !ok {
			return fmt.Errorf("provider %s is not configured", name)
		}
		p, err := mappingSection(providers, name, "providers")
		if err != nil {
			return err
		}
		if in.BaseURL != "" {
			setScalar(p, "base_url", "!!str", in.BaseURL)
		}
		if !in.SetKey {
			return nil
		}
		env := prev.APIKeyEnv
		if env == "" || KeyEnvUser(old, env, name) != "" {
			env = ProviderKeyEnv(name)
			if user := KeyEnvUser(old, env, name); user != "" {
				return fmt.Errorf("%s already reads %s, so provider %s cannot store its own key", user, env, name)
			}
			setScalar(p, "api_key_env", "!!str", env)
		}
		change.key = env
		return nil
	}, &change)
	if err != nil {
		return "", err
	}
	return change.key, nil
}

// RemoveProvider deletes providers.<name> from <homeDir>/config.yaml. It is
// refused for default and while a role or a models.choices entry of the file
// uses the provider. With dropKey, the provider's key line goes from .env
// too, unless another provider or the remote server reads the same variable:
// droppedEnv is the variable removed and sharedWith who kept it from going.
func RemoveProvider(homeDir, name string, dropKey bool) (droppedEnv, sharedWith string, err error) {
	if name == DefaultProvider {
		return "", "", errors.New("default is the provider /setup configures; it cannot be removed")
	}
	change := envChange{remove: true}
	err = editProviders(homeDir, "removing provider "+name, func(providers *yaml.Node, old Config) error {
		prev, ok := old.Providers[name]
		if !ok || !hasKey(providers, name) {
			return fmt.Errorf("provider %s is not in the config file", name)
		}
		if err := ProviderInUse(old.Models, name); err != nil {
			return err
		}
		removeKey(providers, name)
		if dropKey && prev.APIKeyEnv != "" {
			if sharedWith = KeyEnvUser(old, prev.APIKeyEnv, name); sharedWith == "" {
				change.key = prev.APIKeyEnv
			}
		}
		return nil
	}, &change)
	if err != nil {
		return "", "", err
	}
	return change.key, sharedWith, nil
}

// ProviderInUse is the error that refuses to remove a provider models
// still uses, naming what uses it; nil when nothing does.
func ProviderInUse(models ModelsConfig, name string) error {
	roles, choices := ProviderUsers(models, name)
	var uses []string
	for _, r := range roles {
		uses = append(uses, "models."+r)
	}
	if len(choices) > 0 {
		uses = append(uses, "models.choices ("+strings.Join(choices, ", ")+")")
	}
	if len(uses) == 0 {
		return nil
	}
	return fmt.Errorf("provider %s is used by %s; point them at another provider or remove those models with /model first",
		name, strings.Join(uses, ", "))
}

// envChange is the .env edit that goes with a provider edit: set key to
// value, or drop key's line when value is empty or remove is set. An empty
// key changes nothing.
type envChange struct {
	key    string
	value  Secret
	remove bool
}

// editProviders applies edit to the providers mapping of <homeDir>/config.yaml
// and then change, which edit may still fill in. The .env file is written
// first and put back when the config cannot be written, as SaveOnboarding does.
func editProviders(homeDir, what string, edit func(providers *yaml.Node, old Config) error, change *envChange) error {
	if strings.TrimSpace(homeDir) == "" {
		return errors.New("no kode home directory")
	}
	path := filepath.Join(homeDir, "config.yaml")
	saved, err := editConfigRoot(path, what, func(root *yaml.Node, old Config) error {
		providers, err := mappingSection(root, "providers", path)
		if err != nil {
			return err
		}
		return edit(providers, old)
	}, func() (func() error, error) {
		return applyEnvChange(homeDir, change)
	})
	if err != nil {
		return err
	}
	if !saved {
		return fmt.Errorf("%s does not exist; /setup creates it", path)
	}
	return nil
}

// applyEnvChange updates or removes change.key in <homeDir>/.env and returns
// an undo function that restores the previous file contents.
func applyEnvChange(homeDir string, change *envChange) (func() error, error) {
	if change == nil || change.key == "" {
		return func() error { return nil }, nil
	}
	if !isValidEnvKeyName(change.key) {
		return nil, fmt.Errorf("invalid api_key_env %q", change.key)
	}
	envPath := filepath.Join(homeDir, ".env")
	var undo func() error
	var err error
	if change.remove || change.value.IsEmpty() {
		undo, err = removeDotEnvKey(envPath, change.key)
	} else {
		undo, err = upsertDotEnvKey(envPath, change.key, change.value.Value())
	}
	if err != nil {
		return nil, fmt.Errorf("write %s: %w", envPath, err)
	}
	return undo, nil
}

// removeDotEnvKey drops every line that sets key from the .env file at path
// (the lines upsertDotEnvKey would replace). A missing file or key changes
// nothing; undo puts the file back as it was.
func removeDotEnvKey(path, key string) (undo func() error, err error) {
	target, perm, exists, err := resolveWriteTarget(path)
	if err != nil || !exists {
		return func() error { return nil }, err
	}
	raw, err := readConfigFile(target)
	if err != nil {
		return nil, err
	}
	var out []string
	found := false
	norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, line := range strings.Split(strings.TrimSuffix(norm, "\n"), "\n") {
		if k, _, ok := dotEnvLine(line); ok && k == key {
			found = true
			continue
		}
		out = append(out, line)
	}
	if !found {
		return func() error { return nil }, nil
	}
	data := ""
	if len(out) > 0 {
		data = strings.Join(out, "\n") + "\n"
	}
	if err := AtomicWriteFile(target, []byte(data), perm); err != nil {
		return nil, err
	}
	return func() error { return AtomicWriteFile(target, raw, perm) }, nil
}
