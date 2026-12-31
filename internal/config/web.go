package config

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// WebConfig configures outbound web fetching and optional web search. It comes
// only from the global config: a project .kode.yaml cannot set it.
type WebConfig struct {
	// Listen is where kode web listens, and URL the address that people open when something
	// with HTTPS stands in front of it. internal/web checks both.
	Listen string `yaml:"listen"`
	URL    string `yaml:"url"`
	// Tailscale has kode web pass the page on to the user's own devices with tailscale serve.
	Tailscale bool `yaml:"tailscale"`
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

// SaveWebWay sets where kode web is opened from in the user's config.yaml at path, like SaveTUI
// does ui.tui. What is empty is taken out.
func SaveWebWay(path, listen, url string, tailscale bool) (saved bool, err error) {
	return editConfigRoot(path, "setting web", func(root *yaml.Node, _ Config) error {
		web, err := mappingSection(root, "web", path)
		if err != nil {
			return err
		}
		for key, value := range map[string]string{"listen": listen, "url": url} {
			if value == "" {
				removeKey(web, key)
			} else {
				setScalar(web, key, yamlStrTag, value)
			}
		}
		if removeKey(web, "tailscale"); tailscale {
			setScalar(web, "tailscale", yamlBoolTag, "true")
		}
		return nil
	}, nil)
}
