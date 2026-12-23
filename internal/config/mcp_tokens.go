package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// MCPTokens is what a sign-in to an MCP server leaves behind. It is worth
// nothing for another definition of the server, whose URL may be another one.
type MCPTokens struct {
	DefinitionSHA256 string    `yaml:"definition_sha256"`
	TokenURL         string    `yaml:"token_url"`
	Resource         string    `yaml:"resource"`
	Scope            string    `yaml:"scope,omitempty"`
	ClientID         string    `yaml:"client_id"`
	ClientAuth       string    `yaml:"client_auth,omitempty"` // how ClientSecret is sent
	RenewAt          time.Time `yaml:"renew_at,omitempty"`    // a while before AccessToken ends; zero for never

	ClientSecret Secret `yaml:"-"`
	AccessToken  Secret `yaml:"-"`
	RefreshToken Secret `yaml:"-"`
}

// mcpTokensFile spells out the secrets, which hide themselves everywhere else.
type mcpTokensFile struct {
	MCPTokens    `yaml:",inline"`
	ClientSecret string `yaml:"client_secret,omitempty"`
	AccessToken  string `yaml:"access_token"`
	RefreshToken string `yaml:"refresh_token,omitempty"`
}

// MCPTokensPath is where the tokens for server are kept, next to the file that
// records the trust in it, or "" without one.
func MCPTokensPath(trustPath, server string) string {
	if trustPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(trustPath), "mcp-oauth", server+".yaml")
}

// LoadMCPTokens reads the tokens at path. They are empty when there are none for
// this definition of the server.
func LoadMCPTokens(path, definition string) (MCPTokens, error) {
	if path == "" {
		return MCPTokens{}, nil
	}
	raw, err := readConfigFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return MCPTokens{}, nil
	}
	if err != nil {
		return MCPTokens{}, fmt.Errorf("read MCP sign-in: %w", err)
	}
	var f mcpTokensFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		// The YAML error may quote a token.
		return MCPTokens{}, fmt.Errorf("the MCP sign-in saved in %s is damaged; delete the file", path)
	}
	if f.DefinitionSHA256 != definition {
		return MCPTokens{}, nil
	}
	t := f.MCPTokens
	t.ClientSecret, t.AccessToken, t.RefreshToken = NewSecret(f.ClientSecret), NewSecret(f.AccessToken), NewSecret(f.RefreshToken)
	return t, nil
}

// SaveMCPTokens writes t to path, readable by the user alone. The caller holds
// the lock of path.
func SaveMCPTokens(path string, t MCPTokens) error {
	encoded, err := yaml.Marshal(mcpTokensFile{
		MCPTokens: t, ClientSecret: t.ClientSecret.Value(), AccessToken: t.AccessToken.Value(), RefreshToken: t.RefreshToken.Value(),
	})
	if err != nil {
		return fmt.Errorf("encode MCP sign-in: %w", err)
	}
	if err := atomicWriteFile(path, encoded, 0o600); err != nil {
		return fmt.Errorf("save MCP sign-in: %w", err)
	}
	return nil
}
