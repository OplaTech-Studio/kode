package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultMCPTimeout bounds one MCP initialize, tools/list, or tools/call exchange.
	DefaultMCPTimeout = Duration(30 * time.Second)

	maxMCPSlugBytes = 64
	// maxMCPToolNameBytes is the longest tool name model APIs accept
	// (OpenAI: ^[a-zA-Z0-9_-]{1,64}$); a longer mcp__<server>__<tool> would
	// make every request of the session fail.
	maxMCPToolNameBytes = 64
	maxMCPArgs          = 128
	maxMCPEnvKeys       = 32

	// mcpTrustFileName is the file, in the project state dir and in the user's
	// kode home, that holds the trust of MCP servers.
	mcpTrustFileName = "mcp-trust.yaml"
)

// MCPConfig configures Model Context Protocol servers.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `yaml:"servers,omitempty"`
}

// IsEmpty reports whether no MCP servers are configured.
func (m MCPConfig) IsEmpty() bool {
	return len(m.Servers) == 0
}

// MCPServerConfig defines either a stdio MCP server (Command) or a Streamable
// HTTP MCP server (URL), never both.
type MCPServerConfig struct {
	Command   string            `yaml:"command,omitempty"`
	Args      []string          `yaml:"args,omitempty"`
	EnvKeys   []string          `yaml:"env_keys,omitempty"`
	URL       string            `yaml:"url,omitempty"`
	APIKeyEnv string            `yaml:"api_key_env,omitempty"`
	OAuth     MCPOAuthConfig    `yaml:"oauth,omitempty"`
	Enabled   *bool             `yaml:"enabled,omitempty"`
	Timeout   Duration          `yaml:"timeout,omitempty"`
	APIKey    Secret            `yaml:"-"`
	Env       map[string]Secret `yaml:"-"`
}

// MCPOAuthConfig is the application that kode signs in as, for a sign-in server
// that lets no client register itself.
type MCPOAuthConfig struct {
	ClientID string `yaml:"client_id,omitempty" json:"clientId,omitempty"`
	// CallbackPort is the port of the redirect address http://127.0.0.1:PORT/callback;
	// 0 takes any free one.
	CallbackPort int `yaml:"callback_port,omitempty" json:"callbackPort,omitempty"`
}

// IsEnabled reports whether the server is enabled (true when Enabled is nil).
func (s MCPServerConfig) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// IsStdio reports whether the server uses the stdio transport.
func (s MCPServerConfig) IsStdio() bool {
	return strings.TrimSpace(s.Command) != ""
}

// IsHTTP reports whether the server uses the Streamable HTTP transport.
func (s MCPServerConfig) IsHTTP() bool {
	return strings.TrimSpace(s.URL) != ""
}

// EffectiveTimeout returns the server's configured request timeout or DefaultMCPTimeout.
func (s MCPServerConfig) EffectiveTimeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout.Std()
	}
	return DefaultMCPTimeout.Std()
}

// ValidateMCPServerName enforces [a-zA-Z0-9_-]+ (1..64 bytes) without "__" or
// leading/trailing "_" so mcp__<server>__<tool> splits unambiguously.
func ValidateMCPServerName(name string) error {
	return validateMCPSlug("MCP server name", name)
}

// ValidateMCPToolSlug enforces [a-zA-Z0-9_-]+ (1..64 bytes) without "__" or
// leading/trailing "_" on a tool name advertised by an MCP server.
func ValidateMCPToolSlug(slug string) error {
	return validateMCPSlug("MCP tool name", slug)
}

func validateMCPSlug(kind, s string) error {
	if s == "" {
		return fmt.Errorf("%s must not be empty", kind)
	}
	if len(s) > maxMCPSlugBytes {
		return fmt.Errorf("%s %q exceeds %d bytes", kind, s, maxMCPSlugBytes)
	}
	if s[0] == '_' || s[len(s)-1] == '_' {
		return fmt.Errorf("%s %q must not start or end with '_'", kind, s)
	}
	if strings.Contains(s, "__") {
		return fmt.Errorf("%s %q must not contain \"__\"", kind, s)
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
		if !ok {
			return fmt.Errorf("%s %q must match [a-zA-Z0-9_-]+", kind, s)
		}
	}
	return nil
}

// FormatMCPToolName constructs the canonical mcp__<server>__<tool> identifier.
func FormatMCPToolName(server, tool string) (string, error) {
	if err := ValidateMCPServerName(server); err != nil {
		return "", err
	}
	if err := ValidateMCPToolSlug(tool); err != nil {
		return "", err
	}
	name := "mcp__" + server + "__" + tool
	if len(name) > maxMCPToolNameBytes {
		return "", fmt.Errorf("MCP tool name %q exceeds %d bytes; use a shorter server name", name, maxMCPToolNameBytes)
	}
	return name, nil
}

// ParseMCPToolName splits mcp__<server>__<tool> and validates both slugs.
func ParseMCPToolName(raw string) (server, tool string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("MCP tool name must not be empty")
	}
	if strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) || r == unicode.ReplacementChar
	}) {
		return "", "", errors.New("MCP tool name must not contain whitespace or control characters")
	}
	rest, ok := strings.CutPrefix(trimmed, "mcp__")
	if !ok {
		return "", "", fmt.Errorf("MCP tool name %q must start with \"mcp__\"", trimmed)
	}
	server, tool, ok = strings.Cut(rest, "__")
	if !ok {
		return "", "", fmt.Errorf("MCP tool name %q must have format mcp__<server>__<tool>", trimmed)
	}
	if err := ValidateMCPServerName(server); err != nil {
		return "", "", err
	}
	if err := ValidateMCPToolSlug(tool); err != nil {
		return "", "", err
	}
	return server, tool, nil
}

// NormalizeMCPToolName validates and canonicalizes an mcp__<server>__<tool> rule entry.
func NormalizeMCPToolName(raw string) (string, error) {
	server, tool, err := ParseMCPToolName(raw)
	if err != nil {
		return "", err
	}
	return "mcp__" + server + "__" + tool, nil
}

// ValidateMCPEnvKey validates an environment variable name declared in env_keys
// or api_key_env. System loader/shell hijack variables are always refused, and
// project-defined servers additionally cannot reference kode's own credentials.
func ValidateMCPEnvKey(key string, isProject bool, forbiddenProjectKeys map[string]bool) error {
	if key == "" {
		return errors.New("environment variable name must not be empty")
	}
	if len(key) > 128 {
		return fmt.Errorf("environment variable name %q exceeds 128 bytes", key)
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if (i == 0 && !isAlpha) || (i > 0 && !isAlpha && !isDigit) {
			return fmt.Errorf("environment variable name %q must match [A-Za-z_][A-Za-z0-9_]*", key)
		}
	}
	upper := strings.ToUpper(key)
	switch upper {
	case "PATH", "HOME", "TMPDIR", "KODE_SECRETS_FD", "BASH_ENV", "ENV", "ZDOTDIR",
		"IFS", "CDPATH", "GLOBIGNORE", "SHELLOPTS", "BASHOPTS":
		return fmt.Errorf("environment variable %q cannot be overridden by an MCP server", key)
	}
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return fmt.Errorf("dynamic linker variable %q is forbidden in MCP server config", key)
	}
	if isProject {
		if strings.HasPrefix(upper, "KODE_") || forbiddenProjectKeys[key] || forbiddenProjectKeys[upper] {
			return fmt.Errorf("project MCP server cannot access kode credential variable %q", key)
		}
	}
	return nil
}

func (c Config) forbiddenProjectMCPEnvKeys() map[string]bool {
	out := map[string]bool{
		"KODE_API_KEY":        true,
		"KODE_REMOTE_API_KEY": true,
		"KODE_SECRETS_FD":     true,
	}
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = true
			out[strings.ToUpper(k)] = true
		}
	}
	for _, p := range c.Providers {
		add(p.APIKeyEnv)
	}
	add(c.Remote.APIKeyEnv)
	add(c.Web.Search.APIKeyEnv)
	add(DefaultWebSearchKeyEnv(c.Web.Search.Provider))
	// Secrets kode keeps in ~/.kode/.env and the credentials of the user's
	// own MCP servers are not for a repository-defined server either.
	for _, k := range c.DotEnvKeys {
		add(k)
	}
	for _, srv := range c.MCP.Servers {
		add(srv.APIKeyEnv)
		for _, k := range srv.EnvKeys {
			add(k)
		}
	}
	return out
}

func validateMCPConfig(prefix string, m MCPConfig, isProject bool, forbiddenKeys map[string]bool) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		field := prefix + ".servers." + name
		if err := ValidateMCPServerName(name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
		srv := m.Servers[name]
		errs = append(errs, validateMCPServerConfig(field, srv, isProject, forbiddenKeys)...)
	}
	return errs
}

func validateMCPServerConfig(field string, srv MCPServerConfig, isProject bool, forbiddenKeys map[string]bool) []error {
	var errs []error
	hasCmd := strings.TrimSpace(srv.Command) != ""
	hasURL := strings.TrimSpace(srv.URL) != ""

	switch {
	case hasCmd && hasURL:
		errs = append(errs, fmt.Errorf("%s: set either command (stdio) or url (Streamable HTTP), never both", field))
		return errs
	case !hasCmd && !hasURL:
		errs = append(errs, fmt.Errorf("%s: either command (stdio) or url (Streamable HTTP) is required", field))
		return errs
	}

	if srv.Timeout < 0 {
		errs = append(errs, fmt.Errorf("%s.timeout must be >= 0", field))
	}

	if hasCmd {
		if strings.ContainsRune(srv.Command, 0) {
			errs = append(errs, fmt.Errorf("%s.command must not contain NUL bytes", field))
		}
		if strings.TrimSpace(srv.APIKeyEnv) != "" {
			errs = append(errs, fmt.Errorf("%s.api_key_env is only valid for HTTP MCP servers (use env_keys for stdio)", field))
		}
		if srv.OAuth != (MCPOAuthConfig{}) {
			errs = append(errs, fmt.Errorf("%s.oauth is only valid for HTTP MCP servers", field))
		}
		if len(srv.Args) > maxMCPArgs {
			errs = append(errs, fmt.Errorf("%s.args exceeds maximum of %d arguments", field, maxMCPArgs))
		}
		for i, a := range srv.Args {
			if strings.ContainsRune(a, 0) {
				errs = append(errs, fmt.Errorf("%s.args[%d] must not contain NUL bytes", field, i))
			}
		}
		if len(srv.EnvKeys) > maxMCPEnvKeys {
			errs = append(errs, fmt.Errorf("%s.env_keys exceeds maximum of %d variables", field, maxMCPEnvKeys))
		}
		seen := make(map[string]bool, len(srv.EnvKeys))
		for i, k := range srv.EnvKeys {
			trimmed := strings.TrimSpace(k)
			if err := ValidateMCPEnvKey(trimmed, isProject, forbiddenKeys); err != nil {
				errs = append(errs, fmt.Errorf("%s.env_keys[%d]: %w", field, i, err))
				continue
			}
			if seen[trimmed] {
				errs = append(errs, fmt.Errorf("%s.env_keys[%d]: duplicate variable %q", field, i, trimmed))
			}
			seen[trimmed] = true
		}
		return errs
	}

	return append(errs, validateMCPHTTPServer(field, srv, isProject, forbiddenKeys)...)
}

func validateMCPHTTPServer(field string, srv MCPServerConfig, isProject bool, forbiddenKeys map[string]bool) []error {
	var errs []error
	if len(srv.Args) > 0 {
		errs = append(errs, fmt.Errorf("%s.args is only valid for stdio MCP servers", field))
	}
	if len(srv.EnvKeys) > 0 {
		errs = append(errs, fmt.Errorf("%s.env_keys is only valid for stdio MCP servers (use api_key_env for HTTP)", field))
	}
	if srv.OAuth != (MCPOAuthConfig{}) && strings.TrimSpace(srv.APIKeyEnv) != "" {
		errs = append(errs, fmt.Errorf("%s: set either api_key_env or oauth, never both", field))
	}
	if srv.OAuth.CallbackPort < 0 || srv.OAuth.CallbackPort > 65535 {
		errs = append(errs, fmt.Errorf("%s.oauth.callback_port must be between 0 and 65535", field))
	}
	rawURL := strings.TrimSpace(srv.URL)
	if err := CheckBaseURL(rawURL); err != nil {
		errs = append(errs, fmt.Errorf("%s.url: %w", field, err))
	}
	if u, err := url.Parse(rawURL); err == nil && u.User != nil {
		errs = append(errs, fmt.Errorf("%s.url must not contain embedded credentials; use api_key_env", field))
	}
	if keyEnv := strings.TrimSpace(srv.APIKeyEnv); keyEnv != "" {
		if err := ValidateMCPEnvKey(keyEnv, isProject, forbiddenKeys); err != nil {
			errs = append(errs, fmt.Errorf("%s.api_key_env: %w", field, err))
		}
	}
	return errs
}

func resolveMCPConfigSecrets(m *MCPConfig, getEnv func(string) (string, bool)) {
	if len(m.Servers) == 0 {
		return
	}
	for name, srv := range m.Servers {
		srv.Command = strings.TrimSpace(srv.Command)
		srv.URL = strings.TrimSpace(srv.URL)
		srv.APIKeyEnv = strings.TrimSpace(srv.APIKeyEnv)
		if srv.Timeout == 0 {
			srv.Timeout = DefaultMCPTimeout
		}
		if srv.APIKeyEnv != "" {
			if val, ok := getEnv(srv.APIKeyEnv); ok {
				srv.APIKey = NewSecret(val)
			}
		}
		if len(srv.EnvKeys) > 0 {
			normKeys := make([]string, len(srv.EnvKeys))
			envMap := make(map[string]Secret, len(srv.EnvKeys))
			for i, k := range srv.EnvKeys {
				tk := strings.TrimSpace(k)
				normKeys[i] = tk
				if val, ok := getEnv(tk); ok {
					envMap[tk] = NewSecret(val)
				}
			}
			srv.EnvKeys = normKeys
			if len(envMap) > 0 {
				srv.Env = envMap
			}
		}
		m.Servers[name] = srv
	}
}

type mcpJSONWireServer struct {
	// Type is the transport name other MCP clients write into .mcp.json; it
	// must agree with command (stdio) or url (http).
	Type      string   `json:"type,omitempty"`
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	EnvKeys   []string `json:"env_keys,omitempty"`
	URL       string   `json:"url,omitempty"`
	APIKeyEnv string   `json:"api_key_env,omitempty"`
	// OAuth has the names other clients use for its members.
	OAuth   MCPOAuthConfig `json:"oauth,omitzero"`
	Enabled *bool          `json:"enabled,omitempty"`
	Timeout string         `json:"timeout,omitempty"`
}

type mcpJSONWireDoc struct {
	MCPServers map[string]mcpJSONWireServer `json:"mcpServers"`
}

// ParseAndResolveProjectMCPJSON strictly decodes and validates a repository's
// .mcp.json payload (DisallowUnknownFields, <= 1 MiB) and resolves any allowed
// env_keys or api_key_env through internal/config.
func ParseAndResolveProjectMCPJSON(raw []byte, cfg Config) (map[string]MCPServerConfig, error) {
	if len(raw) > maxConfigFileBytes {
		return nil, fmt.Errorf(".mcp.json exceeds %d bytes", maxConfigFileBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New(".mcp.json is empty")
	}

	var doc mcpJSONWireDoc
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode .mcp.json: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("decode .mcp.json: unexpected trailing JSON tokens")
	}
	if doc.MCPServers == nil {
		return nil, errors.New("decode .mcp.json: missing \"mcpServers\" object")
	}

	out := make(map[string]MCPServerConfig, len(doc.MCPServers))
	for name, ws := range doc.MCPServers {
		switch strings.ToLower(strings.TrimSpace(ws.Type)) {
		case "":
		case "stdio":
			if strings.TrimSpace(ws.Command) == "" {
				return nil, fmt.Errorf(".mcp.json mcpServers.%s: type stdio needs command", name)
			}
		case "http", "streamable-http", "streamable_http":
			if strings.TrimSpace(ws.URL) == "" {
				return nil, fmt.Errorf(".mcp.json mcpServers.%s: type %s needs url", name, ws.Type)
			}
		default:
			return nil, fmt.Errorf(".mcp.json mcpServers.%s: unsupported type %q (stdio or http)", name, ws.Type)
		}
		var dur Duration
		if strings.TrimSpace(ws.Timeout) != "" {
			parsed, err := time.ParseDuration(strings.TrimSpace(ws.Timeout))
			if err != nil {
				return nil, fmt.Errorf(".mcp.json mcpServers.%s.timeout: %w", name, err)
			}
			dur = Duration(parsed)
		}
		out[name] = MCPServerConfig{
			Command:   ws.Command,
			Args:      slices.Clone(ws.Args),
			EnvKeys:   slices.Clone(ws.EnvKeys),
			URL:       ws.URL,
			APIKeyEnv: ws.APIKeyEnv,
			OAuth:     ws.OAuth,
			Enabled:   ws.Enabled,
			Timeout:   dur,
		}
	}

	mc := MCPConfig{Servers: out}
	if errs := validateMCPConfig(".mcp.json", mc, true, cfg.forbiddenProjectMCPEnvKeys()); len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	resolveMCPConfigSecrets(&mc, cfg.lookupEnvForMCP)
	return mc.Servers, nil
}

func (c Config) lookupEnvForMCP(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	if c.envLookup != nil {
		if v, ok := c.envLookup(key); ok {
			return v, true
		}
	} else if v, ok := os.LookupEnv(key); ok {
		return v, true
	}
	if c.dotEnvValues != nil {
		if s, ok := c.dotEnvValues[key]; ok {
			return s.Value(), true
		}
	}
	return "", false
}

// MCPServerEnv builds the scrubbed process environment for a stdio MCP server:
// MinimalChildEnv() (with TMPDIR set to sandboxTmpDir when non-empty) plus ONLY
// the server's explicitly declared env_keys.
func MCPServerEnv(srv MCPServerConfig, sandboxTmpDir string) []string {
	base := MinimalChildEnv()
	overrides := make(map[string]string, len(srv.EnvKeys)+1)
	if strings.TrimSpace(sandboxTmpDir) != "" {
		overrides["TMPDIR"] = sandboxTmpDir
	}
	for _, k := range srv.EnvKeys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if sec, ok := srv.Env[k]; ok {
			overrides[k] = sec.Value()
		} else if val, exists := os.LookupEnv(k); exists {
			overrides[k] = val
		}
	}

	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		k, _, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		if ov, ok := overrides[k]; ok {
			out = append(out, k+"="+ov)
			seen[k] = true
			continue
		}
		out = append(out, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(overrides)) {
		if !seen[k] {
			out = append(out, k+"="+overrides[k])
		}
	}
	return out
}

type mcpServerDigestDoc struct {
	Name      string         `json:"name"`
	Command   string         `json:"command,omitempty"`
	Args      []string       `json:"args,omitempty"`
	EnvKeys   []string       `json:"env_keys,omitempty"`
	URL       string         `json:"url,omitempty"`
	APIKeyEnv string         `json:"api_key_env,omitempty"`
	OAuth     MCPOAuthConfig `json:"oauth,omitzero"`
}

// MCPServerDefinitionDigest computes a canonical SHA-256 hex digest of a server's
// definition so any change to command, args, env_keys, url, api_key_env, or oauth
// invalidates prior trust.
func MCPServerDefinitionDigest(name string, srv MCPServerConfig) string {
	envKeys := make([]string, 0, len(srv.EnvKeys))
	for _, k := range srv.EnvKeys {
		if tk := strings.TrimSpace(k); tk != "" {
			envKeys = append(envKeys, tk)
		}
	}
	slices.Sort(envKeys)
	doc := mcpServerDigestDoc{
		Name:      strings.TrimSpace(name),
		Command:   strings.TrimSpace(srv.Command),
		Args:      slices.Clone(srv.Args),
		EnvKeys:   envKeys,
		URL:       strings.TrimSpace(srv.URL),
		APIKeyEnv: strings.TrimSpace(srv.APIKeyEnv),
		OAuth:     srv.OAuth,
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// MCPTrustFile stores folder trust and per-server definition + tool-list digests
// in <ProjectStateDir>/mcp-trust.yaml (0600) or <HomeDir>/mcp-trust.yaml (0600).
type MCPTrustFile struct {
	ProjectTrusted bool                      `yaml:"project_trusted"`
	Servers        map[string]MCPServerTrust `yaml:"servers,omitempty"`
}

// MCPServerTrust records user approval and pinned SHA-256 digests for one MCP server.
type MCPServerTrust struct {
	Trusted          bool   `yaml:"trusted"`
	DefinitionSHA256 string `yaml:"definition_sha256,omitempty"`
	ToolsSHA256      string `yaml:"tools_sha256,omitempty"`
	Enabled          *bool  `yaml:"enabled,omitempty"`
}

// MCPTrustPath returns <ProjectStateDir>/mcp-trust.yaml, or "" without a state dir.
func MCPTrustPath(ws WorkspacePaths) string {
	if dir := strings.TrimSpace(ws.ProjectStateDir); dir != "" {
		return filepath.Join(dir, mcpTrustFileName)
	}
	if tf := strings.TrimSpace(ws.TrustFilePath); tf != "" {
		return filepath.Join(filepath.Dir(tf), mcpTrustFileName)
	}
	return ""
}

// GlobalMCPTrustPath returns <HomeDir>/mcp-trust.yaml, where global MCP server
// tool-list digests are pinned across sessions.
func GlobalMCPTrustPath(ws WorkspacePaths) string {
	if home := strings.TrimSpace(ws.HomeDir); home != "" {
		return filepath.Join(home, mcpTrustFileName)
	}
	return ""
}

// LoadMCPTrust reads path (regular file <= 1 MiB, KnownFields=true). A missing
// or empty file returns an empty MCPTrustFile.
func LoadMCPTrust(path string) (MCPTrustFile, error) {
	if strings.TrimSpace(path) == "" {
		return MCPTrustFile{}, nil
	}
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return MCPTrustFile{}, nil
		}
		return MCPTrustFile{}, fmt.Errorf("read MCP trust file %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return MCPTrustFile{}, nil
	}
	var tf MCPTrustFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&tf); err != nil {
		return MCPTrustFile{}, fmt.Errorf("decode MCP trust file %s: %w", path, err)
	}
	return tf, nil
}

// SaveMCPTrust atomically writes path with mode 0600 inside a 0700 parent dir.
func SaveMCPTrust(path string, tf MCPTrustFile) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("MCP trust path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create MCP trust dir: %w", err)
	}
	encoded, err := yaml.Marshal(tf)
	if err != nil {
		return fmt.Errorf("marshal MCP trust file: %w", err)
	}
	return AtomicWriteFile(path, encoded, 0o600)
}

// SaveGlobalMCPEnabled updates mcp.servers.<serverName>.enabled in the user's
// ~/.kode/config.yaml when the file exists and defines serverName.
func SaveGlobalMCPEnabled(path, serverName string, enabled bool) (saved bool, err error) {
	if strings.TrimSpace(path) == "" {
		return false, nil
	}
	if err := ValidateMCPServerName(serverName); err != nil {
		return false, err
	}
	return editConfigRoot(path, "updating mcp.servers."+serverName+".enabled", func(root *yaml.Node, old Config) error {
		if _, ok := old.MCP.Servers[serverName]; !ok {
			return fmt.Errorf("MCP server %q is not defined in %s", serverName, path)
		}
		mcpSec, err := mappingSection(root, "mcp", path)
		if err != nil {
			return err
		}
		serversSec, err := mappingSection(mcpSec, "servers", path)
		if err != nil {
			return err
		}
		srvSec, err := mappingSection(serversSec, serverName, path)
		if err != nil {
			return err
		}
		setScalar(srvSec, "enabled", "!!bool", strconv.FormatBool(enabled))
		return nil
	}, nil)
}
