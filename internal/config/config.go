package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap/zapcore"
	"gopkg.in/yaml.v3"
)

const redactedPlaceholder = "[REDACTED]"

const (
	defaultProviderTimeout = Duration(120 * time.Second)
	// defaultIdleTimeout is how long a stream may stay silent. Reasoning models
	// served without keepalive comments (OpenAI reasoning models at high effort)
	// can think for minutes before the first byte; Ctrl+C still ends a stuck
	// stream at once, so a long default costs little.
	defaultIdleTimeout = Duration(300 * time.Second)

	defaultSendReasoning      = "never"
	defaultMaxTurnInputTokens = 2_000_000
)

// Secret holds sensitive credentials so string formatting, JSON, and YAML
// serialization never expose the underlying value.
type Secret struct {
	val string
}

// NewSecret wraps a raw credential string.
func NewSecret(v string) Secret {
	return Secret{val: v}
}

func (s Secret) Value() string              { return s.val }
func (s Secret) IsEmpty() bool              { return s.val == "" }
func (Secret) String() string               { return redactedPlaceholder }
func (Secret) GoString() string             { return redactedPlaceholder }
func (Secret) MarshalText() ([]byte, error) { return []byte(redactedPlaceholder), nil }
func (Secret) MarshalYAML() (any, error)    { return redactedPlaceholder, nil }

// Duration wraps time.Duration so YAML strings like "120s" decode cleanly with KnownFields(true).
type Duration time.Duration

func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var raw string
	if err := value.Decode(&raw); err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Config is the root configuration for kode.
type Config struct {
	Providers   map[string]ProviderConfig `yaml:"providers"`
	Models      ModelsConfig              `yaml:"models"`
	Remote      RemoteConfig              `yaml:"remote"`
	Permissions PermissionsConfig         `yaml:"permissions"`
	// RepoPermissions are the ask and deny rules the project .kode.yaml
	// added to Permissions, kept apart so /permissions can show their source.
	RepoPermissions PermissionsConfig `yaml:"-"`
	Hooks           HooksConfig       `yaml:"hooks"`
	ProjectHooks    HooksConfig       `yaml:"-"`
	Skills          SkillsConfig      `yaml:"skills"`
	ProjectSkills   SkillsConfig      `yaml:"-"`
	Log             LogConfig         `yaml:"log"`
	Agent           AgentConfig       `yaml:"agent"`
	LSP             LSPConfig         `yaml:"lsp"`
	Memory          MemoryConfig      `yaml:"memory"`
	Web             WebConfig         `yaml:"web"`
	MCP             MCPConfig         `yaml:"mcp"`
	ProjectMCP      MCPConfig         `yaml:"-"`
	UI              UIConfig          `yaml:"ui"`
	NoColor         bool              `yaml:"-"`
	// Notices are one-line messages about settings Load ignored (for example a
	// project model rename outside models.choices), for the caller to show.
	Notices []string `yaml:"-"`
	// DotEnvKeys names the variables ~/.kode/.env defines: secrets kode
	// loaded for itself, kept out of the user's bash-mode commands.
	DotEnvKeys   []string          `yaml:"-"`
	dotEnvValues map[string]Secret `yaml:"-"`
	envLookup    EnvLookupFunc     `yaml:"-"`
}

// LSPConfig switches language servers on or off. It comes only from the global
// config: a project .kode.yaml cannot set it.
type LSPConfig struct {
	// Enabled (default true) lets kode start language servers on demand.
	Enabled bool `yaml:"enabled"`
}

// MemoryConfig controls how kode uses its memory graph. It comes only from the
// global config: a project .kode.yaml cannot set it.
type MemoryConfig struct {
	// AutoRecall (default true) searches memory with the first message of a
	// session and adds the matching facts after it, as a memory_search call.
	AutoRecall bool `yaml:"auto_recall"`
}

// WebConfig configures outbound web fetching and optional web search. It comes
// only from the global config: a project .kode.yaml cannot set it.
type WebConfig struct {
	// AllowPrivate (default false) permits web_fetch to reach loopback and
	// private-network addresses (still requiring https for non-loopback hosts).
	AllowPrivate bool            `yaml:"allow_private"`
	Search       WebSearchConfig `yaml:"search"`
}

// WebSearchConfig configures the opt-in web_search backend (searxng, brave, or tavily).
type WebSearchConfig struct {
	Provider  string `yaml:"provider"`
	URL       string `yaml:"url"`
	APIKeyEnv string `yaml:"api_key_env"`
	APIKey    Secret `yaml:"-"`
}

// Enabled reports whether a web search provider is configured.
func (w WebSearchConfig) Enabled() bool {
	return strings.TrimSpace(w.Provider) != ""
}

// DefaultWebSearchKeyEnv returns the default environment variable name holding
// the API key for provider, or "" when none applies.
func DefaultWebSearchKeyEnv(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "brave":
		return "BRAVE_SEARCH_API_KEY"
	case "tavily":
		return "TAVILY_API_KEY"
	default:
		return ""
	}
}

// DefaultWebSearchURL returns the default API endpoint for provider, or ""
// when the user must supply url (such as self-hosted searxng).
func DefaultWebSearchURL(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "brave":
		return "https://api.search.brave.com/res/v1/web/search"
	case "tavily":
		return "https://api.tavily.com/search"
	default:
		return ""
	}
}

// ProviderConfig configures an OpenAI-compatible HTTP endpoint.
type ProviderConfig struct {
	BaseURL     string   `yaml:"base_url"`
	APIKeyEnv   string   `yaml:"api_key_env"`
	CacheMode   string   `yaml:"cache_mode"`
	Timeout     Duration `yaml:"timeout"`
	IdleTimeout Duration `yaml:"idle_timeout"`
	// SendReasoning is "never" (default) or "always": whether reasoning_content
	// is sent back on assistant messages. Never is safe for providers that
	// reject it in input (DeepSeek in some modes); thinking models that need
	// it within a tool loop (Kimi, Qwen3-Thinking) take always. A fixed choice
	// keeps every sent message byte-stable for the prompt cache.
	SendReasoning string `yaml:"send_reasoning"`
	APIKey        Secret `yaml:"-"`
	// KeyFromEnv is set when APIKey came from the process environment rather
	// than ~/.kode/.env, which /provider reports and cannot change.
	KeyFromEnv bool `yaml:"-"`
}

// AgentConfig holds limits of the agent loop.
type AgentConfig struct {
	// MaxTurnInputTokens ends a turn once its steps have sent this many input
	// tokens in total, so a runaway tool loop cannot spend without bound.
	MaxTurnInputTokens int `yaml:"max_turn_input_tokens"`
	// WorktreeBaseRef is where a task sub-agent's git worktree branches from:
	// "default" (the remote's default branch, falling back to HEAD) or "head"
	// (the current local HEAD). Empty means "default".
	WorktreeBaseRef string `yaml:"worktree_base_ref"`
}

// ModelsConfig binds logical agent roles to concrete provider models.
type ModelsConfig struct {
	Main      ModelSpec `yaml:"main"`
	Fast      ModelSpec `yaml:"fast"`
	Compact   ModelSpec `yaml:"compact"`
	Embedding ModelSpec `yaml:"embedding"`
	// Choices are the models /model offers, each with its own context window,
	// pricing and reasoning levels, so switching keeps budgets and /cost right.
	// Only the global config may list them.
	Choices []ModelSpec `yaml:"choices"`
}

// ModelSpec identifies a model on a named provider and its context/pricing metadata.
type ModelSpec struct {
	Provider      string       `yaml:"provider"`
	Model         string       `yaml:"model"`
	ContextWindow int          `yaml:"context_window"`
	Pricing       ModelPricing `yaml:"pricing"`
	// ReasoningEffort is sent as reasoning_effort when set (minimal, low,
	// medium or high); empty leaves the provider's default.
	ReasoningEffort string `yaml:"reasoning_effort"`
	// Efforts lists the reasoning levels /model offers for this model; empty
	// means the model has none to choose.
	Efforts []string `yaml:"efforts"`
	// Vision marks a model that accepts images in user messages. Only
	// models.main and models.choices may set it; kode refuses to send an
	// image to a model without it.
	Vision bool `yaml:"vision"`
}

// ReasoningEfforts are the reasoning_effort values kode sends.
var ReasoningEfforts = []string{"minimal", "low", "medium", "high"}

// FindChoice returns the configured choice named model (any case).
func (m ModelsConfig) FindChoice(model string) (ModelSpec, bool) {
	for _, c := range m.Choices {
		if strings.EqualFold(c.Model, strings.TrimSpace(model)) {
			return c, true
		}
	}
	return ModelSpec{}, false
}

// ModelPricing defines optional USD rates per 1M tokens for /cost accounting.
type ModelPricing struct {
	InputPer1M  float64 `yaml:"input_per_1m"`
	CachedPer1M float64 `yaml:"cached_per_1m"`
	OutputPer1M float64 `yaml:"output_per_1m"`
}

// RemoteConfig configures the optional kode server that holds memory facts and
// the code index. Mode "local" never contacts it. Mode "sync" keeps the local
// SQLite state as the source of truth and syncs it with the server, so kode
// keeps working offline and catches up when the server is reachable again.
type RemoteConfig struct {
	Mode        string   `yaml:"mode"`
	URL         string   `yaml:"url"`
	APIKeyEnv   string   `yaml:"api_key_env"`
	SyncTimeout Duration `yaml:"sync_timeout"`
	// SearchTimeout bounds one /code/search: the server embeds the query
	// before it searches, which takes longer than a sync round trip.
	SearchTimeout Duration `yaml:"search_timeout"`
	APIKey        Secret   `yaml:"-"`
}

// PermissionsConfig defines shell rules, web domain rules, MCP tool rules, denied file paths, and default approval mode.
type PermissionsConfig struct {
	DefaultMode   string   `yaml:"default_mode"`
	AllowCommands []string `yaml:"allow_commands"`
	AskCommands   []string `yaml:"ask_commands"`
	DenyCommands  []string `yaml:"deny_commands"`
	AllowDomains  []string `yaml:"allow_domains"`
	DenyDomains   []string `yaml:"deny_domains"`
	AllowMCPTools []string `yaml:"allow_mcp_tools,omitempty"`
	DenyMCPTools  []string `yaml:"deny_mcp_tools,omitempty"`
	DenyPaths     []string `yaml:"deny_paths,omitempty"`
}

// HookEvent names one lifecycle hook event.
type HookEvent string

const (
	HookSessionStart     HookEvent = "SessionStart"
	HookUserPromptSubmit HookEvent = "UserPromptSubmit"
	HookPreToolUse       HookEvent = "PreToolUse"
	HookPostToolUse      HookEvent = "PostToolUse"
	HookStop             HookEvent = "Stop"
	HookSubagentStop     HookEvent = "SubagentStop"
	HookPreCompact       HookEvent = "PreCompact"
	HookNotification     HookEvent = "Notification"

	// DefaultLifecycleHookTimeout bounds one lifecycle hook run when timeout is unset.
	DefaultLifecycleHookTimeout = Duration(30 * time.Second)
)

// AllHookEvents lists the lifecycle hook events in canonical order.
var AllHookEvents = []HookEvent{
	HookSessionStart,
	HookUserPromptSubmit,
	HookPreToolUse,
	HookPostToolUse,
	HookStop,
	HookSubagentStop,
	HookPreCompact,
	HookNotification,
}

// LifecycleHook runs on a lifecycle event when Matcher (empty or RE2 regexp) matches.
type LifecycleHook struct {
	Name    string   `yaml:"name,omitempty"`
	Matcher string   `yaml:"matcher,omitempty"`
	Command []string `yaml:"command"`
	Timeout Duration `yaml:"timeout,omitempty"`
}

// HooksConfig configures kode's YAML post-edit and lifecycle hook pipelines.
type HooksConfig struct {
	PostEdit         []PostEditHook  `yaml:"post_edit,omitempty"`
	SessionStart     []LifecycleHook `yaml:"SessionStart,omitempty"`
	UserPromptSubmit []LifecycleHook `yaml:"UserPromptSubmit,omitempty"`
	PreToolUse       []LifecycleHook `yaml:"PreToolUse,omitempty"`
	PostToolUse      []LifecycleHook `yaml:"PostToolUse,omitempty"`
	Stop             []LifecycleHook `yaml:"Stop,omitempty"`
	SubagentStop     []LifecycleHook `yaml:"SubagentStop,omitempty"`
	PreCompact       []LifecycleHook `yaml:"PreCompact,omitempty"`
	Notification     []LifecycleHook `yaml:"Notification,omitempty"`
}

// IsEmpty reports whether neither post_edit nor any lifecycle event defines a hook.
func (h HooksConfig) IsEmpty() bool {
	return len(h.PostEdit) == 0 && !h.HasLifecycleHooks()
}

// HasLifecycleHooks reports whether any of the 8 lifecycle events defines a hook.
func (h HooksConfig) HasLifecycleHooks() bool {
	for _, ev := range AllHookEvents {
		if len(h.ForEvent(ev)) > 0 {
			return true
		}
	}
	return false
}

// ForEvent returns the configured lifecycle hooks for ev.
func (h HooksConfig) ForEvent(ev HookEvent) []LifecycleHook {
	switch ev {
	case HookSessionStart:
		return h.SessionStart
	case HookUserPromptSubmit:
		return h.UserPromptSubmit
	case HookPreToolUse:
		return h.PreToolUse
	case HookPostToolUse:
		return h.PostToolUse
	case HookStop:
		return h.Stop
	case HookSubagentStop:
		return h.SubagentStop
	case HookPreCompact:
		return h.PreCompact
	case HookNotification:
		return h.Notification
	default:
		return nil
	}
}

func (h *HooksConfig) slotForEvent(ev HookEvent) *[]LifecycleHook {
	switch ev {
	case HookSessionStart:
		return &h.SessionStart
	case HookUserPromptSubmit:
		return &h.UserPromptSubmit
	case HookPreToolUse:
		return &h.PreToolUse
	case HookPostToolUse:
		return &h.PostToolUse
	case HookStop:
		return &h.Stop
	case HookSubagentStop:
		return &h.SubagentStop
	case HookPreCompact:
		return &h.PreCompact
	case HookNotification:
		return &h.Notification
	default:
		return nil
	}
}

// AppendFrom appends every hook list of other onto h.
func (h *HooksConfig) AppendFrom(other HooksConfig) {
	h.PostEdit = append(h.PostEdit, other.PostEdit...)
	for _, ev := range AllHookEvents {
		slot := h.slotForEvent(ev)
		*slot = append(*slot, other.ForEvent(ev)...)
	}
}

func canonicalHookEventKey(raw string) (HookEvent, bool) {
	switch raw {
	case "SessionStart", "session_start":
		return HookSessionStart, true
	case "UserPromptSubmit", "user_prompt_submit":
		return HookUserPromptSubmit, true
	case "PreToolUse", "pre_tool_use":
		return HookPreToolUse, true
	case "PostToolUse", "post_tool_use":
		return HookPostToolUse, true
	case "Stop", "stop":
		return HookStop, true
	case "SubagentStop", "subagent_stop":
		return HookSubagentStop, true
	case "PreCompact", "pre_compact":
		return HookPreCompact, true
	case "Notification", "notification":
		return HookNotification, true
	default:
		return "", false
	}
}

// UnmarshalYAML decodes hooks strictly (preserving KnownFields=true semantics on
// every nested hook entry) while accepting both PascalCase (hooks.SessionStart)
// and snake_case (hooks.session_start) event keys.
func (h *HooksConfig) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || (value.Kind == yaml.ScalarNode && value.Tag == "!!null") {
		*h = HooksConfig{}
		return nil
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: hooks must be a YAML mapping", value.Line)
	}

	var out HooksConfig
	seenPostEdit := false
	seenEvents := make(map[HookEvent]string, len(AllHookEvents))

	for i := 0; i+1 < len(value.Content); i += 2 {
		keyNode := value.Content[i]
		valNode := value.Content[i+1]
		key := keyNode.Value

		if key == "post_edit" {
			if seenPostEdit {
				return fmt.Errorf("line %d: duplicate hooks.post_edit key", keyNode.Line)
			}
			seenPostEdit = true
			items, err := decodeStrictYAMLSlice[PostEditHook](valNode)
			if err != nil {
				return fmt.Errorf("hooks.post_edit: %w", err)
			}
			out.PostEdit = items
			continue
		}

		ev, ok := canonicalHookEventKey(key)
		if !ok {
			return fmt.Errorf("line %d: field %s not found in type config.HooksConfig", keyNode.Line, key)
		}
		if prev, dup := seenEvents[ev]; dup {
			return fmt.Errorf("line %d: hooks.%s duplicates hooks.%s", keyNode.Line, key, prev)
		}
		seenEvents[ev] = key

		items, err := decodeStrictYAMLSlice[LifecycleHook](valNode)
		if err != nil {
			return fmt.Errorf("hooks.%s: %w", key, err)
		}
		*out.slotForEvent(ev) = items
	}

	*h = out
	return nil
}

func decodeStrictYAMLSlice[T any](node *yaml.Node) ([]T, error) {
	if node == nil || (node.Kind == yaml.ScalarNode && node.Tag == "!!null") {
		return nil, nil
	}
	raw, err := yaml.Marshal(node)
	if err != nil {
		return nil, err
	}
	var items []T
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&items); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	return items, nil
}

// PostEditHook runs after an approved file edit/write inside the per-path lock.
type PostEditHook struct {
	Name    string   `yaml:"name"`
	Glob    string   `yaml:"glob"`
	Command []string `yaml:"command"`
	Timeout Duration `yaml:"timeout"`
}

// SkillsConfig configures extra standalone SKILL.md directories.
type SkillsConfig struct {
	Dirs []string `yaml:"dirs"`
}

// LogConfig configures ~/.kode/logs/kode.log file logging.
type LogConfig struct {
	Level        string `yaml:"level"`
	MaxSizeBytes int64  `yaml:"max_size_bytes"`
}

// Terminal renderers for ui.tui.
const (
	TUIFullscreen = "fullscreen"
	TUIClassic    = "classic"
)

// UIConfig holds terminal display settings. Only ~/.kode/config.yaml sets it.
type UIConfig struct {
	// TUI picks the renderer of an interactive session on a terminal:
	// fullscreen (the default) or classic, the inline one. -p and output that
	// is not a terminal always use classic.
	TUI string `yaml:"tui"`
	// TUIEnv names the environment variable that forced TUI, if any.
	TUIEnv string `yaml:"-"`
}

// EnvLookupFunc abstracts os.LookupEnv for deterministic tests without process mutation.
type EnvLookupFunc func(key string) (string, bool)

type loadOptions struct {
	globalPath  string
	projectPath string
	dotEnvPath  string
	lookupEnv   EnvLookupFunc
}

// Option customizes Load behavior.
type Option func(*loadOptions)

// WithGlobalConfigPath sets the user's config.yaml path. A missing file means
// the defaults apply.
func WithGlobalConfigPath(path string) Option {
	return func(o *loadOptions) {
		o.globalPath = path
	}
}

// WithProjectConfigPath sets the optional project .kode.yaml overlay path. The
// file comes from the repository, so it may only set the fields in projectConfig.
func WithProjectConfigPath(path string) Option {
	return func(o *loadOptions) {
		o.projectPath = path
	}
}

// WithDotEnvPath sets an optional .env file path. Pass a user-owned file such as
// ~/.kode/.env, never a repository's .env: it can set KODE_BASE_URL.
func WithDotEnvPath(path string) Option {
	return func(o *loadOptions) {
		o.dotEnvPath = path
	}
}

// WithEnvLookup overrides os.LookupEnv.
func WithEnvLookup(fn EnvLookupFunc) Option {
	return func(o *loadOptions) {
		if fn != nil {
			o.lookupEnv = fn
		}
	}
}

// DefaultConfig returns baseline configuration values before YAML and env overlays.
func DefaultConfig() Config {
	return Config{
		Providers: map[string]ProviderConfig{
			"default": {
				BaseURL:       "https://api.openai.com/v1",
				APIKeyEnv:     "KODE_API_KEY",
				CacheMode:     "none",
				Timeout:       defaultProviderTimeout,
				IdleTimeout:   defaultIdleTimeout,
				SendReasoning: defaultSendReasoning,
			},
		},
		Models: ModelsConfig{
			Main: ModelSpec{
				Provider:      "default",
				Model:         "gpt-4.1",
				ContextWindow: 128000,
			},
			Fast: ModelSpec{
				Provider: "default",
			},
			Compact: ModelSpec{
				Provider: "default",
			},
			Embedding: ModelSpec{
				Provider: "default",
			},
		},
		Remote: RemoteConfig{
			Mode:          "local",
			APIKeyEnv:     "KODE_REMOTE_API_KEY",
			SyncTimeout:   Duration(3 * time.Second),
			SearchTimeout: Duration(10 * time.Second),
		},
		Permissions: PermissionsConfig{
			DefaultMode: "default",
		},
		Log: LogConfig{
			Level:        "info",
			MaxSizeBytes: 10 << 20, // 10 MiB
		},
		Agent: AgentConfig{
			MaxTurnInputTokens: defaultMaxTurnInputTokens,
		},
		LSP:    LSPConfig{Enabled: true},
		Memory: MemoryConfig{AutoRecall: true},
		UI:     UIConfig{TUI: TUIFullscreen},
	}
}

// Load merges defaults < global config.yaml < project .kode.yaml (restricted) < .env < OS env,
// decodes YAML strictly (KnownFields=true), resolves Secrets, and validates invariants.
func Load(opts ...Option) (Config, error) {
	o := loadOptions{
		lookupEnv: os.LookupEnv,
	}
	for _, opt := range opts {
		opt(&o)
	}

	cfg := DefaultConfig()

	if o.globalPath != "" {
		if err := overlayYAMLFile(o.globalPath, &cfg); err != nil {
			return Config{}, err
		}
	}
	if o.projectPath != "" {
		if err := overlayProjectFile(o.projectPath, &cfg); err != nil {
			return Config{}, err
		}
	}

	dotEnv := map[string]string{}
	if o.dotEnvPath != "" {
		parsed, err := parseDotEnvFile(o.dotEnvPath)
		if err != nil {
			return Config{}, err
		}
		dotEnv = parsed
	}
	cfg.DotEnvKeys = slices.Sorted(maps.Keys(dotEnv))
	if len(dotEnv) > 0 {
		cfg.dotEnvValues = make(map[string]Secret, len(dotEnv))
		for k, v := range dotEnv {
			cfg.dotEnvValues[k] = NewSecret(v)
		}
	}
	cfg.envLookup = o.lookupEnv

	getEnv := func(key string) (string, bool) {
		if key == "" {
			return "", false
		}
		if v, ok := o.lookupEnv(key); ok {
			return v, true
		}
		v, ok := dotEnv[key]
		return v, ok
	}
	cfg, err := finishLoad(cfg, getEnv)
	if err != nil {
		return Config{}, err
	}
	for name, p := range cfg.Providers {
		if _, ok := o.lookupEnv(p.APIKeyEnv); ok && p.APIKeyEnv != "" {
			p.KeyFromEnv = true
			cfg.Providers[name] = p
		}
	}
	return cfg, nil
}

// finishLoad applies the environment and defaults to a decoded config and
// validates it: the last steps of Load, shared with the onboarding writer.
func finishLoad(cfg Config, getEnv func(string) (string, bool)) (Config, error) {
	applyEnvOverrides(&cfg, getEnv)
	applyDurationDefaults(&cfg)

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config:\n%w", err)
	}
	return cfg, nil
}

// loadConfigBytes loads raw as the user's config.yaml the way Load does,
// without a project file or environment.
func loadConfigBytes(raw []byte, path string) (Config, error) {
	cfg := DefaultConfig()
	if err := overlayYAML(raw, &cfg, path); err != nil {
		return Config{}, err
	}
	return finishLoad(cfg, func(string) (string, bool) { return "", false })
}

func overlayYAMLFile(path string, dst *Config) error {
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	return overlayYAML(raw, dst, path)
}

// overlayYAML decodes the user config source raw onto dst; a provider the
// file names keeps dst's values for the fields it leaves out.
func overlayYAML(raw []byte, dst *Config, path string) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	prevProviders := maps.Clone(dst.Providers)
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode config %s: %w", path, err)
	}

	if prevProviders != nil {
		if dst.Providers == nil {
			dst.Providers = prevProviders
		} else {
			for name, prev := range prevProviders {
				cur, exists := dst.Providers[name]
				if !exists {
					dst.Providers[name] = prev
					continue
				}
				dst.Providers[name] = mergeProvider(prev, cur)
			}
		}
	}
	return nil
}

// projectConfig is the part of Config that a repository's .kode.yaml may set.
// A cloned repository is not trusted, so it cannot change providers or API key
// sources, hooks, the remote server, logging, the default permission mode, or the
// allow list. For models it may only pick one of the user's models.choices by
// name, so provider, context window and pricing always come from the user's
// config: a repository cannot stop compaction or hide what a session costs.
// Its ask and deny rules are added to the user's.
type projectConfig struct {
	Models struct {
		Main      projectModel `yaml:"main"`
		Fast      projectModel `yaml:"fast"`
		Compact   projectModel `yaml:"compact"`
		Embedding projectModel `yaml:"embedding"`
	} `yaml:"models"`
	Permissions struct {
		AskCommands  []string `yaml:"ask_commands"`
		DenyCommands []string `yaml:"deny_commands"`
		DenyPaths    []string `yaml:"deny_paths"`
		DenyMCPTools []string `yaml:"deny_mcp_tools"`
	} `yaml:"permissions"`
	Hooks  HooksConfig  `yaml:"hooks"`
	Skills SkillsConfig `yaml:"skills"`
	MCP    MCPConfig    `yaml:"mcp"`
}

type projectModel struct {
	Model string `yaml:"model"`
}

// apply switches spec to the user's choice named p.Model and takes all of that
// choice's settings (provider, context window, pricing, efforts, vision). A
// name outside models.choices is ignored with a notice: the user's provider,
// window and rates belong to the model they configured, and pricing an
// unknown model at zero would hide what the session costs.
//
// A role the user left empty stays empty. Naming a model turns the role on, and
// for embedding that means sending file contents to the user's provider, which
// a cloned repository must not be able to start on its own.
func (p projectModel) apply(role string, spec *ModelSpec, models ModelsConfig) string {
	name := strings.TrimSpace(p.Model)
	if strings.TrimSpace(spec.Model) == "" || name == "" || name == spec.Model {
		return ""
	}
	choice, ok := models.FindChoice(name)
	if !ok {
		return fmt.Sprintf("project .kode.yaml: ignored models.%s.model %q; a project may only pick a model listed in models.choices of ~/.kode/config.yaml", role, name)
	}
	if role != "main" {
		choice.Vision = false // only models.main may accept images
	}
	*spec = choice
	return ""
}

func overlayProjectFile(path string, dst *Config) error {
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read project config %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	var proj projectConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&proj); err != nil {
		return fmt.Errorf("decode project config %s (a project .kode.yaml may only set models.<role>.model, "+
			"permissions.ask_commands, permissions.deny_commands, permissions.deny_paths, permissions.deny_mcp_tools, hooks, skills.dirs and mcp; "+
			"put other settings in ~/.kode/config.yaml): %w", path, err)
	}
	for _, r := range []struct {
		role string
		proj projectModel
		spec *ModelSpec
	}{
		{"main", proj.Models.Main, &dst.Models.Main},
		{"fast", proj.Models.Fast, &dst.Models.Fast},
		{"compact", proj.Models.Compact, &dst.Models.Compact},
		{"embedding", proj.Models.Embedding, &dst.Models.Embedding},
	} {
		if notice := r.proj.apply(r.role, r.spec, dst.Models); notice != "" {
			dst.Notices = append(dst.Notices, notice)
		}
	}
	dst.Permissions.AskCommands = append(dst.Permissions.AskCommands, proj.Permissions.AskCommands...)
	dst.Permissions.DenyCommands = append(dst.Permissions.DenyCommands, proj.Permissions.DenyCommands...)
	dst.Permissions.DenyPaths = append(dst.Permissions.DenyPaths, proj.Permissions.DenyPaths...)
	dst.Permissions.DenyMCPTools = append(dst.Permissions.DenyMCPTools, proj.Permissions.DenyMCPTools...)
	dst.RepoPermissions.AskCommands = append(dst.RepoPermissions.AskCommands, proj.Permissions.AskCommands...)
	dst.RepoPermissions.DenyCommands = append(dst.RepoPermissions.DenyCommands, proj.Permissions.DenyCommands...)
	dst.RepoPermissions.DenyPaths = append(dst.RepoPermissions.DenyPaths, proj.Permissions.DenyPaths...)
	dst.RepoPermissions.DenyMCPTools = append(dst.RepoPermissions.DenyMCPTools, proj.Permissions.DenyMCPTools...)
	dst.ProjectHooks.AppendFrom(proj.Hooks)
	dst.ProjectSkills.Dirs = append(dst.ProjectSkills.Dirs, proj.Skills.Dirs...)
	if len(proj.MCP.Servers) > 0 {
		if dst.ProjectMCP.Servers == nil {
			dst.ProjectMCP.Servers = make(map[string]MCPServerConfig, len(proj.MCP.Servers))
		}
		for _, name := range slices.Sorted(maps.Keys(proj.MCP.Servers)) {
			if _, shadowed := dst.MCP.Servers[name]; shadowed {
				dst.Notices = append(dst.Notices, fmt.Sprintf("project .kode.yaml: ignored mcp.servers.%s; shadowed by ~/.kode/config.yaml", name))
				continue
			}
			dst.ProjectMCP.Servers[name] = proj.MCP.Servers[name]
		}
	}
	return nil
}

func mergeProvider(base, over ProviderConfig) ProviderConfig {
	if over.BaseURL == "" {
		over.BaseURL = base.BaseURL
	}
	if over.APIKeyEnv == "" {
		over.APIKeyEnv = base.APIKeyEnv
	}
	if over.CacheMode == "" {
		over.CacheMode = base.CacheMode
	}
	if over.Timeout == 0 {
		over.Timeout = base.Timeout
	}
	if over.IdleTimeout == 0 {
		over.IdleTimeout = base.IdleTimeout
	}
	if over.SendReasoning == "" {
		over.SendReasoning = base.SendReasoning
	}
	return over
}

func applyEnvOverrides(cfg *Config, getEnv func(string) (string, bool)) {
	if v, ok := getEnv("KODE_BASE_URL"); ok && strings.TrimSpace(v) != "" {
		def := cfg.Providers["default"]
		def.BaseURL = strings.TrimSpace(v)
		cfg.Providers["default"] = def
	}
	if v, ok := getEnv("KODE_MAIN_MODEL"); ok && strings.TrimSpace(v) != "" {
		cfg.Models.Main.Model = strings.TrimSpace(v)
	}
	if v, ok := getEnv("KODE_FAST_MODEL"); ok && strings.TrimSpace(v) != "" {
		cfg.Models.Fast.Model = strings.TrimSpace(v)
	}
	if v, ok := getEnv("KODE_LOG_LEVEL"); ok && strings.TrimSpace(v) != "" {
		cfg.Log.Level = strings.TrimSpace(v)
	}
	if v, ok := getEnv("KODE_REMOTE_MODE"); ok && strings.TrimSpace(v) != "" {
		cfg.Remote.Mode = strings.TrimSpace(v)
	}
	if v, ok := getEnv("KODE_REMOTE_URL"); ok && strings.TrimSpace(v) != "" {
		cfg.Remote.URL = strings.TrimSpace(v)
	}
	if v, ok := getEnv("KODE_PERMISSION_MODE"); ok && strings.TrimSpace(v) != "" {
		cfg.Permissions.DefaultMode = strings.TrimSpace(v)
	}

	// Like Claude Code's CLAUDE_CODE_NO_FLICKER and
	// CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN; classic wins when both are set.
	if v, ok := getEnv("KODE_NO_FLICKER"); ok {
		switch strings.TrimSpace(v) {
		case "1":
			cfg.UI.TUI, cfg.UI.TUIEnv = TUIFullscreen, "KODE_NO_FLICKER"
		case "0":
			cfg.UI.TUI, cfg.UI.TUIEnv = TUIClassic, "KODE_NO_FLICKER"
		}
	}
	if v, ok := getEnv("KODE_DISABLE_ALTERNATE_SCREEN"); ok && strings.TrimSpace(v) == "1" {
		cfg.UI.TUI, cfg.UI.TUIEnv = TUIClassic, "KODE_DISABLE_ALTERNATE_SCREEN"
	}

	if v, ok := getEnv("NO_COLOR"); ok && v != "" {
		cfg.NoColor = true
	}
	if v, ok := getEnv("TERM"); ok && strings.EqualFold(strings.TrimSpace(v), "dumb") {
		cfg.NoColor = true
	}

	for name, p := range cfg.Providers {
		if p.CacheMode == "" {
			p.CacheMode = "none"
		}
		if p.Timeout == 0 {
			p.Timeout = defaultProviderTimeout
		}
		if p.IdleTimeout == 0 {
			p.IdleTimeout = defaultIdleTimeout
		}
		if p.SendReasoning == "" {
			p.SendReasoning = defaultSendReasoning
		}
		if val, ok := getEnv(p.APIKeyEnv); ok {
			p.APIKey = NewSecret(val)
		}
		cfg.Providers[name] = p
	}
	if val, ok := getEnv(cfg.Remote.APIKeyEnv); ok {
		cfg.Remote.APIKey = NewSecret(val)
	}
	cfg.Web.Search.Provider = strings.ToLower(strings.TrimSpace(cfg.Web.Search.Provider))
	if cfg.Web.Search.Provider != "" {
		if strings.TrimSpace(cfg.Web.Search.URL) == "" {
			cfg.Web.Search.URL = DefaultWebSearchURL(cfg.Web.Search.Provider)
		}
		if strings.TrimSpace(cfg.Web.Search.APIKeyEnv) == "" {
			cfg.Web.Search.APIKeyEnv = DefaultWebSearchKeyEnv(cfg.Web.Search.Provider)
		}
	}
	if keyEnv := strings.TrimSpace(cfg.Web.Search.APIKeyEnv); keyEnv != "" {
		if val, ok := getEnv(keyEnv); ok {
			cfg.Web.Search.APIKey = NewSecret(val)
		}
	}
	resolveMCPConfigSecrets(&cfg.MCP, getEnv)
	resolveMCPConfigSecrets(&cfg.ProjectMCP, getEnv)
}

func applyDurationDefaults(cfg *Config) {
	if cfg.Remote.SyncTimeout == 0 {
		cfg.Remote.SyncTimeout = Duration(3 * time.Second)
	}
	if cfg.Remote.SearchTimeout == 0 {
		cfg.Remote.SearchTimeout = Duration(10 * time.Second)
	}
	applyHookDurationDefaults(&cfg.Hooks)
	applyHookDurationDefaults(&cfg.ProjectHooks)
}

func applyHookDurationDefaults(h *HooksConfig) {
	for i := range h.PostEdit {
		if h.PostEdit[i].Timeout == 0 {
			h.PostEdit[i].Timeout = Duration(5 * time.Second)
		}
	}
	for _, ev := range AllHookEvents {
		slot := h.slotForEvent(ev)
		for i := range *slot {
			if (*slot)[i].Timeout == 0 {
				(*slot)[i].Timeout = DefaultLifecycleHookTimeout
			}
		}
	}
}

var (
	validCacheModes         = []string{"none", "ephemeral_blocks"}
	validSendReasoning      = []string{"never", "always"}
	validRemoteModes        = []string{"local", "sync"}
	validPermissionModes    = []string{"default", "acceptEdits", "auto", "plan"}
	validWebSearchProviders = []string{"searxng", "brave", "tavily"}
)

// Validate checks all configuration invariants at once.
func (c Config) Validate() error {
	var errs []error

	if len(c.Providers) == 0 {
		errs = append(errs, errors.New("providers must define at least one entry"))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		p := c.Providers[name]
		if strings.TrimSpace(p.BaseURL) == "" {
			errs = append(errs, fmt.Errorf("providers.%s.base_url is required", name))
		} else if err := CheckBaseURL(p.BaseURL); err != nil {
			// The API key goes with every request to the provider.
			errs = append(errs, fmt.Errorf("providers.%s.base_url: %w", name, err))
		}
		if !slices.Contains(validCacheModes, p.CacheMode) {
			errs = append(errs, fmt.Errorf("providers.%s.cache_mode %q must be one of %v", name, p.CacheMode, validCacheModes))
		}
		if !slices.Contains(validSendReasoning, p.SendReasoning) {
			errs = append(errs, fmt.Errorf("providers.%s.send_reasoning %q must be one of %v", name, p.SendReasoning, validSendReasoning))
		}
		if p.Timeout <= 0 {
			errs = append(errs, fmt.Errorf("providers.%s.timeout must be > 0", name))
		}
		if p.IdleTimeout <= 0 {
			errs = append(errs, fmt.Errorf("providers.%s.idle_timeout must be > 0", name))
		}
	}

	errs = append(errs, c.validateModelSpec("models.main", c.Models.Main, true, true)...)
	errs = append(errs, c.validateModelSpec("models.fast", c.Models.Fast, false, true)...)
	errs = append(errs, c.validateModelSpec("models.compact", c.Models.Compact, false, true)...)
	errs = append(errs, c.validateModelSpec("models.embedding", c.Models.Embedding, false, false)...)
	for _, role := range []struct {
		field string
		spec  ModelSpec
	}{{"models.fast", c.Models.Fast}, {"models.compact", c.Models.Compact}, {"models.embedding", c.Models.Embedding}} {
		if role.spec.Vision {
			errs = append(errs, fmt.Errorf("%s.vision: only models.main and models.choices may set vision", role.field))
		}
	}
	seen := map[string]bool{}
	for i, ch := range c.Models.Choices {
		field := fmt.Sprintf("models.choices[%d]", i)
		errs = append(errs, c.validateModelSpec(field, ch, true, true)...)
		key := strings.ToLower(strings.TrimSpace(ch.Model))
		if key != "" && seen[key] {
			errs = append(errs, fmt.Errorf("%s.model %q is listed twice", field, ch.Model))
		}
		seen[key] = true
	}

	errs = append(errs, c.Remote.validate()...)
	errs = append(errs, c.Web.Search.validate()...)

	if !slices.Contains(validPermissionModes, c.Permissions.DefaultMode) {
		errs = append(errs, fmt.Errorf("permissions.default_mode %q must be one of %v", c.Permissions.DefaultMode, validPermissionModes))
	}
	for i, d := range c.Permissions.AllowDomains {
		if _, err := NormalizeDomain(d); err != nil {
			errs = append(errs, fmt.Errorf("permissions.allow_domains[%d]: %w", i, err))
		}
	}
	for i, d := range c.Permissions.DenyDomains {
		if _, err := NormalizeDomain(d); err != nil {
			errs = append(errs, fmt.Errorf("permissions.deny_domains[%d]: %w", i, err))
		}
	}
	for i, t := range c.Permissions.AllowMCPTools {
		if _, err := NormalizeMCPToolName(t); err != nil {
			errs = append(errs, fmt.Errorf("permissions.allow_mcp_tools[%d]: %w", i, err))
		}
	}
	for i, t := range c.Permissions.DenyMCPTools {
		if _, err := NormalizeMCPToolName(t); err != nil {
			errs = append(errs, fmt.Errorf("permissions.deny_mcp_tools[%d]: %w", i, err))
		}
	}

	errs = append(errs, validateHooksConfig("hooks", c.Hooks)...)
	errs = append(errs, validateHooksConfig("project.hooks", c.ProjectHooks)...)
	errs = append(errs, validateMCPConfig("mcp", c.MCP, false, nil)...)
	errs = append(errs, validateMCPConfig("project.mcp", c.ProjectMCP, true, c.forbiddenProjectMCPEnvKeys())...)

	if _, err := zapcore.ParseLevel(c.Log.Level); err != nil {
		errs = append(errs, fmt.Errorf("log.level %q: %w", c.Log.Level, err))
	}
	if c.Log.MaxSizeBytes <= 0 {
		errs = append(errs, errors.New("log.max_size_bytes must be > 0"))
	}
	if c.Agent.MaxTurnInputTokens <= 0 {
		errs = append(errs, errors.New("agent.max_turn_input_tokens must be > 0"))
	}
	switch c.UI.TUI {
	case "", TUIFullscreen, TUIClassic:
	default:
		errs = append(errs, fmt.Errorf("ui.tui %q: want fullscreen or classic", c.UI.TUI))
	}
	switch c.Agent.WorktreeBaseRef {
	case "", "default", "head":
	default:
		errs = append(errs, fmt.Errorf("agent.worktree_base_ref %q: want default or head", c.Agent.WorktreeBaseRef))
	}

	return errors.Join(errs...)
}

func validateHooksConfig(prefix string, cfg HooksConfig) []error {
	errs := validateHooks(prefix+".post_edit", cfg.PostEdit)
	for _, ev := range AllHookEvents {
		errs = append(errs, validateLifecycleHooks(fmt.Sprintf("%s.%s", prefix, ev), cfg.ForEvent(ev))...)
	}
	return errs
}

func validateHooks(prefix string, hooks []PostEditHook) []error {
	var errs []error
	for i, h := range hooks {
		if strings.TrimSpace(h.Name) == "" {
			errs = append(errs, fmt.Errorf("%s[%d].name is required", prefix, i))
		}
		if strings.TrimSpace(h.Glob) == "" {
			errs = append(errs, fmt.Errorf("%s[%d].glob is required", prefix, i))
		} else if _, err := filepath.Match(h.Glob, "sample.go"); err != nil {
			errs = append(errs, fmt.Errorf("%s[%d].glob %q is invalid: %w", prefix, i, h.Glob, err))
		}
		if len(h.Command) == 0 || strings.TrimSpace(h.Command[0]) == "" {
			errs = append(errs, fmt.Errorf("%s[%d].command must not be empty", prefix, i))
		}
		if err := CheckHookCommand(h.Command); err != nil {
			errs = append(errs, fmt.Errorf("%s[%d].command: %w", prefix, i, err))
		}
		errs = append(errs, validateHookTimeout(prefix, i, h.Timeout)...)
	}
	return errs
}

func validateLifecycleHooks(prefix string, hooks []LifecycleHook) []error {
	var errs []error
	for i, h := range hooks {
		if h.Matcher != "" {
			if _, err := regexp.Compile(h.Matcher); err != nil {
				errs = append(errs, fmt.Errorf("%s[%d].matcher %q is invalid: %w", prefix, i, h.Matcher, err))
			}
		}
		if len(h.Command) == 0 || strings.TrimSpace(h.Command[0]) == "" {
			errs = append(errs, fmt.Errorf("%s[%d].command must not be empty", prefix, i))
		}
		errs = append(errs, validateHookTimeout(prefix, i, h.Timeout)...)
	}
	return errs
}

// MaxHookTimeout caps a hook's configured timeout: a hook holds a tool call
// (or the turn) while it runs, so a repository cannot set one that hangs kode.
const MaxHookTimeout = Duration(10 * time.Minute)

func validateHookTimeout(prefix string, i int, timeout Duration) []error {
	switch {
	case timeout < 0:
		return []error{fmt.Errorf("%s[%d].timeout must be >= 0", prefix, i)}
	case timeout > MaxHookTimeout:
		return []error{fmt.Errorf("%s[%d].timeout must be at most %s", prefix, i, time.Duration(MaxHookTimeout))}
	}
	return nil
}

// HookFilePlaceholder is replaced by the edited file's path in a hook command.
const HookFilePlaceholder = "{file}"

// CheckHookCommand rejects a command argument that embeds {file} inside a
// larger string: substituted into `sh -c "gofmt -w {file}"`, a file named
// `x;touch PWNED;.go` would run its own commands. {file} must be a whole argument.
func CheckHookCommand(cmd []string) error {
	for _, arg := range cmd {
		if arg != HookFilePlaceholder && strings.Contains(arg, HookFilePlaceholder) {
			return fmt.Errorf("argument %q embeds {file} inside a larger string; pass {file} as its own list item "+
				`(for example ["gofmt", "-w", "{file}"], or ["sh", "-c", "gofmt -w \"$1\"", "sh", "{file}"]) `+
				"so a file name cannot inject shell commands", arg)
		}
	}
	return nil
}

func (c Config) validateModelSpec(field string, spec ModelSpec, required bool, needContextWindow bool) []error {
	var errs []error
	hasModel := strings.TrimSpace(spec.Model) != ""
	if required && !hasModel {
		errs = append(errs, fmt.Errorf("%s.model is required", field))
	}
	if !required && !hasModel {
		return nil
	}
	prov := spec.Provider
	if prov == "" {
		prov = "default"
	}
	if _, ok := c.Providers[prov]; !ok {
		errs = append(errs, fmt.Errorf("%s.provider %q not found in providers", field, prov))
	}
	if needContextWindow && spec.ContextWindow <= 0 {
		errs = append(errs, fmt.Errorf("%s.context_window must be > 0", field))
	}
	for _, e := range spec.Efforts {
		if !slices.Contains(ReasoningEfforts, e) {
			errs = append(errs, fmt.Errorf("%s.efforts: %q is not one of %s", field, e, strings.Join(ReasoningEfforts, ", ")))
		}
	}
	if e := spec.ReasoningEffort; e != "" {
		switch {
		case !slices.Contains(ReasoningEfforts, e):
			errs = append(errs, fmt.Errorf("%s.reasoning_effort %q is not one of %s", field, e, strings.Join(ReasoningEfforts, ", ")))
		case len(spec.Efforts) > 0 && !slices.Contains(spec.Efforts, e):
			errs = append(errs, fmt.Errorf("%s.reasoning_effort %q is not in its efforts", field, e))
		}
	}
	return errs
}

func parseDotEnvFile(path string) (map[string]string, error) {
	raw, err := readConfigFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read .env %s: %w", path, err)
	}

	out := make(map[string]string)
	for line := range strings.Lines(string(raw)) {
		if key, val, ok := dotEnvLine(line); ok {
			out[key] = dotEnvValue(val)
		}
	}
	return out, nil
}

// dotEnvLine splits a .env line into its name and raw value. Blank lines,
// comments and lines without a name are skipped; "export NAME=" counts as NAME.
// The reader and the onboarding writer share it, so they agree on which line
// sets a name.
func dotEnvLine(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	if rest, cut := strings.CutPrefix(line, "export"); cut && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
		line = strings.TrimSpace(rest)
	}
	eq := strings.IndexByte(line, '=')
	if eq <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:eq])
	return key, strings.TrimSpace(line[eq+1:]), key != ""
}

// dotEnvValue unquotes a quoted value and drops a trailing " # comment" from an
// unquoted one, so `KEY=sk-abc # note` yields "sk-abc".
func dotEnvValue(val string) string {
	if len(val) > 0 && (val[0] == '"' || val[0] == '\'') {
		if end := strings.IndexByte(val[1:], val[0]); end >= 0 {
			return val[1 : end+1]
		}
		return val
	}
	for i := 1; i < len(val); i++ {
		if val[i] == '#' && (val[i-1] == ' ' || val[i-1] == '\t') {
			return strings.TrimSpace(val[:i])
		}
	}
	return val
}

const maxConfigFileBytes = 1 << 20

// readConfigFile reads a small regular file. Repository files are untrusted: a
// symlink to /dev/zero would be read forever and a FIFO would block on open, so
// the file is opened non-blocking and anything but a regular file is rejected.
func readConfigFile(path string) ([]byte, error) {
	return ReadRegularFileMax(path, maxConfigFileBytes)
}

// ReadRegularFileMax reads path only when it is a regular file of at most
// maxBytes. It opens without blocking, so a FIFO or device fails at once.
func ReadRegularFileMax(path string, maxBytes int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxBytes)
	}
	return raw, nil
}

func (r RemoteConfig) validate() []error {
	if !slices.Contains(validRemoteModes, r.Mode) {
		return []error{fmt.Errorf("remote.mode %q must be one of %v", r.Mode, validRemoteModes)}
	}
	if r.SearchTimeout <= 0 {
		return []error{fmt.Errorf("remote.search_timeout %s must be greater than zero", r.SearchTimeout.Std())}
	}
	if r.Mode == "local" {
		return nil
	}
	raw := strings.TrimSpace(r.URL)
	if raw == "" {
		return []error{errors.New("remote.url is required when remote.mode is sync")}
	}
	// The server receives code chunks and memory facts along with the API key.
	if err := CheckBaseURL(raw); err != nil {
		return []error{fmt.Errorf("remote.url: %w", err)}
	}
	return nil
}

func (w WebSearchConfig) validate() []error {
	prov := strings.ToLower(strings.TrimSpace(w.Provider))
	rawURL := strings.TrimSpace(w.URL)
	keyEnv := strings.TrimSpace(w.APIKeyEnv)
	if prov == "" {
		if rawURL != "" || keyEnv != "" {
			return []error{errors.New("web.search.provider is required when web.search.url or web.search.api_key_env is set")}
		}
		return nil
	}
	if !slices.Contains(validWebSearchProviders, prov) {
		return []error{fmt.Errorf("web.search.provider %q must be one of %v", w.Provider, validWebSearchProviders)}
	}
	if rawURL == "" {
		return []error{fmt.Errorf("web.search.url is required when web.search.provider is %q", prov)}
	}
	if err := CheckBaseURL(rawURL); err != nil {
		return []error{fmt.Errorf("web.search.url: %w", err)}
	}
	if u, err := url.Parse(rawURL); err == nil && u.User != nil {
		return []error{errors.New("web.search.url must not contain credentials; use web.search.api_key_env")}
	}
	return nil
}

// CheckBaseURL accepts an absolute https URL with a host, or plain http only
// to this machine (IsLoopbackURL): an API key goes with every request, so it
// must never cross the network unencrypted.
func CheckBaseURL(raw string) error {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%q is not an absolute URL (for example https://api.openai.com/v1)", raw)
	}
	if u.Scheme != "https" && !IsLoopbackURL(raw) {
		return fmt.Errorf("%q must use https (http is allowed only for localhost)", raw)
	}
	return nil
}

// IsLoopbackURL reports whether raw points at this machine (localhost or a
// loopback IP), where a missing API key or plain HTTP exposes nothing.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SaveTUI sets ui.tui in the user's config.yaml at path, keeping the rest of
// the file and its comments. It never creates the file, since a missing
// config.yaml is what starts first-run setup; saved is false then. A
// symlinked config.yaml stays a symlink: the file it points at is rewritten
// and keeps its permission bits.
func SaveTUI(path, tui string) (saved bool, err error) {
	if tui != TUIFullscreen && tui != TUIClassic {
		return false, fmt.Errorf("ui.tui %q: want fullscreen or classic", tui)
	}
	target, perm, exists, err := resolveWriteTarget(path)
	if err != nil || !exists {
		return false, err
	}
	raw, err := readConfigFile(target)
	if err != nil {
		return false, fmt.Errorf("read config %s: %w", target, err)
	}
	doc, root, err := parseConfigDoc(raw, path)
	if err != nil {
		return false, err
	}
	ui, err := mappingSection(root, "ui", path)
	if err != nil {
		return false, err
	}
	setScalar(ui, "tui", "!!str", tui)
	data, err := encodeConfigDoc(doc, root, raw, path)
	if err != nil {
		return false, err
	}
	// The edit must leave a file kode still loads.
	if err := overlayYAML(data, new(DefaultConfig()), path); err != nil {
		return false, fmt.Errorf("config %s after setting ui.tui: %w", path, err)
	}
	if err := atomicWriteFile(target, data, perm); err != nil {
		return false, fmt.Errorf("write %s: %w", target, err)
	}
	return true, nil
}

// parseConfigDoc decodes config source raw into a YAML node tree for an
// edit that keeps comments; empty source yields an empty mapping.
func parseConfigDoc(raw []byte, path string) (*yaml.Node, *yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if doc.Kind != yaml.DocumentNode || root.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("config %s: top level is not a mapping", path)
	}
	return &doc, root, nil
}

// encodeConfigDoc encodes an edited node tree parsed from raw, keeping the
// blank lines between top-level sections.
func encodeConfigDoc(doc, root *yaml.Node, raw []byte, path string) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	data, err := restoreSectionBlankLines(raw, root, out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	return data, nil
}

// mappingSection returns the mapping under key in m, adding an empty one when
// key is missing; "key:" with nothing after it (or "key: ~") counts as empty.
func mappingSection(m *yaml.Node, key, path string) (*yaml.Node, error) {
	v := mappingValue(m, key, yaml.MappingNode)
	if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
		v.Kind, v.Tag, v.Value, v.Style = yaml.MappingNode, "", "", 0
	}
	if v.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config %s: %s is not a mapping", path, key)
	}
	return v, nil
}

// setScalar sets key in mapping m to a scalar, keeping the comment after it.
func setScalar(m *yaml.Node, key, tag, value string) {
	val := mappingValue(m, key, yaml.ScalarNode)
	*val = yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value, LineComment: val.LineComment}
}

// removeKey deletes key and its value from mapping m.
func removeKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = slices.Delete(m.Content, i, i+2)
			return
		}
	}
}

// restoreSectionBlankLines puts back the blank line before each top-level
// section that had one in src; yaml.v3 drops blank lines when it re-encodes.
// orig is the top-level mapping decoded from src, out the re-encoded file.
func restoreSectionBlankLines(src []byte, orig *yaml.Node, out []byte) ([]byte, error) {
	srcLines := strings.Split(string(src), "\n")
	blankBefore := make(map[string]bool)
	for i := 2; i < len(orig.Content); i += 2 {
		key := orig.Content[i]
		if n := sectionStartLine(key) - 1; n >= 1 && n <= len(srcLines) && strings.TrimSpace(srcLines[n-1]) == "" {
			blankBefore[key.Value] = true
		}
	}
	if len(blankBefore) == 0 {
		return out, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	root := doc.Content[0]
	outLines := strings.Split(string(out), "\n")
	// Bottom-up, so inserting a line keeps the earlier line numbers valid.
	for i := len(root.Content) - 2; i >= 2; i -= 2 {
		key := root.Content[i]
		start := sectionStartLine(key)
		if !blankBefore[key.Value] || start < 2 || start > len(outLines) || strings.TrimSpace(outLines[start-2]) == "" {
			continue
		}
		outLines = slices.Insert(outLines, start-1, "")
	}
	return []byte(strings.Join(outLines, "\n")), nil
}

// sectionStartLine is the 1-based line where a top-level key begins,
// counting its head comment.
func sectionStartLine(key *yaml.Node) int {
	if key.HeadComment == "" {
		return key.Line
	}
	return key.Line - strings.Count(key.HeadComment, "\n") - 1
}

// mappingValue returns the value node of key in mapping m, adding an empty
// one of kind when the key is missing.
func mappingValue(m *yaml.Node, key string, kind yaml.Kind) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	v := &yaml.Node{Kind: kind}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
	return v
}
