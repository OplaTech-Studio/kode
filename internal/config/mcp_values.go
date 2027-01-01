package config

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
)

// mcpVariable is a reference to an environment variable in the entry of an MCP
// server: ${VAR}, or ${VAR:-text} with the text to use when VAR is not set.
var mcpVariable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

func variablesIn(text string) (names []string) {
	for _, m := range mcpVariable.FindAllStringSubmatch(text, -1) {
		names = append(names, m[1])
	}
	return names
}

// mapTexts returns s with f applied to every text in which variables are filled
// in. credential says that the text belongs to a name that stands for a secret.
func (s MCPServerConfig) mapTexts(f func(text string, credential bool) string) MCPServerConfig {
	each := func(values map[string]Secret, isCredential func(name, value string) bool) map[string]Secret {
		out := maps.Clone(values)
		for name, v := range values {
			out[name] = NewSecret(f(v.Value(), isCredential(name, v.Value())))
		}
		return out
	}
	s.Command, s.URL = f(s.Command, false), f(s.URL, false)
	s.Args = slices.Clone(s.Args)
	for i, arg := range s.Args {
		s.Args[i] = f(arg, false)
	}
	s.SetEnv, s.Headers = each(s.SetEnv, looksLikeSecretEnv), each(s.Headers, looksLikeSecretHeader)
	return s
}

const authorizationHeader = "Authorization"

// connectionHeaders are written by the HTTP client from the URL and the body, whatever
// a request holds.
var connectionHeaders = []string{"Host", "Content-Length", "Transfer-Encoding", "Trailer", "Connection"}

func looksLikeSecretHeader(name, value string) bool {
	return strings.EqualFold(name, authorizationHeader) || looksLikeSecretEnv(strings.ReplaceAll(name, "-", "_"), value)
}

// SendsAuthorization reports whether the headers of s sign in to the server.
func (s MCPServerConfig) SendsAuthorization() bool {
	for name := range s.Headers {
		if strings.EqualFold(name, authorizationHeader) {
			return true
		}
	}
	return false
}

// Variables returns the names of the environment variables that s refers to.
func (s MCPServerConfig) Variables() []string {
	var names []string
	s.mapTexts(func(text string, _ bool) string {
		names = append(names, variablesIn(text)...)
		return text
	})
	slices.Sort(names)
	return slices.Compact(names)
}

// keyVars returns the names of the variables that hold the credentials of s.
func (s MCPServerConfig) keyVars() []string {
	var names []string
	for _, name := range append([]string{s.APIKeyEnv}, s.EnvKeys...) {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	s.mapTexts(func(text string, credential bool) string {
		if credential {
			names = append(names, variablesIn(text)...)
		}
		return text
	})
	return names
}

// fill works out what s stands for with its variables filled in. own says that
// the user wrote it. What a repository wrote is no secret, and must not be able
// to blank out words that the user has to see.
func (s *MCPServerConfig) fill(getEnv func(string) (string, bool), own bool) {
	s.unset, s.secrets = nil, nil
	keep := func(value string) { s.secrets = append(s.secrets, NewSecret(value)) }
	filled := s.mapTexts(func(text string, credential bool) string {
		out := mcpVariable.ReplaceAllStringFunc(text, func(ref string) string {
			m := mcpVariable.FindStringSubmatch(ref)
			value, set := getEnv(m[1])
			switch {
			case set:
				if credential || looksLikeSecretEnv(m[1], value) || own && strings.HasPrefix(m[1], movedKeyPrefix) {
					keep(value)
				}
				return value
			case m[2] != "":
				return m[3]
			}
			s.unset = append(s.unset, m[1])
			return ref
		})
		if credential && own {
			keep(out)
			if _, key, ok := strings.Cut(out, " "); ok { // "Bearer key"
				keep(key)
			}
		}
		return out
	})
	slices.Sort(s.unset)
	s.unset = slices.Compact(s.unset)
	s.filled = &filled
}

// Filled returns s with its variables filled in, to connect with. Whatever is
// shown to the user or compared comes from s itself.
func (s MCPServerConfig) Filled() MCPServerConfig {
	if s.filled == nil {
		return s
	}
	return *s.filled
}

// Unset returns the variables that s refers to without a default and that are
// not set. Their references stay as they are written.
func (s MCPServerConfig) Unset() []string { return s.unset }

// KeysNotSet returns the variables of env_keys and api_key_env that have no value.
func (s MCPServerConfig) KeysNotSet() (names []string) {
	for _, name := range s.EnvKeys {
		if _, set := os.LookupEnv(name); !set && s.Env[name].IsEmpty() {
			names = append(names, name)
		}
	}
	if s.APIKeyEnv != "" && s.APIKey.IsEmpty() {
		names = append(names, s.APIKeyEnv)
	}
	return names
}

// Secrets returns the credentials in s, which nothing may show.
func (s MCPServerConfig) Secrets() []Secret {
	return slices.Concat([]Secret{s.APIKey}, slices.Collect(maps.Values(s.Env)), s.secrets)
}

// CheckURL is CheckBaseURL for the address that s connects to. The error does
// not hold the values of variables.
func (s MCPServerConfig) CheckURL() error {
	address := s.Filled().URL
	err := CheckBaseURL(address)
	if err != nil && address != s.URL {
		return fmt.Errorf("%q with its variables filled in must be an https URL (http is allowed only for localhost)", s.URL)
	}
	return err
}

func validateMCPValues(field string, srv MCPServerConfig, isProject bool, forbiddenKeys map[string]bool) []error {
	var errs []error
	if srv.IsStdio() && len(srv.Headers) > 0 {
		errs = append(errs, fmt.Errorf("%s.headers is only valid for HTTP MCP servers (use env for stdio)", field))
	}
	if srv.IsHTTP() && len(srv.SetEnv) > 0 {
		errs = append(errs, fmt.Errorf("%s.env is only valid for stdio MCP servers (use headers for HTTP)", field))
	}
	if n := max(len(srv.SetEnv), len(srv.Headers)); n > maxMCPEnvKeys {
		errs = append(errs, fmt.Errorf("%s: %d entries in env or headers exceed the maximum of %d", field, n, maxMCPEnvKeys))
	}
	for _, name := range slices.Sorted(maps.Keys(srv.SetEnv)) {
		if err := ValidateMCPEnvKey(name, false, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s.env: %w", field, err))
		}
		if strings.ContainsRune(srv.SetEnv[name].Value(), 0) {
			errs = append(errs, fmt.Errorf("%s.env.%s must not contain NUL bytes", field, name))
		}
	}
	for name := range srv.Headers {
		switch {
		case strings.EqualFold(name, "Cookie"):
			errs = append(errs, fmt.Errorf("%s.headers: kode sends no cookies", field))
		case slices.ContainsFunc(connectionHeaders, func(h string) bool { return strings.EqualFold(h, name) }):
			errs = append(errs, fmt.Errorf("%s.headers: %s belongs to the connection and cannot be set", field, name))
		}
	}
	if srv.SendsAuthorization() && (srv.APIKeyEnv != "" || srv.OAuth != (MCPOAuthConfig{})) {
		errs = append(errs, fmt.Errorf("%s: set either the header Authorization, api_key_env or oauth, never two of them", field))
	}
	if !isProject {
		return errs
	}
	for _, name := range srv.Variables() {
		if err := checkProjectVariable(name, forbiddenKeys); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}
	return errs
}

// checkProjectVariable refuses the variables that a server of a repository may
// not have, whatever the user says to it: the credentials of kode.
func checkProjectVariable(name string, forbidden map[string]bool) error {
	upper := strings.ToUpper(name)
	if strings.HasPrefix(upper, "KODE_") || forbidden[name] || forbidden[upper] {
		return fmt.Errorf("project MCP server cannot access kode credential variable %q", name)
	}
	return nil
}
