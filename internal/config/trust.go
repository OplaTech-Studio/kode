package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

type trustRecord struct {
	Trusted     bool   `yaml:"trusted"`
	HooksSHA256 string `yaml:"hooks_sha256"`
}

// hookDigestEntry lists every field that changes what a hook executes. JSON
// encodes each string with its own quotes and escapes, so no two different
// hook lists encode to the same bytes (unlike joining fields with a separator).
type hookDigestEntry struct {
	Name    string   `json:"name"`
	Glob    string   `json:"glob"`
	Command []string `json:"command"`
	Timeout int64    `json:"timeout_ns"`
}

// HooksDigest computes a SHA-256 hex digest over the canonical JSON encoding of
// post-edit hooks so any edit to a project's .kode.yaml hooks section
// invalidates prior approval.
func HooksDigest(hooks []PostEditHook) string {
	if len(hooks) == 0 {
		return ""
	}
	entries := make([]hookDigestEntry, len(hooks))
	for i, item := range hooks {
		entries[i] = hookDigestEntry{Name: item.Name, Glob: item.Glob, Command: item.Command, Timeout: int64(item.Timeout)}
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		// Unreachable for strings and ints; an empty digest never matches a saved one.
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// IsProjectHooksTrusted reports whether trustFilePath records user approval matching
// the exact SHA-256 digest of hooks.
func IsProjectHooksTrusted(trustFilePath string, hooks []PostEditHook) (bool, error) {
	if len(hooks) == 0 {
		return true, nil
	}
	raw, err := readConfigFile(trustFilePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read trust file %s: %w", trustFilePath, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}

	var rec trustRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return false, fmt.Errorf("decode trust file %s: %w", trustFilePath, err)
	}
	if !rec.Trusted {
		return false, nil
	}
	want := HooksDigest(hooks)
	return subtle.ConstantTimeCompare([]byte(rec.HooksSHA256), []byte(want)) == 1, nil
}

// SaveProjectHooksTrust atomically writes trustFilePath (0600) recording approval
// for the exact SHA-256 digest of hooks.
func SaveProjectHooksTrust(trustFilePath string, hooks []PostEditHook) error {
	return writeTrustFile(trustFilePath, trustRecord{
		Trusted:     true,
		HooksSHA256: HooksDigest(hooks),
	})
}

type languageServerTrustRecord struct {
	Trusted bool `yaml:"trusted"`
}

// LanguageServerTrustPath is where the user's decision to let this project
// start language servers that can run repository code is kept: next to the
// hooks trust file in the project state dir. It is "" without a state dir.
func LanguageServerTrustPath(ws WorkspacePaths) string {
	if strings.TrimSpace(ws.TrustFilePath) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(ws.TrustFilePath), "lsp-trust.yaml")
}

// IsLanguageServersTrusted reports whether path records that the user trusts
// this project to run language servers. A missing file means not trusted.
func IsLanguageServersTrusted(path string) (bool, error) {
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read language server trust file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	var rec languageServerTrustRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return false, fmt.Errorf("decode language server trust file %s: %w", path, err)
	}
	return rec.Trusted, nil
}

// SaveLanguageServersTrust atomically writes path (0600) recording that the
// user trusts this project to run language servers.
func SaveLanguageServersTrust(path string) error {
	return writeTrustFile(path, languageServerTrustRecord{Trusted: true})
}

func writeTrustFile(path string, rec any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create trust dir: %w", err)
	}
	encoded, err := yaml.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal trust file: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return fmt.Errorf("write temp trust file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename trust file: %w", err)
	}
	return nil
}

// ChildEnv returns the current process environment with all configured API key
// environment variables stripped so child shells, hooks, and tools cannot read them.
func ChildEnv(cfg Config) []string {
	return FilterChildEnv(cfg, os.Environ())
}

// secretEnvSuffixes, secretEnvInfixes and secretEnvPrefixes catch credentials
// kode was not told about (GITHUB_TOKEN, PGPASSWORD, MYSQL_PWD, GITLAB_PAT,
// SENTRY_DSN, NPM_CONFIG__AUTH, ...) by name alone. AWS_ is a whole prefix
// because AWS_PROFILE and friends select credentials. "_PWD" does not match
// PWD or OLDPWD, which have no underscore before it. NPM_CONFIG_// is npm's
// per-registry form ("NPM_CONFIG_//registry.example/:_authToken").
var (
	secretEnvSuffixes = []string{
		"_TOKEN", "_KEY", "_PASS", "_PWD", "_PASSPHRASE", "APIKEY", "_PAT", "_DSN", "_AUTH",
	}
	secretEnvInfixes = []string{
		"SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "PRIVATE_KEY", "ACCESS_KEY", "AUTHTOKEN",
	}
	secretEnvPrefixes = []string{
		"AWS_", "GITHUB_TOKEN", "GH_TOKEN", "OPENAI_", "ANTHROPIC_", "AZURE_",
		"GOOGLE_APPLICATION_CREDENTIALS", "NPM_CONFIG__AUTH", "NPM_CONFIG_//", "DOCKER_AUTH",
	}
	// urlWithUserinfo matches a URL that carries a user name or password
	// (DATABASE_URL=postgres://app:pw@db/x, HTTPS_PROXY=http://u:p@proxy).
	urlWithUserinfo = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^/?#\s@]+@`)
)

func looksLikeSecretEnv(key, value string) bool {
	upper := strings.ToUpper(key)
	for _, s := range secretEnvSuffixes {
		if strings.HasSuffix(upper, s) {
			return true
		}
	}
	for _, s := range secretEnvInfixes {
		if strings.Contains(upper, s) {
			return true
		}
	}
	for _, p := range secretEnvPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	return urlWithUserinfo.MatchString(value)
}

// FilterChildEnv removes KODE_API_KEY, KODE_REMOTE_API_KEY, every provider or
// remote api_key_env configured in cfg, and any variable whose name looks like
// a credential, or whose value is a URL with a user name or password (see
// looksLikeSecretEnv), from env.
//
// It is a denylist on purpose: toolchains read many variables nobody would
// list in advance (CC, CGO_CFLAGS, PKG_CONFIG_PATH, LD_LIBRARY_PATH, SDKROOT,
// DEVELOPER_DIR, JAVA_OPTS, NVM_DIR, PYENV_ROOT, HOMEBREW_*, KUBECONFIG...),
// and an allowlist that drops them breaks builds in ways that look like bugs
// in the project. Secrets that hide behind an ordinary name are not caught.
func FilterChildEnv(cfg Config, env []string) []string {
	kept, _ := partitionChildEnv(cfg, env)
	return kept
}

// partitionChildEnv splits env into what FilterChildEnv keeps and the
// NAME=VALUE entries it removes as secrets; entries without "=" are in neither.
func partitionChildEnv(cfg Config, env []string) (kept, secret []string) {
	blocked := map[string]struct{}{
		"KODE_API_KEY":        {},
		"KODE_REMOTE_API_KEY": {},
	}
	for _, p := range cfg.Providers {
		if k := strings.TrimSpace(p.APIKeyEnv); k != "" {
			blocked[k] = struct{}{}
		}
	}
	if k := strings.TrimSpace(cfg.Remote.APIKeyEnv); k != "" {
		blocked[k] = struct{}{}
	}
	if k := strings.TrimSpace(cfg.Web.Search.APIKeyEnv); k != "" {
		blocked[k] = struct{}{}
	}
	if k := DefaultWebSearchKeyEnv(cfg.Web.Search.Provider); k != "" {
		blocked[k] = struct{}{}
	}

	kept = make([]string, 0, len(env))
	for _, entry := range env {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, isSecret := blocked[key]; isSecret || looksLikeSecretEnv(key, value) {
			secret = append(secret, entry)
			continue
		}
		kept = append(kept, entry)
	}
	return kept, secret
}

// UserShellEnv is the environment kode was started with, for a command the
// user typed in bash mode, which runs as their own shell would: only kode's
// own secrets are taken out, by name (KODE_API_KEY, KODE_REMOTE_API_KEY,
// every provider or remote api_key_env, and every name ~/.kode/.env
// defines) and by value (any variable holding one of the API keys kode
// uses), so "! env" cannot put them into the model's context. GH_TOKEN,
// SSH_AUTH_SOCK, AWS_PROFILE and the rest stay.
func UserShellEnv(cfg Config) []string {
	return filterOwnSecrets(cfg, os.Environ())
}

func filterOwnSecrets(cfg Config, env []string) []string {
	blocked := map[string]bool{"KODE_API_KEY": true, "KODE_REMOTE_API_KEY": true}
	values := map[string]bool{}
	for _, p := range cfg.Providers {
		blocked[strings.TrimSpace(p.APIKeyEnv)] = true
		if !p.APIKey.IsEmpty() {
			values[p.APIKey.Value()] = true
		}
	}
	blocked[strings.TrimSpace(cfg.Remote.APIKeyEnv)] = true
	if !cfg.Remote.APIKey.IsEmpty() {
		values[cfg.Remote.APIKey.Value()] = true
	}
	if k := strings.TrimSpace(cfg.Web.Search.APIKeyEnv); k != "" {
		blocked[k] = true
	}
	if k := DefaultWebSearchKeyEnv(cfg.Web.Search.Provider); k != "" {
		blocked[k] = true
	}
	if !cfg.Web.Search.APIKey.IsEmpty() {
		values[cfg.Web.Search.APIKey.Value()] = true
	}
	for _, k := range cfg.DotEnvKeys {
		blocked[k] = true
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, value, found := strings.Cut(entry, "=")
		if !found || blocked[key] || values[value] {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// minimalEnvKeys are what a helper such as osascript, wl-paste or xclip needs
// to find its binary, locale and display.
var minimalEnvKeys = []string{
	"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "__CF_USER_TEXT_ENCODING",
	"DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "XAUTHORITY",
}

// MinimalChildEnv returns only the variables a system helper that kode runs
// for itself (clipboard readers) needs: PATH, HOME, user, locale and display.
func MinimalChildEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if slices.Contains(minimalEnvKeys, key) || strings.HasPrefix(key, "LC_") {
			out = append(out, kv)
		}
	}
	return out
}

// ReadRegularFile safely reads a non-blocking regular file of at most 1 MiB.
func ReadRegularFile(path string) ([]byte, error) {
	return readConfigFile(path)
}
