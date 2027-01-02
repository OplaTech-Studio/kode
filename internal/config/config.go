package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap/zapcore"
	"gopkg.in/yaml.v3"
)

const redactedPlaceholder = "[REDACTED]"

const defaultMaxTurnInputTokens = 20_000_000

// defaultMaxContextTokens: every step reads the whole conversation again, also
// from a cache that has to be paid for.
const defaultMaxContextTokens = 400_000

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

// UnmarshalText takes a value that stands in a file as it is.
func (s *Secret) UnmarshalText(raw []byte) error {
	s.val = string(raw)
	return nil
}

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
	if err != nil { // in the words of the decoder, which yaml_errors.go puts into those of the file
		return &yaml.TypeError{Errors: []string{fmt.Sprintf("line %d: cannot unmarshal %s `%s` into config.Duration", value.Line, value.ShortTag(), raw)}}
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
	Team            TeamConfig        `yaml:"team"`
	Agents          AgentsConfig      `yaml:"agents"`
	Tools           ToolsConfig       `yaml:"tools"`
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

// MemoryConfig controls how kode uses its memory graph. It comes only from the
// global config: a project .kode.yaml cannot set it.
type MemoryConfig struct {
	// AutoRecall (default true) searches memory with the first message of a
	// session and adds the matching facts after it, as a memory_search call.
	AutoRecall bool `yaml:"auto_recall"`
	// Learn (default true) has the model note in MEMORY.md, in auto mode and after
	// long work in which calls failed, what the next session here should know.
	Learn bool `yaml:"learn"`
}

// AgentConfig holds limits of the agent loop.
type AgentConfig struct {
	// MaxTurnInputTokens ends a turn once its steps have sent this many input
	// tokens in total, so a runaway tool loop cannot spend without bound.
	// Tokens from the provider's cache count for their share of the price.
	MaxTurnInputTokens int `yaml:"max_turn_input_tokens"`
	// MaxContextTokens is how much of the context window of a model the main agent
	// works with, before old results are shortened and a summary is written. 0 is
	// the whole window.
	MaxContextTokens int `yaml:"max_context_tokens"`
	// WorktreeBaseRef is where a task sub-agent's git worktree branches from:
	// "default" (the remote's default branch, falling back to HEAD) or "head"
	// (the current local HEAD). Empty means "default".
	WorktreeBaseRef string `yaml:"worktree_base_ref"`
	// BackgroundTasks lets the model start tasks that go on in the background
	// of an interactive session. It is on unless the user turns it off.
	BackgroundTasks bool `yaml:"background_tasks"`
	// KeepAwake keeps the computer from falling asleep while agents work.
	KeepAwake bool `yaml:"keep_awake"`
}

// ModelsConfig binds logical agent roles to concrete provider models.
type ModelsConfig struct {
	Main ModelSpec `yaml:"main"`
	// Strong plans, challenges and audits; Fast looks things up and does small
	// chores. Each may come from a provider of its own, and Main does the work of
	// one that is not set or cannot answer.
	Strong    ModelSpec `yaml:"strong"`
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
	// models.main, models.strong and models.choices may set it; kode refuses to send an
	// image to a model without it.
	Vision bool `yaml:"vision"`
	// Fallbacks name the models.choices that take over, in order, when the
	// provider of models.main, the only one to set it, stays overloaded or
	// broken, or refuses. One without vision is passed over while there are images.
	Fallbacks []string `yaml:"fallbacks"`
}

// ReasoningEfforts are the reasoning_effort values kode sends. Those above high
// are known to few models.
var ReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// Same reports whether s and o are the same model of the same provider: two providers
// often have one of the same name.
func (s ModelSpec) Same(o ModelSpec) bool {
	return cmp.Or(s.Provider, "default") == cmp.Or(o.Provider, "default") && s.isNamed(o.Model)
}

// Offers reports whether spec is one of models.choices.
func (m ModelsConfig) Offers(spec ModelSpec) bool { return slices.ContainsFunc(m.Choices, spec.Same) }

// Backup is the choice that a fallback called name stands for: never the main model
// itself, whose namesake at another provider is its best backup.
func (m ModelsConfig) Backup(name string) (ModelSpec, bool) {
	i := slices.IndexFunc(m.Choices, func(c ModelSpec) bool { return c.isNamed(name) && !c.Same(m.Main) })
	if i < 0 {
		return ModelSpec{}, false
	}
	return m.Choices[i], true
}

// Named is the choice that is meant by a name alone: the main model rather than its
// namesake at another provider.
func (m ModelsConfig) Named(model string) (ModelSpec, bool) {
	c, ok := m.FindChoice(model)
	if ok && !c.Same(m.Main) && m.Main.isNamed(model) {
		c, c.Fallbacks = m.Main, nil
	}
	return c, ok
}

func (s ModelSpec) isNamed(model string) bool {
	return strings.EqualFold(strings.TrimSpace(s.Model), strings.TrimSpace(model))
}

// FindChoice returns the first configured choice named model (any case).
func (m ModelsConfig) FindChoice(model string) (ModelSpec, bool) {
	for _, c := range m.Choices {
		if c.isNamed(model) {
			return c, true
		}
	}
	return ModelSpec{}, false
}

// pick gives role the choice named model with all of that choice's settings
// (provider, context window, pricing, efforts, vision), and reports whether
// there is one. The fallbacks of the role stay.
func (m ModelsConfig) pick(role string, spec *ModelSpec, model string) bool {
	choice, ok := m.Named(model)
	if !ok {
		return false
	}
	if role != "main" {
		choice.Vision = false // only models.main may accept images
	}
	choice.Fallbacks = spec.Fallbacks
	*spec = choice
	return true
}

// Override gives role the model that --model or an environment variable names.
// One outside models.choices goes to the provider of the configured model, and
// has no known price.
func (m ModelsConfig) Override(role string, spec *ModelSpec, model string) {
	model = strings.TrimSpace(model)
	if model == "" || model == spec.Model || m.pick(role, spec, model) {
		return
	}
	spec.Model = model
	spec.Pricing = ModelPricing{}
}

// RemoteConfig configures the optional kode server that holds memory facts and
// the code index. Mode "local" never contacts it. Mode "sync" keeps the local
// SQLite state as the source of truth and syncs it with the server, so kode
// keeps working offline and catches up when the server is reachable again.
type RemoteConfig struct {
	Mode      string `yaml:"mode"`
	URL       string `yaml:"url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// Share is ShareAll when the code, the plans and the conversations of every
	// repository go to the server. Otherwise each repository is asked about once.
	Share       string   `yaml:"share,omitempty"`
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
	// AddDirs are directories every session may use next to its worktree.
	AddDirs []string `yaml:"add_dirs,omitempty"`
	// AutoWait is how long a question waits for an answer in auto mode before
	// it is refused and the task goes on; 0 is for ever.
	AutoWait Duration `yaml:"auto_wait"`
	// Sandbox is false when the user wants commands to run with all their rights. Only
	// their own config can say so. What comes from a repository, such as its hooks and MCP
	// servers, stays in the sandbox.
	Sandbox *bool `yaml:"sandbox,omitempty"`
	// SkipBypassWarning is set once the user has read what the mode bypassPermissions means.
	SkipBypassWarning bool `yaml:"skip_bypass_warning,omitempty"`
}

// SandboxOff reports whether the user has turned the sandbox off for commands.
func (p PermissionsConfig) SandboxOff() bool { return p.Sandbox != nil && !*p.Sandbox }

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
		return misfit("line %d: hooks should be a group of events, each with a list of hooks", value.Line)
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
				return misfit("line %d: hooks.post_edit is there twice", keyNode.Line)
			}
			seenPostEdit = true
			items, err := decodeStrictYAMLSlice[PostEditHook](valNode)
			if err != nil {
				return err
			}
			out.PostEdit = items
			continue
		}

		ev, ok := canonicalHookEventKey(key)
		if !ok {
			return unknownKey(keyNode, reflect.TypeFor[HooksConfig]())
		}
		if prev, dup := seenEvents[ev]; dup {
			return misfit("line %d: hooks.%s duplicates hooks.%s", keyNode.Line, key, prev)
		}
		seenEvents[ev] = key

		items, err := decodeStrictYAMLSlice[LifecycleHook](valNode)
		if err != nil {
			return err
		}
		*out.slotForEvent(ev) = items
	}

	*h = out
	return nil
}

// misfit is an error such as the decoder itself has for a value that is YAML, and not what
// belongs there.
func misfit(format string, args ...any) error {
	return &yaml.TypeError{Errors: []string{fmt.Sprintf(format, args...)}}
}

func unknownKey(key *yaml.Node, t reflect.Type) error {
	return misfit("line %d: field %s not found in type %s", key.Line, key.Value, t)
}

// decodeStrictYAMLSlice decodes a list, and refuses an item with a key that T does not know.
func decodeStrictYAMLSlice[T any](node *yaml.Node) (items []T, err error) {
	t := reflect.TypeFor[T]()
	known := keysOfType(t.String())
	for _, item := range node.Content {
		for i := 0; i+1 < len(item.Content); i += 2 {
			if key := item.Content[i]; item.Kind == yaml.MappingNode && key.Value != "<<" && !slices.Contains(known, key.Value) {
				return nil, unknownKey(key, t)
			}
		}
	}
	err = node.Decode(&items)
	return items, err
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

// defaultContextWindow is that of a main model of which nothing is known.
const defaultContextWindow = 128000

// DefaultConfig returns baseline configuration values before YAML and env overlays.
func DefaultConfig() Config {
	provider := ProviderConfig{BaseURL: OpenAIBaseURL, APIKeyEnv: "KODE_API_KEY"}.withDefaults()
	provider.CacheMode = "" // decided when the address of the provider is known
	return Config{
		Providers: map[string]ProviderConfig{"default": provider},
		Models: ModelsConfig{
			Main: ModelSpec{
				Provider:      "default",
				Model:         "gpt-4.1",
				ContextWindow: defaultContextWindow,
			},
			Strong: ModelSpec{
				Provider: "default",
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
			AutoWait:    Duration(3 * time.Minute),
		},
		Log: LogConfig{
			Level:        "info",
			MaxSizeBytes: 10 << 20, // 10 MiB
		},
		Agent: AgentConfig{
			MaxTurnInputTokens: defaultMaxTurnInputTokens,
			KeepAwake:          true,
			BackgroundTasks:    true,
			MaxContextTokens:   defaultMaxContextTokens,
		},
		Team:   defaultTeamConfig(),
		Agents: defaultAgentsConfig(),
		Tools:  ToolsConfig{Packs: []string{PackWeb, PackArtifacts}},
		LSP:    LSPConfig{Enabled: true},
		Memory: MemoryConfig{AutoRecall: true, Learn: true},
		UI:     UIConfig{TUI: TUIFullscreen, Bell: true, MemoryGraph: MemoryGraphClassic},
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
	cfg.Models.Main.ContextWindow = 0 // finishLoad fills what the user leaves out

	if o.globalPath != "" {
		if err := overlayYAMLFile(o.globalPath, &cfg); err != nil {
			return Config{}, err
		}
	}
	cfg.Tools.deferTheRest()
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
	cfg.readCredentials(getEnv)
	for name, p := range cfg.Providers {
		if _, ok := o.lookupEnv(p.APIKeyEnv); ok && p.APIKeyEnv != "" {
			p.KeyFromEnv = true
		}
		if p.Protocol == ProtocolBedrock && p.APIKey.IsEmpty() {
			p.AWS = awsCredentials(o.lookupEnv, func(k string) (string, bool) { v, ok := dotEnv[k]; return v, ok })
		}
		cfg.Providers[name] = p
	}
	return cfg, nil
}

// finishLoad applies the environment and defaults to a decoded config and
// validates it: the last steps of Load, shared with the onboarding writer.
func finishLoad(cfg Config, getEnv func(string) (string, bool)) (Config, error) {
	applyEnvOverrides(&cfg, getEnv)
	if v, _ := getEnv("KODE_PERMISSION_MODE"); strings.TrimSpace(v) == bypassPermissions {
		return Config{}, errors.New("KODE_PERMISSION_MODE cannot turn on bypassPermissions, as a project may set variables: start kode with --dangerously-skip-permissions")
	}
	applyDurationDefaults(&cfg)

	if err := cfg.Validate(); err != nil {
		return Config{}, whereWrong(err)
	}
	return cfg, nil
}

// whereWrong names the file that err is about: the project's own when that alone is wrong.
func whereWrong(err error) error {
	const project = "project."
	lines := strings.Split(err.Error(), "\n")
	if slices.ContainsFunc(lines, func(l string) bool { return !strings.HasPrefix(l, project) }) {
		return fmt.Errorf("config.yaml cannot be used:\n%w", err)
	}
	return fmt.Errorf("the .kode.yaml of this project cannot be used:\n%s", strings.ReplaceAll("\n"+err.Error(), "\n"+project, "\n")[1:])
}

// loadConfigBytes loads raw as the user's config.yaml the way Load does,
// without a project file or environment.
func loadConfigBytes(raw []byte, path string) (Config, error) {
	cfg := DefaultConfig()
	cfg.Models.Main.ContextWindow = 0 // finishLoad fills what the user leaves out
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

// decodeYAML decodes raw onto dst and refuses a key dst does not know. A
// document without content, such as a file of comments only, leaves dst as it is.
func decodeYAML(raw []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// overlayYAML decodes the user config source raw onto dst; a provider the
// file names keeps dst's values for the fields it leaves out.
func overlayYAML(raw []byte, dst *Config, path string) error {
	prevProviders := maps.Clone(dst.Providers)
	var names struct {
		Models struct {
			Main struct {
				Provider string `yaml:"provider"`
			} `yaml:"main"`
		} `yaml:"models"`
	}
	if yaml.Unmarshal(raw, &names) == nil && names.Models.Main.Provider != "" && names.Models.Main.Provider != dst.Models.Main.Provider {
		dst.Models.Main.Model = "" // the built-in one belongs to the built-in provider, and nobody asked for it here
	}
	if err := decodeYAML(raw, dst); err != nil {
		return configError(path, raw, err)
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
// Its ask and deny rules are added to the user's, and it can only leave tool
// packs out.
type projectConfig struct {
	Models struct {
		Main      projectModel `yaml:"main"`
		Strong    projectModel `yaml:"strong"`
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
	Tools  struct {
		Packs []string `yaml:"packs"`
	} `yaml:"tools"`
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
	if strings.TrimSpace(spec.Model) == "" || name == "" || strings.EqualFold(name, spec.Model) {
		return ""
	}
	if !models.pick(role, spec, name) {
		return fmt.Sprintf("project .kode.yaml: ignored models.%s.model %q; a project may only pick a model listed in models.choices of ~/.kode/config.yaml", role, name)
	}
	return ""
}

func overlayProjectFile(path string, dst *Config) error {
	// What is wrong with it is said with the line: a link would show one of any file of the user.
	raw, err := readRegular(path, maxConfigFileBytes, syscall.O_NOFOLLOW)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("the project config %s is a symbolic link, which kode does not follow: put a file there", path)
		}
		return fmt.Errorf("read project config %s: %w", path, err)
	}
	var proj projectConfig
	if err := decodeYAML(raw, &proj); err != nil {
		return fmt.Errorf("%w\n  a project config, .kode.yaml, may only set models.<role>.model, permissions.ask_commands, permissions.deny_commands, "+
			"permissions.deny_paths, permissions.deny_mcp_tools, hooks, skills.dirs, tools.packs and mcp; other settings belong in ~/.kode/config.yaml", configError(path, raw, err))
	}
	for _, r := range []struct {
		role string
		proj projectModel
		spec *ModelSpec
	}{
		{"main", proj.Models.Main, &dst.Models.Main},
		{"strong", proj.Models.Strong, &dst.Models.Strong},
		{"fast", proj.Models.Fast, &dst.Models.Fast},
		{"compact", proj.Models.Compact, &dst.Models.Compact},
		{"embedding", proj.Models.Embedding, &dst.Models.Embedding},
	} {
		if notice := r.proj.apply(r.role, r.spec, dst.Models); notice != "" {
			dst.Notices = append(dst.Notices, notice)
		}
	}
	dst.Notices = append(dst.Notices, dst.Tools.keepOnly(proj.Tools.Packs)...)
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

// applyEnv follows Claude Code's CLAUDE_CODE_NO_FLICKER,
// CLAUDE_CODE_DISABLE_ALTERNATE_SCREEN (classic wins when both are set) and
// CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION.
func (u *UIConfig) applyEnv(getEnv func(string) (string, bool)) {
	if v, ok := getEnv("KODE_NO_FLICKER"); ok {
		switch strings.TrimSpace(v) {
		case "1":
			u.TUI, u.TUIEnv = TUIFullscreen, "KODE_NO_FLICKER"
		case "0":
			u.TUI, u.TUIEnv = TUIClassic, "KODE_NO_FLICKER"
		}
	}
	if v, ok := getEnv("KODE_DISABLE_ALTERNATE_SCREEN"); ok && strings.TrimSpace(v) == "1" {
		u.TUI, u.TUIEnv = TUIClassic, "KODE_DISABLE_ALTERNATE_SCREEN"
	}
	if v, ok := getEnv("KODE_PROMPT_SUGGESTIONS"); ok && strings.TrimSpace(v) != "" {
		u.PromptSuggestions, u.SuggestionsEnv = v, "KODE_PROMPT_SUGGESTIONS"
	}
	// What cannot be read stays for Validate to report.
	if mode, err := suggestionsMode(u.PromptSuggestions); err == nil {
		u.PromptSuggestions = mode
	}
}

func applyEnvOverrides(cfg *Config, getEnv func(string) (string, bool)) {
	if v, ok := getEnv("KODE_BASE_URL"); ok && strings.TrimSpace(v) != "" {
		def := cfg.Providers["default"]
		def.BaseURL = strings.TrimSpace(v)
		cfg.Providers["default"] = def
	}
	if v, ok := getEnv("KODE_MAIN_MODEL"); ok {
		cfg.Models.Override("main", &cfg.Models.Main, v)
	}
	if v, ok := getEnv("KODE_FAST_MODEL"); ok {
		cfg.Models.Override("fast", &cfg.Models.Fast, v)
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

	cfg.UI.applyEnv(getEnv)
	if v, ok := getEnv("NO_COLOR"); ok && v != "" {
		cfg.NoColor = true
	}
	if v, ok := getEnv("TERM"); ok && strings.EqualFold(strings.TrimSpace(v), "dumb") {
		cfg.NoColor = true
	}

	for name, p := range cfg.Providers {
		p = p.withDefaults()
		if val, ok := getEnv(p.APIKeyEnv); ok {
			p.APIKey = NewSecret(strings.TrimSpace(val)) // as in .env
		}
		cfg.Providers[name] = p
	}
	cfg.fillKnownModel(&cfg.Models.Main)
	cfg.Models.Main.ContextWindow = cmp.Or(cfg.Models.Main.ContextWindow, defaultContextWindow)
	cfg.fillKnownModel(&cfg.Models.Strong)
	cfg.fillKnownModel(&cfg.Models.Fast)
	for i := range cfg.Models.Choices {
		cfg.fillKnownModel(&cfg.Models.Choices[i])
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
	resolveMCPConfigSecrets(&cfg.MCP, getEnv, true)
	resolveMCPConfigSecrets(&cfg.ProjectMCP, getEnv, false)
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

// PermissionModes are the modes that a session can start in.
var PermissionModes = []string{"default", "acceptEdits", "auto", "plan", bypassPermissions}

const bypassPermissions = "bypassPermissions"

var (
	validRemoteModes        = []string{"local", "sync"}
	validWebSearchProviders = []string{"searxng", "brave", "tavily"}
)

// Validate checks all configuration invariants at once.
func (c Config) Validate() error {
	var errs []error

	if len(c.Providers) == 0 {
		errs = append(errs, errors.New("providers must define at least one entry"))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		errs = append(errs, c.Providers[name].validate("providers."+name)...)
	}

	errs = append(errs, c.validateModelSpec("models.main", c.Models.Main, true, true)...)
	errs = append(errs, c.validateModelSpec("models.strong", c.Models.Strong, false, true)...)
	errs = append(errs, c.validateModelSpec("models.fast", c.Models.Fast, false, true)...)
	errs = append(errs, c.validateModelSpec("models.compact", c.Models.Compact, false, true)...)
	errs = append(errs, c.validateModelSpec("models.embedding", c.Models.Embedding, false, false)...)
	errs = append(errs, c.Models.validateMainOnly()...)
	for i, ch := range c.Models.Choices {
		field := fmt.Sprintf("models.choices[%d]", i)
		errs = append(errs, c.validateModelSpec(field, ch, true, true)...)
		if ch.Model != "" && slices.ContainsFunc(c.Models.Choices[:i], ch.Same) {
			errs = append(errs, fmt.Errorf("%s.model %q is listed twice", field, ch.Model))
		}
	}

	errs = append(errs, c.Remote.validate()...)
	errs = append(errs, c.Web.Search.validate()...)
	errs = append(errs, c.Tools.validate()...)
	errs = append(errs, c.LSP.validate()...)
	errs = append(errs, c.Agents.validate()...)

	if !slices.Contains(PermissionModes, c.Permissions.DefaultMode) {
		errs = append(errs, wrongChoice("permissions.default_mode", c.Permissions.DefaultMode, PermissionModes))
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
		if _, err := NormalizeMCPToolRule(t); err != nil {
			errs = append(errs, fmt.Errorf("permissions.allow_mcp_tools[%d]: %w", i, err))
		}
	}
	for i, t := range c.Permissions.DenyMCPTools {
		if _, err := NormalizeMCPToolRule(t); err != nil {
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
	if c.Agent.MaxContextTokens < 0 {
		errs = append(errs, errors.New("agent.max_context_tokens must be >= 0"))
	}
	if err := c.Team.validate(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.UI.validate())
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

// validateMainOnly checks the settings that only models.main, or it and
// models.choices, may have.
func (m ModelsConfig) validateMainOnly() []error {
	var errs []error
	roles := map[string]ModelSpec{"models.fast": m.Fast, "models.compact": m.Compact, "models.embedding": m.Embedding}
	for _, field := range slices.Sorted(maps.Keys(roles)) {
		if roles[field].Vision {
			errs = append(errs, fmt.Errorf("%s.vision: only models.main, models.strong and models.choices may set vision", field))
		}
	}
	roles["models.strong"] = m.Strong
	for i, ch := range m.Choices {
		roles[fmt.Sprintf("models.choices[%d]", i)] = ch
	}
	for _, field := range slices.Sorted(maps.Keys(roles)) {
		if len(roles[field].Fallbacks) > 0 {
			errs = append(errs, fmt.Errorf("%s.fallbacks: only models.main may set fallbacks", field))
		}
	}
	for i, name := range m.Main.Fallbacks {
		if _, ok := m.FindChoice(name); !ok {
			errs = append(errs, fmt.Errorf("models.main.fallbacks[%d] %q is not listed in models.choices", i, name))
		}
	}
	return errs
}

func (c Config) validateModelSpec(field string, spec ModelSpec, required bool, needContextWindow bool) []error {
	var errs []error
	hasModel := strings.TrimSpace(spec.Model) != ""
	if required && !hasModel {
		errs = append(errs, fmt.Errorf("%s.model is required: the name of the model, as provider %q calls it", field, spec.Provider))
	}
	if !required && !hasModel {
		return nil
	}
	prov := spec.Provider
	if prov == "" {
		prov = "default"
	}
	if _, ok := c.Providers[prov]; !ok {
		errs = append(errs, fmt.Errorf("%s.provider %q not found in providers; there are: %s", field, prov, strings.Join(slices.Sorted(maps.Keys(c.Providers)), ", ")))
	}
	if needContextWindow && spec.ContextWindow <= 0 {
		errs = append(errs, fmt.Errorf("%s.context_window must be > 0", field))
	}
	if err := spec.Pricing.check(); err != nil {
		errs = append(errs, fmt.Errorf("%s.pricing.%w", field, err))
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
	for i := range len(val) {
		if val[i] == '#' && (i == 0 || val[i-1] == ' ' || val[i-1] == '\t') {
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

// OpenRegular opens name in root when it is a regular file of at least one byte and at most
// maxBytes. It opens without blocking, so a FIFO or device fails at once. flags are added to
// those that open it, and size is there also when it is too large.
func OpenRegular(root *os.Root, name string, maxBytes int64, flags int) (f *os.File, size int64, err error) {
	if f, err = root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|flags, 0); err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	switch {
	case err != nil:
	case !info.Mode().IsRegular():
		err = errors.New("must be a regular file")
	case info.Size() == 0 || info.Size() > maxBytes:
		size, err = info.Size(), fmt.Errorf("size %d outside (0, %d]", info.Size(), maxBytes)
	default:
		return f, info.Size(), nil
	}
	_ = f.Close()
	return nil, size, err
}

// ReadRegularFileMax reads path only when it is a regular file of at most
// maxBytes. It opens without blocking, so a FIFO or device fails at once.
func ReadRegularFileMax(path string, maxBytes int) ([]byte, error) {
	return readRegular(path, maxBytes, 0)
}

// readRegular is ReadRegularFileMax with flags for the opening.
func readRegular(path string, maxBytes, flags int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|flags, 0)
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
		return []error{wrongChoice("remote.mode", r.Mode, validRemoteModes)} // no session starts with it, so no command is named
	}
	if r.Share != "" && r.Share != ShareAll {
		return []error{fmt.Errorf("remote.share %q must be %s, or left out", r.Share, ShareAll)}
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
		return []error{wrongChoice("web.search.provider", w.Provider, validWebSearchProviders)}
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
		return fmt.Errorf("%q is not a web address: one begins with https:// (or http:// on this machine)", raw)
	}
	if u.Scheme != "https" && !IsLoopbackURL(raw) {
		return fmt.Errorf("%q must use https (http is allowed only for localhost)", raw)
	}
	return nil
}

// CompleteURL is the URL that somebody meant who typed raw: an address without a scheme,
// such as localhost:11434/v1, is on this machine by http or elsewhere by https.
func CompleteURL(raw string) string {
	raw = strings.TrimSpace(raw)
	host, _, _ := strings.Cut(raw, "/")
	switch {
	case strings.Contains(raw, "://") || !strings.ContainsAny(host, ".:") && host != "localhost":
		return raw
	case IsLoopbackURL("http://" + raw):
		return "http://" + raw
	}
	return "https://" + raw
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
