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

// hookDigestEntry lists every field that changes what a post-edit hook executes.
// JSON encodes each string with its own quotes and escapes, so no two different
// hook lists encode to the same bytes (unlike joining fields with a separator).
type hookDigestEntry struct {
	Name    string   `json:"name"`
	Glob    string   `json:"glob"`
	Command []string `json:"command"`
	Timeout int64    `json:"timeout_ns"`
}

type lifecycleDigestEntry struct {
	Name    string   `json:"name"`
	Matcher string   `json:"matcher"`
	Command []string `json:"command"`
	Timeout int64    `json:"timeout_ns"`
}

type lifecycleEventDigest struct {
	Event string                 `json:"event"`
	Hooks []lifecycleDigestEntry `json:"hooks"`
}

type hooksConfigDigestDoc struct {
	PostEdit []hookDigestEntry      `json:"post_edit,omitempty"`
	Events   []lifecycleEventDigest `json:"events"`
}

// HooksDigest computes a SHA-256 hex digest over the canonical JSON encoding of
// all project hooks (post_edit and lifecycle events) so any edit to a project's
// .kode.yaml hooks section invalidates prior approval. Projects that define
// only post_edit keep the legacy array encoding (which begins with '[', whereas
// hooksConfigDigestDoc begins with '{', so the two encodings never collide).
func HooksDigest(hooks HooksConfig) string {
	if hooks.IsEmpty() {
		return ""
	}
	entries := make([]hookDigestEntry, len(hooks.PostEdit))
	for i, item := range hooks.PostEdit {
		entries[i] = hookDigestEntry{Name: item.Name, Glob: item.Glob, Command: item.Command, Timeout: int64(item.Timeout)}
	}

	var encoded []byte
	var err error
	if !hooks.HasLifecycleHooks() {
		encoded, err = json.Marshal(entries)
	} else {
		doc := hooksConfigDigestDoc{
			PostEdit: entries,
			Events:   make([]lifecycleEventDigest, 0, len(AllHookEvents)),
		}
		for _, ev := range AllHookEvents {
			list := hooks.ForEvent(ev)
			if len(list) == 0 {
				continue
			}
			evEntries := make([]lifecycleDigestEntry, len(list))
			for i, item := range list {
				evEntries[i] = lifecycleDigestEntry{
					Name:    item.Name,
					Matcher: item.Matcher,
					Command: item.Command,
					Timeout: int64(item.Timeout),
				}
			}
			doc.Events = append(doc.Events, lifecycleEventDigest{
				Event: string(ev),
				Hooks: evEntries,
			})
		}
		encoded, err = json.Marshal(doc)
	}
	if err != nil {
		// Unreachable for strings and ints; an empty digest never matches a saved one.
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// HookScriptDigest is the content SHA-256 of a file inside the worktree that a
// project hook command names (for example ./scripts/check.sh).
type HookScriptDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// ProjectHooksTrustDigest extends HooksDigest with the content digests of the
// hook scripts inside the worktree, so editing a script asks for trust again.
// Without scripts it equals HooksDigest, so existing trust records stay valid.
func ProjectHooksTrustDigest(hooks HooksConfig, scripts []HookScriptDigest) string {
	base := HooksDigest(hooks)
	if base == "" || len(scripts) == 0 {
		return base
	}
	sorted := slices.Clone(scripts)
	slices.SortFunc(sorted, func(a, b HookScriptDigest) int { return strings.Compare(a.Path, b.Path) })
	encoded, err := json.Marshal(struct {
		Hooks   string             `json:"hooks"`
		Scripts []HookScriptDigest `json:"scripts"`
	}{Hooks: base, Scripts: sorted})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// IsProjectHooksTrusted reports whether trustFilePath records user approval matching
// the exact SHA-256 digest of hooks and the hook scripts they run.
func IsProjectHooksTrusted(trustFilePath string, hooks HooksConfig, scripts ...HookScriptDigest) (bool, error) {
	if hooks.IsEmpty() {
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
	want := ProjectHooksTrustDigest(hooks, scripts)
	return subtle.ConstantTimeCompare([]byte(rec.HooksSHA256), []byte(want)) == 1, nil
}

// SaveProjectHooksTrust atomically writes trustFilePath (0600) recording approval
// for the exact SHA-256 digest of hooks and the hook scripts they run.
func SaveProjectHooksTrust(trustFilePath string, hooks HooksConfig, scripts ...HookScriptDigest) error {
	return writeTrustFile(trustFilePath, trustRecord{
		Trusted:     true,
		HooksSHA256: ProjectHooksTrustDigest(hooks, scripts),
	})
}

// plainTrustRecord is a yes that covers everything of its kind.
type plainTrustRecord struct {
	Trusted bool `yaml:"trusted"`
}

func isPlainlyTrusted(path, what string) (bool, error) {
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read %s trust file %s: %w", what, path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	var rec plainTrustRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return false, fmt.Errorf("decode %s trust file %s: %w", what, path, err)
	}
	return rec.Trusted, nil
}

func workspaceTrustPath(ws WorkspacePaths) string {
	return filepath.Join(ws.ProjectStateDir, "workspace-trust.yaml")
}

// IsWorkspaceTrusted reports whether the user lets background sessions work in
// this project, where nobody watches what its files make them do. What else needs
// trust in a project, such as its hooks, is asked for all the same.
func IsWorkspaceTrusted(ws WorkspacePaths) (bool, error) {
	return isPlainlyTrusted(workspaceTrustPath(ws), "workspace")
}

// SaveWorkspaceTrust records that the user trusts this project so.
func SaveWorkspaceTrust(ws WorkspacePaths) error {
	return writeTrustFile(workspaceTrustPath(ws), plainTrustRecord{Trusted: true})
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
	return isPlainlyTrusted(path, "language server")
}

// SaveLanguageServersTrust atomically writes path (0600) recording that the
// user trusts this project to run language servers.
func SaveLanguageServersTrust(path string) error {
	return writeTrustFile(path, plainTrustRecord{Trusted: true})
}

// DebugAdapterTrust pins user approval for debugging a specific worktree with
// an exact resolved adapter binary path and binary SHA-256 digest.
type DebugAdapterTrust struct {
	WorktreeRoot string `yaml:"worktree_root"`
	BinaryPath   string `yaml:"binary_path"`
	BinarySHA256 string `yaml:"binary_sha256"`
}

type debugTrustRecord struct {
	Trusted  bool                `yaml:"trusted"`
	Adapters []DebugAdapterTrust `yaml:"adapters"`
}

// DebugTrustPath returns the project-state path where user approval for
// launching debug targets under a specific debug adapter binary is stored, or
// "" without a project state dir.
func DebugTrustPath(ws WorkspacePaths) string {
	if dir := strings.TrimSpace(ws.ProjectStateDir); dir != "" {
		return filepath.Join(dir, "debug-trust.yaml")
	}
	if tf := strings.TrimSpace(ws.TrustFilePath); tf != "" {
		return filepath.Join(filepath.Dir(tf), "debug-trust.yaml")
	}
	return ""
}

// IsDebugAdapterTrusted reports whether path records user approval matching the
// exact canonical worktreeRoot, resolved adapter binaryPath, and binarySHA256.
// Any change to the worktree, binary path, or binary contents returns false.
func IsDebugAdapterTrusted(path, worktreeRoot, binaryPath, binarySHA256 string) (bool, error) {
	wt := strings.TrimSpace(worktreeRoot)
	bin := strings.TrimSpace(binaryPath)
	sum := strings.ToLower(strings.TrimSpace(binarySHA256))
	if strings.TrimSpace(path) == "" || wt == "" || bin == "" || sum == "" {
		return false, nil
	}
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read debug trust file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	var rec debugTrustRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return false, fmt.Errorf("decode debug trust file %s: %w", path, err)
	}
	if !rec.Trusted {
		return false, nil
	}
	cleanWT := filepath.Clean(wt)
	cleanBin := filepath.Clean(bin)
	for _, entry := range rec.Adapters {
		if filepath.Clean(entry.WorktreeRoot) != cleanWT || filepath.Clean(entry.BinaryPath) != cleanBin {
			continue
		}
		saved := strings.ToLower(strings.TrimSpace(entry.BinarySHA256))
		if subtle.ConstantTimeCompare([]byte(saved), []byte(sum)) == 1 {
			return true, nil
		}
	}
	return false, nil
}

// SaveDebugAdapterTrust atomically writes path (0600) recording user approval
// for debugging worktreeRoot with the exact binaryPath and binarySHA256.
func SaveDebugAdapterTrust(path, worktreeRoot, binaryPath, binarySHA256 string) error {
	wt := strings.TrimSpace(worktreeRoot)
	bin := strings.TrimSpace(binaryPath)
	sum := strings.ToLower(strings.TrimSpace(binarySHA256))
	if strings.TrimSpace(path) == "" {
		return errors.New("debug trust path is empty")
	}
	if wt == "" || bin == "" || sum == "" {
		return errors.New("debug trust worktree, binary path, and sha256 are required")
	}
	cleanWT := filepath.Clean(wt)
	cleanBin := filepath.Clean(bin)

	unlock, err := LockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	var rec debugTrustRecord
	if raw, err := readConfigFile(path); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var existing debugTrustRecord
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if dec.Decode(&existing) == nil && existing.Trusted {
			rec = existing
		}
	}
	rec.Trusted = true
	updated := false
	for i := range rec.Adapters {
		if filepath.Clean(rec.Adapters[i].WorktreeRoot) == cleanWT && filepath.Clean(rec.Adapters[i].BinaryPath) == cleanBin {
			rec.Adapters[i].WorktreeRoot = cleanWT
			rec.Adapters[i].BinaryPath = cleanBin
			rec.Adapters[i].BinarySHA256 = sum
			updated = true
			break
		}
	}
	if !updated {
		rec.Adapters = append(rec.Adapters, DebugAdapterTrust{
			WorktreeRoot: cleanWT,
			BinaryPath:   cleanBin,
			BinarySHA256: sum,
		})
	}
	return writeTrustFile(path, rec)
}

// ProjectAgentDigestEntry identifies one repository agent definition file and
// its content SHA-256 hex digest for canonical project-agent trust hashing.
type ProjectAgentDigestEntry struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

type projectAgentsTrustRecord struct {
	Trusted      bool   `yaml:"trusted"`
	AgentsSHA256 string `yaml:"agents_sha256"`
}

// ProjectAgentsDigest computes a canonical SHA-256 hex digest over sorted
// repository .kode/agents/*.md entries so adding, removing, or modifying any
// project agent definition invalidates prior trust.
func ProjectAgentsDigest(entries []ProjectAgentDigestEntry) string {
	if len(entries) == 0 {
		return ""
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b ProjectAgentDigestEntry) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	encoded, err := json.Marshal(sorted)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// ProjectAgentsTrustPath returns the project-state path where approval for
// <repo>/.kode/agents/*.md is persisted, or "" without a project state dir.
func ProjectAgentsTrustPath(ws WorkspacePaths) string {
	if dir := strings.TrimSpace(ws.ProjectStateDir); dir != "" {
		return filepath.Join(dir, "agents-trust.yaml")
	}
	if tf := strings.TrimSpace(ws.TrustFilePath); tf != "" {
		return filepath.Join(filepath.Dir(tf), "agents-trust.yaml")
	}
	return ""
}

// ProjectAgentsTrustState checks whether path records user approval matching
// the exact SHA-256 digest of project agent files. modified is true when a
// prior trust record exists for a different digest.
func ProjectAgentsTrustState(path, digest string) (trusted bool, modified bool, err error) {
	if strings.TrimSpace(digest) == "" {
		return true, false, nil
	}
	if strings.TrimSpace(path) == "" {
		return false, false, nil
	}
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("read project agents trust file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, false, nil
	}
	var rec projectAgentsTrustRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return false, false, fmt.Errorf("decode project agents trust file %s: %w", path, err)
	}
	if !rec.Trusted {
		return false, false, nil
	}
	if subtle.ConstantTimeCompare([]byte(rec.AgentsSHA256), []byte(digest)) == 1 {
		return true, false, nil
	}
	return false, rec.AgentsSHA256 != "", nil
}

// SaveProjectAgentsTrust atomically writes path (0600) recording user approval
// for the exact SHA-256 digest of project agent definitions.
func SaveProjectAgentsTrust(path, digest string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("project agents trust path is empty")
	}
	if strings.TrimSpace(digest) == "" {
		return errors.New("project agents digest is empty")
	}
	return writeTrustFile(path, projectAgentsTrustRecord{
		Trusted:      true,
		AgentsSHA256: digest,
	})
}

// RevokeProjectAgentsTrust removes any saved project-agent trust decision at path.
func RevokeProjectAgentsTrust(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove project agents trust file: %w", err)
	}
	return nil
}

func writeTrustFile(path string, rec any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create trust dir: %w", err)
	}
	encoded, err := yaml.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal trust file: %w", err)
	}
	if err := AtomicWriteFile(path, encoded, 0o600); err != nil {
		return fmt.Errorf("write trust file: %w", err)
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
	for _, m := range []MCPConfig{cfg.MCP, cfg.ProjectMCP} {
		for _, srv := range m.Servers {
			if k := strings.TrimSpace(srv.APIKeyEnv); k != "" {
				blocked[k] = struct{}{}
			}
			for _, ek := range srv.EnvKeys {
				if k := strings.TrimSpace(ek); k != "" {
					blocked[k] = struct{}{}
				}
			}
		}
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
// defines) and by value (any variable holding one of the API keys kode uses,
// or a part of the AWS access key it signs with), so "! env" cannot put them
// into the model's context. GH_TOKEN, SSH_AUTH_SOCK, AWS_PROFILE and the rest
// stay.
func UserShellEnv(cfg Config) []string {
	return filterOwnSecrets(cfg, os.Environ())
}

func filterOwnSecrets(cfg Config, env []string) []string {
	blocked := map[string]bool{"KODE_API_KEY": true, "KODE_REMOTE_API_KEY": true}
	values := map[string]bool{}
	for _, p := range cfg.Providers {
		blocked[strings.TrimSpace(p.APIKeyEnv)] = true
		for _, s := range p.Secrets() {
			values[s.Value()] = true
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
	for _, m := range []MCPConfig{cfg.MCP, cfg.ProjectMCP} {
		for _, srv := range m.Servers {
			if k := strings.TrimSpace(srv.APIKeyEnv); k != "" {
				blocked[k] = true
			}
			if !srv.APIKey.IsEmpty() {
				values[srv.APIKey.Value()] = true
			}
			for _, ek := range srv.EnvKeys {
				if k := strings.TrimSpace(ek); k != "" {
					blocked[k] = true
				}
			}
			for _, sec := range srv.Env {
				if !sec.IsEmpty() {
					values[sec.Value()] = true
				}
			}
		}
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
// for itself (clipboard readers, headless browser) needs: PATH, HOME, user,
// locale and display.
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

// PathDirs returns the absolute directories listed in PATH, dropping empty and
// relative entries so "." or "./bin" in PATH is never searched.
func PathDirs() []string {
	raw := os.Getenv("PATH")
	if raw == "" {
		return nil
	}
	var out []string
	for _, dir := range filepath.SplitList(raw) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		out = append(out, filepath.Clean(dir))
	}
	return out
}

// ReadRegularFile safely reads a non-blocking regular file of at most 1 MiB.
func ReadRegularFile(path string) ([]byte, error) {
	return readConfigFile(path)
}
