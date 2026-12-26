package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The protocols a provider may speak (providers.<name>.protocol).
const (
	ProtocolOpenAI    = "openai" // chat completions, which most providers offer
	ProtocolAzure     = "azure"  // the same on Azure OpenAI
	ProtocolAnthropic = "anthropic"
	ProtocolResponses = "openai-responses"
	ProtocolGemini    = "gemini"
	ProtocolVertex    = "vertex"
	ProtocolBedrock   = "bedrock"
	ProtocolDeepSeek  = "deepseek" // chat completions as DeepSeek itself wants them
)

// SignInChatGPT is the sign_in of a provider that uses the user's ChatGPT plan.
const SignInChatGPT = "chatgpt"

// OpenAIBaseURL is where OpenAI serves its API.
const OpenAIBaseURL = "https://api.openai.com/v1"

const (
	defaultProviderTimeout = Duration(120 * time.Second)
	// defaultIdleTimeout is how long a stream may stay silent. Reasoning models
	// served without keepalive comments (OpenAI reasoning models at high effort)
	// can think for minutes before the first byte; Ctrl+C still ends a stuck
	// stream at once, so a long default costs little.
	defaultIdleTimeout = Duration(300 * time.Second)
)

var (
	Protocols = []string{
		ProtocolOpenAI, ProtocolAzure, ProtocolAnthropic, ProtocolResponses, ProtocolGemini, ProtocolVertex, ProtocolBedrock, ProtocolDeepSeek,
	}
	validCacheModes    = []string{"none", "ephemeral_blocks"}
	validSendReasoning = []string{"auto", "never", "always"}
)

// ProviderConfig configures the HTTP endpoint of a model provider.
type ProviderConfig struct {
	// Protocol is the API the endpoint speaks; empty means ProtocolOpenAI.
	Protocol string `yaml:"protocol"`
	// BaseURL may be left out where the protocol implies it: see defaultBaseURL.
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// SignIn takes the place of a key: see SignInChatGPT.
	SignIn string `yaml:"sign_in"`
	// APIVersion, a date, picks Azure's older API with a deployment in the URL.
	// Without it kode uses the v1 API. Either way the model is the name of the
	// deployment.
	APIVersion string `yaml:"api_version"`
	// Region is the AWS region of Bedrock.
	Region string `yaml:"region"`
	// Project and Location are the Google Cloud project and the location
	// (such as europe-west1 or global) of Vertex AI.
	Project  string `yaml:"project"`
	Location string `yaml:"location"`
	// CredentialsFile is what Vertex AI signs in with, in place of a key: the
	// key file of a service account or the one that gcloud auth
	// application-default login writes. GOOGLE_APPLICATION_CREDENTIALS names it
	// when it is left out. Its content becomes the APIKey.
	CredentialsFile string `yaml:"credentials_file"`

	CacheMode   string   `yaml:"cache_mode"`
	Timeout     Duration `yaml:"timeout"`
	IdleTimeout Duration `yaml:"idle_timeout"`
	// SendReasoning says whether reasoning_content is sent back on assistant
	// messages: "always", "never", which is safe for providers that reject it in
	// input, or "auto" (default), for the models whose makers ask for it, also
	// behind a gateway. Without it such a model forgets at every step what it
	// thought at the one before. ProtocolDeepSeek takes always. The choice hangs
	// on the model alone, so every sent message stays byte-stable for the prompt
	// cache.
	SendReasoning string `yaml:"send_reasoning"`
	APIKey        Secret `yaml:"-"`
	// KeyFromEnv is set when APIKey came from the process environment rather
	// than ~/.kode/.env, which /provider reports and cannot change.
	KeyFromEnv bool `yaml:"-"`
	// AWS signs the requests of a Bedrock provider that has no APIKey.
	AWS AWSCredentials `yaml:"-"`
}

// AWSCredentials are an access key of AWS. The session token is there only when
// the key is temporary.
type AWSCredentials struct {
	AccessKeyID, SecretAccessKey, SessionToken Secret
}

var awsCredentialEnvs = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}

// awsCredentials returns those of the first source that has a whole key. They
// are never put together from two: AWS refuses a session token next to the key
// of another session.
func awsCredentials(sources ...EnvLookupFunc) AWSCredentials {
	for _, lookup := range sources {
		var found [3]Secret
		for i, name := range awsCredentialEnvs {
			v, _ := lookup(name)
			found[i] = NewSecret(v)
		}
		if !found[0].IsEmpty() && !found[1].IsEmpty() {
			return AWSCredentials{AccessKeyID: found[0], SecretAccessKey: found[1], SessionToken: found[2]}
		}
	}
	return AWSCredentials{}
}

// Secrets returns what the requests of p are authorized with.
func (p ProviderConfig) Secrets() []Secret {
	return slices.DeleteFunc([]Secret{p.APIKey, p.AWS.AccessKeyID, p.AWS.SecretAccessKey, p.AWS.SessionToken}, Secret.IsEmpty)
}

// mergeProvider returns over with what it leaves out taken from base. The base
// URL is that of base's protocol, so another protocol does not get it: its key
// would go to a host that never issued it.
func mergeProvider(base, over ProviderConfig) ProviderConfig {
	if over.Protocol == "" && isDeepSeek(over.BaseURL) {
		over.Protocol = ProtocolDeepSeek
	}
	over.Protocol = cmp.Or(over.Protocol, base.Protocol)
	if over.Protocol == base.Protocol {
		over.BaseURL = cmp.Or(over.BaseURL, base.BaseURL)
		over.CacheMode = cmp.Or(over.CacheMode, base.CacheMode)
		over.SendReasoning = cmp.Or(over.SendReasoning, base.SendReasoning)
	}
	if over.SignIn == "" && (over.Protocol != ProtocolBedrock || base.Protocol == ProtocolBedrock) { // AWS has its own names
		over.APIKeyEnv = cmp.Or(over.APIKeyEnv, base.APIKeyEnv)
	}
	over.Timeout = cmp.Or(over.Timeout, base.Timeout)
	over.IdleTimeout = cmp.Or(over.IdleTimeout, base.IdleTimeout)
	return over
}

func isOpenRouter(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "openrouter.ai")
}

func (p ProviderConfig) withDefaults() ProviderConfig {
	if p.Protocol == "" && isDeepSeek(p.BaseURL) {
		p.Protocol = ProtocolDeepSeek
	}
	p.Protocol = cmp.Or(p.Protocol, ProtocolOpenAI)
	p.BaseURL = cmp.Or(p.BaseURL, p.defaultBaseURL())
	if p.Protocol == ProtocolBedrock {
		p.APIKeyEnv = cmp.Or(p.APIKeyEnv, "AWS_BEARER_TOKEN_BEDROCK") // the name AWS gives it
	}
	if p.Protocol == ProtocolAnthropic || p.Protocol == ProtocolBedrock || p.Protocol == ProtocolOpenAI && isOpenRouter(p.BaseURL) {
		// Nothing of Claude is cached there unasked, and every step sends the
		// whole history. OpenRouter translates the marks for its other models.
		p.CacheMode = cmp.Or(p.CacheMode, "ephemeral_blocks")
	}
	p.CacheMode = cmp.Or(p.CacheMode, "none")
	p.Timeout = cmp.Or(p.Timeout, defaultProviderTimeout)
	p.IdleTimeout = cmp.Or(p.IdleTimeout, defaultIdleTimeout)
	if p.Protocol == ProtocolDeepSeek {
		// With tools it answers 400 to a history that lacks what a model thought.
		p.SendReasoning = cmp.Or(p.SendReasoning, "always")
	}
	p.SendReasoning = cmp.Or(p.SendReasoning, "auto")
	if p.Protocol == ProtocolVertex {
		p.APIKeyEnv = "" // the default provider has the variable of another vendor's key
	}
	return p
}

// TakesKey reports whether requests carry an API key that the user can type.
func (p ProviderConfig) TakesKey() bool { return p.SignIn == "" && p.Protocol != ProtocolVertex }

// KeySource names what holds the provider's key: a variable, or for Vertex AI a
// file.
func (p ProviderConfig) KeySource() string {
	if p.Protocol == ProtocolVertex {
		return cmp.Or(p.CredentialsFile, "credentials_file")
	}
	return p.APIKeyEnv
}

// readCredentials reads the credentials file of each Vertex AI provider. One it
// cannot read is a notice: as with a missing key, only requests to that provider
// fail.
func (c *Config) readCredentials(getEnv func(string) (string, bool)) {
	const variable = "GOOGLE_APPLICATION_CREDENTIALS"
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		p := c.Providers[name]
		if p.Protocol != ProtocolVertex {
			continue
		}
		field := "providers." + name + ".credentials_file"
		if p.CredentialsFile == "" {
			p.CredentialsFile, _ = getEnv(variable)
			field = variable
		}
		if p.CredentialsFile == "" {
			continue // an error once the provider is used, like a missing key
		}
		if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p.CredentialsFile, "~/") {
			p.CredentialsFile = filepath.Join(home, p.CredentialsFile[2:])
		}
		// Relative to the workspace it could be a file of the repository.
		if !filepath.IsAbs(p.CredentialsFile) {
			c.Notices = append(c.Notices, fmt.Sprintf("Vertex AI (%s): %q must be an absolute path or start with ~/", field, p.CredentialsFile))
			continue
		}
		raw, err := readConfigFile(p.CredentialsFile)
		if err != nil {
			c.Notices = append(c.Notices, fmt.Sprintf("Vertex AI (%s): %v", field, err)) // "credentials_file: path" would be redacted
			continue
		}
		if info, err := os.Stat(p.CredentialsFile); err == nil && info.Mode().Perm()&0o077 != 0 {
			c.Notices = append(c.Notices, fmt.Sprintf("%s holds a secret and other users may read it (mode %04o); run chmod 600 on it", p.CredentialsFile, info.Mode().Perm()))
		}
		p.APIKey = NewSecret(string(raw))
		c.Providers[name] = p
	}
}

// defaultBaseURL is the vendor's own endpoint for a protocol that has one, ""
// for the rest: many vendors speak ProtocolOpenAI, and an Azure resource has
// its own host.
func (p ProviderConfig) defaultBaseURL() string {
	switch p.Protocol {
	case ProtocolAnthropic:
		return "https://api.anthropic.com"
	case ProtocolResponses:
		return OpenAIBaseURL
	case ProtocolGemini:
		return "https://generativelanguage.googleapis.com"
	case ProtocolDeepSeek:
		return DeepSeekBaseURL
	case ProtocolVertex:
		switch p.Location {
		case "global":
			return "https://aiplatform.googleapis.com"
		case "us", "eu":
			return "https://aiplatform." + p.Location + ".rep.googleapis.com"
		}
		return "https://" + p.Location + "-aiplatform.googleapis.com"
	case ProtocolBedrock:
		return "https://bedrock-runtime." + p.Region + ".amazonaws.com"
	}
	return ""
}

// validate checks a provider; field is its place in the config.
func (p ProviderConfig) validate(field string) []error {
	if !slices.Contains(Protocols, p.Protocol) {
		return []error{fmt.Errorf("%s.protocol %q must be one of %v", field, p.Protocol, Protocols)}
	}
	errs := p.validateProtocolSettings(field)
	if strings.TrimSpace(p.BaseURL) == "" {
		errs = append(errs, fmt.Errorf("%s.base_url is required", field))
	} else if err := CheckBaseURL(p.BaseURL); err != nil {
		// The API key goes with every request to the provider.
		errs = append(errs, fmt.Errorf("%s.base_url: %w", field, err))
	}
	if !slices.Contains(validCacheModes, p.CacheMode) {
		errs = append(errs, fmt.Errorf("%s.cache_mode %q must be one of %v", field, p.CacheMode, validCacheModes))
	}
	if !slices.Contains(validSendReasoning, p.SendReasoning) {
		errs = append(errs, fmt.Errorf("%s.send_reasoning %q must be one of %v", field, p.SendReasoning, validSendReasoning))
	}
	if p.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("%s.timeout must be > 0", field))
	}
	if p.IdleTimeout <= 0 {
		errs = append(errs, fmt.Errorf("%s.idle_timeout must be > 0", field))
	}
	return errs
}

// validateProtocolSettings checks the settings that only one protocol reads.
func (p ProviderConfig) validateProtocolSettings(field string) []error {
	var errs []error
	for _, s := range []struct {
		name, value, protocol string
		required              bool
	}{
		{"api_version", p.APIVersion, ProtocolAzure, false},
		{"region", p.Region, ProtocolBedrock, true},
		{"project", p.Project, ProtocolVertex, true},
		{"location", p.Location, ProtocolVertex, true},
		{"sign_in", p.SignIn, ProtocolResponses, false},
		{"credentials_file", p.CredentialsFile, ProtocolVertex, false},
	} {
		switch {
		case s.value != "" && s.protocol != p.Protocol:
			errs = append(errs, fmt.Errorf("%s.%s is only for protocol %s", field, s.name, s.protocol))
		case s.value == "" && s.protocol == p.Protocol && s.required:
			errs = append(errs, fmt.Errorf("%s.%s is required for protocol %s", field, s.name, s.protocol))
		}
	}
	switch {
	case p.SignIn == "":
	case p.SignIn != SignInChatGPT:
		errs = append(errs, fmt.Errorf("%s.sign_in %q must be %s", field, p.SignIn, SignInChatGPT))
	case p.APIKeyEnv != "":
		errs = append(errs, fmt.Errorf("%s has both api_key_env and sign_in; leave one out", field))
	case !SameBaseURL(p.BaseURL, OpenAIBaseURL) && !IsLoopbackURL(p.BaseURL):
		errs = append(errs, fmt.Errorf("%s.base_url: a sign-in with ChatGPT is for %s only", field, OpenAIBaseURL))
	}
	if p.APIVersion != "" {
		if _, err := time.Parse(time.DateOnly, strings.TrimSuffix(p.APIVersion, "-preview")); err != nil {
			errs = append(errs, errors.New(field+".api_version must be a date such as 2024-10-21; leave it out for the v1 API"))
		}
	}
	return errs
}
