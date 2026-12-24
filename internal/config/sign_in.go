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

// SignIn is what a sign-in in the browser leaves behind.
type SignIn struct {
	// DefinitionSHA256 is that of the MCP server, if it is for one: the sign-in
	// is worth nothing for another definition, whose URL may be another one.
	DefinitionSHA256 string    `yaml:"definition_sha256,omitempty"`
	TokenURL         string    `yaml:"token_url"`
	Resource         string    `yaml:"resource"`
	Scope            string    `yaml:"scope,omitempty"`
	ClientID         string    `yaml:"client_id"`
	ClientAuth       string    `yaml:"client_auth,omitempty"` // how ClientSecret is sent
	RenewAt          time.Time `yaml:"renew_at,omitempty"`    // a while before AccessToken ends; zero for never
	// HostID is what OpenAI tells the computers of a user apart by.
	HostID string `yaml:"host_id,omitempty"`

	ClientSecret Secret `yaml:"-"`
	AccessToken  Secret `yaml:"-"`
	RefreshToken Secret `yaml:"-"`
}

// signInFile spells out the secrets, which hide themselves everywhere else.
type signInFile struct {
	SignIn       `yaml:",inline"`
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

// LoadSignIn reads the sign-in at path. It is empty when there is none for this
// definition of an MCP server, "" for what is not one.
func LoadSignIn(path, definition string) (SignIn, error) {
	if path == "" {
		return SignIn{}, nil
	}
	raw, err := readConfigFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return SignIn{}, nil
	}
	if err != nil {
		return SignIn{}, fmt.Errorf("read the saved sign-in: %w", err)
	}
	var f signInFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		// The YAML error may quote a token.
		return SignIn{}, fmt.Errorf("the sign-in saved in %s is damaged; delete the file", path)
	}
	if f.DefinitionSHA256 != definition {
		return SignIn{}, nil
	}
	t := f.SignIn
	t.ClientSecret, t.AccessToken, t.RefreshToken = NewSecret(f.ClientSecret), NewSecret(f.AccessToken), NewSecret(f.RefreshToken)
	return t, nil
}

// SaveSignIn writes t to path, readable by the user alone. The caller holds the
// lock of path.
func SaveSignIn(path string, t SignIn) error {
	encoded, err := yaml.Marshal(signInFile{
		SignIn: t, ClientSecret: t.ClientSecret.Value(), AccessToken: t.AccessToken.Value(), RefreshToken: t.RefreshToken.Value(),
	})
	if err != nil {
		return fmt.Errorf("encode the sign-in: %w", err)
	}
	if err := atomicWriteFile(path, encoded, 0o600); err != nil {
		return fmt.Errorf("save the sign-in: %w", err)
	}
	return nil
}
