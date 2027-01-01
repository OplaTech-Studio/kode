package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"gopkg.in/yaml.v3"
)

// OnboardingInput holds the provider and model choices collected by first-run onboarding
// or `kode init` / `/setup`.
type OnboardingInput struct {
	BaseURL string
	// Protocol is what the provider speaks; "" keeps that of the provider while
	// its base URL stays, and is OpenAI chat completions for a new one. SignIn
	// is what it takes in place of a key.
	Protocol, SignIn string

	Model     string
	FastModel string
	// ContextWindow is written for a main or fast model that changed; a model
	// that stays the same keeps the context window the user configured.
	ContextWindow int
	CacheMode     string
	APIKeyEnv     string
	APIKey        Secret
	// Remote is an optional memory-zone configuration gathered during
	// onboarding; nil leaves existing remote settings untouched.
	Remote *RemoteInput
}

// NeedsOnboarding reports whether kode has not been configured yet on this machine:
// neither ~/.kode/config.yaml exists nor does the active provider have an API key
// (or a localhost endpoint). Fast (< 1ms) so configured sessions keep < 30ms startup.
func NeedsOnboarding(homeDir string, cfg Config) bool {
	if strings.TrimSpace(homeDir) != "" {
		if _, err := os.Stat(filepath.Join(homeDir, "config.yaml")); err == nil {
			return false
		}
	}
	provName := strings.TrimSpace(cfg.Models.Main.Provider)
	if provName == "" {
		provName = "default"
	}
	prov, ok := cfg.Providers[provName]
	if !ok {
		return true
	}
	return prov.APIKey.IsEmpty() && prov.SignIn == "" && !IsLoopbackURL(prov.BaseURL)
}

// CheckAPIKeyValue rejects a key that ~/.kode/.env cannot hold as typed:
// quotes, backslashes, whitespace and control or format characters. Real API
// keys never contain them, so one that does is almost always a bad paste.
func CheckAPIKeyValue(key string) error {
	for _, r := range key {
		switch {
		case r == '"' || r == '\\':
			return errors.New(`the API key contains " or \; real API keys never do, so check what was pasted`)
		case unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return errors.New("the API key contains a space or control character; real API keys never do, so check what was pasted")
		}
	}
	return nil
}

// SaveOnboarding stores the wizard's choices: the API key, when one was
// typed, in <homeDir>/.env and the provider and models in
// <homeDir>/config.yaml. config.yaml is written last, because its presence
// marks setup as done; when it cannot be written, .env is put back.
//
// config.yaml is edited in place: only providers.default.{base_url,
// api_key_env, cache_mode} and the models.main / models.fast fields the wizard
// sets change, so comments, other providers and unset defaults stay as they
// were, and a symlinked file stays a symlink. The returned notes are one-line
// warnings for the user, such as roles still pointing at provider default
// after its base URL changed.
func SaveOnboarding(homeDir string, in OnboardingInput) ([]string, error) {
	if strings.TrimSpace(homeDir) == "" {
		return nil, errors.New("onboarding: home directory is required")
	}
	in, err := in.normalized()
	if err != nil {
		return nil, err
	}
	notes, err := prepareHomeDir(homeDir)
	if err != nil {
		return nil, err
	}

	cfgPath := filepath.Join(homeDir, "config.yaml")
	unlock, err := LockFile(cfgPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	target, perm, exists, err := resolveWriteTarget(cfgPath)
	if err != nil {
		return nil, err
	}
	var raw []byte
	if exists {
		if raw, err = readConfigFile(target); err != nil {
			return nil, fmt.Errorf("read config %s: %w", target, err)
		}
	}
	old := DefaultConfig()
	if err := overlayYAML(raw, &old, cfgPath); err != nil {
		return nil, err
	}
	if in.Remote != nil {
		own := in.Remote.withOwnKeyEnv(old)
		in.Remote = &own
	}
	data, editNotes, err := editOnboardingYAML(raw, old, in, cfgPath)
	if err != nil {
		return nil, err
	}
	// The same checks Load runs, so a saved file is one kode starts with.
	if _, err := loadConfigBytes(data, cfgPath); err != nil {
		return nil, fmt.Errorf("onboarding config invalid: %w", err)
	}
	notes = append(notes, editNotes...)

	undoEnv := func() error { return nil }
	envPath := filepath.Join(homeDir, ".env")
	if !in.APIKey.IsEmpty() {
		if undoEnv, err = upsertDotEnvKey(envPath, in.APIKeyEnv, in.APIKey.Value()); err != nil {
			return nil, fmt.Errorf("write %s: %w", envPath, err)
		}
	}
	undoRemoteEnv, err := applyOnboardingRemoteEnv(homeDir, old, in.Remote)
	if err != nil {
		_ = undoEnv()
		return nil, err
	}
	if err := AtomicWriteFile(target, data, perm); err != nil {
		err = fmt.Errorf("write %s: %w", target, err)
		if undoErr := undoRemoteEnv(); undoErr != nil {
			err = errors.Join(err, fmt.Errorf("restore .env: %w", undoErr))
		}
		if undoErr := undoEnv(); undoErr != nil {
			err = errors.Join(err, fmt.Errorf("restore .env: %w", undoErr))
		}
		return nil, err
	}
	return notes, nil
}

func applyOnboardingRemoteEnv(homeDir string, old Config, rem *RemoteInput) (func() error, error) {
	if rem == nil || !rem.SetKey {
		return func() error { return nil }, nil
	}
	remEnv := rem.APIKeyEnv
	if remEnv == "" {
		remEnv = strings.TrimSpace(old.Remote.APIKeyEnv)
	}
	if remEnv == "" {
		remEnv = DefaultRemoteAPIKeyEnv
	}
	if !rem.APIKey.IsEmpty() || RemoteKeyEnvUser(old, remEnv) == "" {
		remChange := &envChange{key: remEnv, value: rem.APIKey, remove: rem.APIKey.IsEmpty()}
		return applyEnvChange(homeDir, remChange)
	}
	return func() error { return nil }, nil
}

func (in OnboardingInput) normalized() (OnboardingInput, error) {
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if in.BaseURL == "" {
		return in, errors.New("onboarding: base_url is required")
	}
	if err := CheckBaseURL(in.BaseURL); err != nil {
		return in, fmt.Errorf("onboarding: base_url: %w", err)
	}
	in.Model = strings.TrimSpace(in.Model)
	if in.Model == "" {
		return in, errors.New("onboarding: model is required")
	}
	in.FastModel = strings.TrimSpace(in.FastModel)
	in.APIKeyEnv = strings.TrimSpace(in.APIKeyEnv)
	if in.APIKeyEnv == "" {
		in.APIKeyEnv = "KODE_API_KEY"
	}
	if in.SignIn != "" && !in.APIKey.IsEmpty() {
		return in, errors.New("onboarding: a provider with a sign-in takes no API key")
	}
	if !isValidEnvKeyName(in.APIKeyEnv) {
		return in, fmt.Errorf("onboarding: invalid api_key_env %q", in.APIKeyEnv)
	}
	in.CacheMode = strings.TrimSpace(in.CacheMode)
	if in.CacheMode == "" {
		in.CacheMode = "none"
	}
	if in.ContextWindow <= 0 {
		in.ContextWindow = 128000
	}
	if err := CheckAPIKeyValue(in.APIKey.Value()); err != nil {
		return in, fmt.Errorf("onboarding: %w", err)
	}
	if in.Remote != nil {
		normRemote, err := in.Remote.normalized()
		if err != nil {
			return in, fmt.Errorf("onboarding: %w", err)
		}
		in.Remote = &normRemote
	}
	return in, nil
}

// prepareHomeDir creates the kode home 0700 when it is missing. An existing
// directory is left as the user set it, with a note when other users could
// write to it or it belongs to someone else.
func prepareHomeDir(dir string) ([]string, error) {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	var notes []string
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		notes = append(notes, fmt.Sprintf("%s is writable by other users (mode %04o); run chmod 700 on it", dir, perm))
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		notes = append(notes, fmt.Sprintf("%s belongs to another user (uid %d)", dir, st.Uid))
	}
	return notes, nil
}

// editOnboardingYAML applies in to the config.yaml source raw, whose decoded
// form is old, and returns the new file and notes for the user.
func editOnboardingYAML(raw []byte, old Config, in OnboardingInput, path string) ([]byte, []string, error) {
	doc, root, err := parseConfigDoc(raw, path)
	if err != nil {
		return nil, nil, err
	}
	providers, err := mappingSection(root, "providers", path)
	if err != nil {
		return nil, nil, err
	}
	def, err := mappingSection(providers, "default", path)
	if err != nil {
		return nil, nil, err
	}
	oldDefault := old.Providers["default"].withDefaults()
	changed := !SameBaseURL(oldDefault.BaseURL, in.BaseURL) || in.Protocol != "" && in.Protocol != oldDefault.Protocol
	setOnboardingProvider(def, in, changed)

	models, err := mappingSection(root, "models", path)
	if err != nil {
		return nil, nil, err
	}
	mainNode, err := mappingSection(models, "main", path)
	if err != nil {
		return nil, nil, err
	}
	setModelRole(mainNode, old.Models.Main, in.Model, in.ContextWindow)

	oldFast := old.Models.Fast
	fastOnDefault := oldFast.Model == "" || onDefaultProvider(oldFast)
	fastTouched := false
	if fastOnDefault && (in.FastModel != "" || (oldFast.Model != "" && changed)) {
		// A fast model on another provider is the user's own setup and stays.
		fastNode, err := mappingSection(models, "fast", path)
		if err != nil {
			return nil, nil, err
		}
		if in.FastModel != "" {
			setModelRole(fastNode, oldFast, in.FastModel, in.ContextWindow)
		} else {
			// The old fast model was for the old host; main serves until one is set.
			for _, k := range []string{"model", "context_window", "pricing", "reasoning_effort", "efforts"} {
				removeKey(fastNode, k)
			}
		}
		fastTouched = true
	}

	notes := staleDefaultProviderNotes(old, in.BaseURL, path, changed, fastTouched)

	if in.Remote != nil {
		if err := applyRemoteYAML(root, *in.Remote, path); err != nil {
			return nil, nil, err
		}
	}

	data, err := encodeConfigDoc(doc, root, raw, path)
	if err != nil {
		return nil, nil, err
	}
	return data, notes, nil
}

func staleDefaultProviderNotes(old Config, newBaseURL, path string, changed, fastTouched bool) []string {
	if !changed {
		return nil
	}
	var stale []string
	if !fastTouched && old.Models.Fast.Model != "" && onDefaultProvider(old.Models.Fast) {
		stale = append(stale, "models.fast")
	}
	for _, r := range []struct {
		name string
		spec ModelSpec
	}{{"models.compact", old.Models.Compact}, {"models.embedding", old.Models.Embedding}} {
		if r.spec.Model != "" && onDefaultProvider(r.spec) {
			stale = append(stale, r.name)
		}
	}
	n := 0
	for _, c := range old.Models.Choices {
		if onDefaultProvider(c) {
			n++
		}
	}
	if n > 0 {
		stale = append(stale, fmt.Sprintf("%d of models.choices", n))
	}
	if len(stale) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%s still use provider default, now %s; check those model names in %s",
		strings.Join(stale, ", "), newBaseURL, path)}
}

// setModelRole points a models.<role> mapping at provider default and model.
// The same model keeps the context window and pricing the file gives it; a
// different one gets contextWindow, and the fields that described the old
// model go.
func setModelRole(node *yaml.Node, old ModelSpec, model string, contextWindow int) {
	setScalar(node, "provider", "!!str", "default")
	setScalar(node, "model", "!!str", model)
	if old.Model == model {
		if !hasKey(node, "context_window") {
			setScalar(node, "context_window", "!!int", fmt.Sprint(contextWindow))
		}
		return
	}
	setScalar(node, "context_window", "!!int", fmt.Sprint(contextWindow))
	for _, k := range []string{"pricing", "reasoning_effort", "efforts", "vision"} {
		removeKey(node, k)
	}
}

func hasKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return true
		}
	}
	return false
}

func onDefaultProvider(spec ModelSpec) bool {
	return spec.Provider == "" || spec.Provider == "default"
}

// setOnboardingProvider writes the provider the wizard asked for. changed says
// that it is another one, which ends the settings of the old one's protocol.
func setOnboardingProvider(n *yaml.Node, in OnboardingInput, changed bool) {
	setScalar(n, "base_url", "!!str", in.BaseURL)
	if in.SignIn != "" {
		setScalar(n, "sign_in", "!!str", in.SignIn)
		removeKey(n, "api_key_env")
	} else {
		setScalar(n, "api_key_env", "!!str", in.APIKeyEnv)
		removeKey(n, "sign_in")
	}
	if changed {
		for _, k := range []string{"protocol", "api_version", "region", "project", "location", "credentials_file"} {
			removeKey(n, k)
		}
		if in.Protocol != "" && in.Protocol != ProtocolOpenAI {
			setScalar(n, "protocol", "!!str", in.Protocol)
			removeKey(n, "cache_mode") // the protocol has its own default
		} else {
			setScalar(n, "cache_mode", "!!str", in.CacheMode)
		}
	}
}

// SameBaseURL reports whether a and b name the same endpoint, ignoring case
// and a trailing slash.
func SameBaseURL(a, b string) bool {
	norm := func(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
	return strings.EqualFold(norm(a), norm(b))
}

// upsertDotEnvKey sets key=value in the .env file at path, replacing every
// line that sets key (including "export key=") with one, and keeps the rest of
// the file. A symlinked .env stays a symlink. undo puts the file back as it
// was.
func upsertDotEnvKey(path, key, value string) (undo func() error, err error) {
	target, perm, exists, err := resolveWriteTarget(path)
	if err != nil {
		return nil, err
	}
	var raw []byte
	if exists {
		if raw, err = readConfigFile(target); err != nil {
			return nil, err
		}
	}
	var lines []string
	if len(raw) > 0 {
		norm := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines = strings.Split(strings.TrimSuffix(norm, "\n"), "\n")
	}

	formatted := key + "=" + formatDotEnvValue(value)
	out := make([]string, 0, len(lines)+1)
	replaced := false
	for _, line := range lines {
		if k, _, ok := dotEnvLine(line); ok && k == key {
			if !replaced {
				out = append(out, formatted)
				replaced = true
			}
			continue
		}
		out = append(out, line)
	}
	if !replaced {
		out = append(out, formatted)
	}
	if err := AtomicWriteFile(target, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
		return nil, err
	}
	return func() error {
		if exists {
			return AtomicWriteFile(target, raw, perm)
		}
		return os.Remove(target)
	}, nil
}

// formatDotEnvValue writes a value that passed CheckAPIKeyValue so that
// dotEnvValue reads it back unchanged: double quotes when it holds ' or #,
// which the reader would otherwise take as a quote or a comment.
func formatDotEnvValue(v string) string {
	if strings.ContainsAny(v, "'#") {
		return `"` + v + `"`
	}
	return v
}

// resolveWriteTarget returns the file a write to path should replace: path
// itself, or the file a symlink at path points to, with its permission bits.
// A missing path yields path, 0600 and exists=false; a symlink to a missing
// file is an error, since writing would replace the link.
func resolveWriteTarget(path string) (target string, perm fs.FileMode, exists bool, err error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return path, 0o600, false, nil
	} else if err != nil {
		return "", 0, false, fmt.Errorf("stat %s: %w", path, err)
	}
	target, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", 0, false, fmt.Errorf("resolve %s: %w", path, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", 0, false, fmt.Errorf("stat %s: %w", target, err)
	}
	return target, info.Mode().Perm(), true, nil
}

// AtomicWriteFile replaces path with data through a synced temp file in the
// same directory, then syncs the directory, so a crash leaves either the old
// or the new content.
func AtomicWriteFile(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kode-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ReplaceFile is AtomicWriteFile for a file that the user may keep elsewhere, as in a
// repository of dotfiles: a link at path stays, and the file it leads to is replaced and
// keeps its permissions.
func ReplaceFile(path string, data []byte) error {
	target, perm, _, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	return AtomicWriteFile(target, data, perm)
}

func isValidEnvKeyName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}
