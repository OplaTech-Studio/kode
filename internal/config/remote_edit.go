package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultRemoteAPIKeyEnv is the .env variable that holds the memory-zone key.
const DefaultRemoteAPIKeyEnv = "KODE_REMOTE_API_KEY"

// ShareAll is the remote.share that asks about no repository.
const ShareAll = "all"

// SaveShareAll sets remote.share to ShareAll in <homeDir>/config.yaml.
func SaveShareAll(homeDir string) error {
	path := filepath.Join(homeDir, "config.yaml")
	_, err := editConfigRoot(path, "remote config", func(root *yaml.Node, _ Config) error {
		remote, err := mappingSection(root, "remote", path)
		if err == nil {
			setScalar(remote, "share", "!!str", ShareAll)
		}
		return err
	}, nil)
	return err
}

// RemoteInput holds the memory-zone settings saved by /memory connect,
// /memory disconnect, or onboarding.
type RemoteInput struct {
	Mode      string // "sync" or "local"
	URL       string // required when Mode == "sync"
	APIKeyEnv string // defaults to KODE_REMOTE_API_KEY when Mode == "sync"
	SetKey    bool   // when true, writes APIKey to .env or removes it when empty
	APIKey    Secret
}

func (in RemoteInput) normalized() (RemoteInput, error) {
	in.Mode = strings.ToLower(strings.TrimSpace(in.Mode))
	switch in.Mode {
	case "local":
		in.URL = ""
		in.APIKeyEnv = strings.TrimSpace(in.APIKeyEnv)
		return in, nil
	case "sync":
	default:
		return in, fmt.Errorf("remote.mode %q must be local or sync", in.Mode)
	}
	in.URL = strings.TrimSpace(in.URL)
	if err := CheckBaseURL(in.URL); err != nil {
		return in, fmt.Errorf("remote.url: %w", err)
	}
	in.APIKeyEnv = strings.TrimSpace(in.APIKeyEnv)
	if in.APIKeyEnv == "" {
		in.APIKeyEnv = DefaultRemoteAPIKeyEnv
	}
	if !isValidEnvKeyName(in.APIKeyEnv) {
		return in, fmt.Errorf("invalid remote.api_key_env %q", in.APIKeyEnv)
	}
	if in.SetKey && !in.APIKey.IsEmpty() {
		if err := CheckAPIKeyValue(in.APIKey.Value()); err != nil {
			return in, err
		}
	}
	return in, nil
}

// withOwnKeyEnv moves a new key to a variable of its own when a provider, web
// search or an MCP server reads the configured one, whose key it would replace.
func (in RemoteInput) withOwnKeyEnv(old Config) RemoteInput {
	if !in.SetKey || in.APIKey.IsEmpty() {
		return in
	}
	name := cmp.Or(in.APIKeyEnv, strings.TrimSpace(old.Remote.APIKeyEnv), DefaultRemoteAPIKeyEnv)
	for n := 1; RemoteKeyEnvUser(old, name) != ""; n++ {
		if name = DefaultRemoteAPIKeyEnv; n > 1 {
			name += "_" + strconv.Itoa(n)
		}
	}
	in.APIKeyEnv = name
	return in
}

// applyRemoteYAML writes normalized in into the remote mapping of root.
func applyRemoteYAML(root *yaml.Node, in RemoteInput, path string) error {
	remote, err := mappingSection(root, "remote", path)
	if err != nil {
		return err
	}
	setScalar(remote, "mode", "!!str", in.Mode)
	if in.Mode == "local" {
		removeKey(remote, "url")
		return nil
	}
	setScalar(remote, "url", "!!str", in.URL)
	setScalar(remote, "api_key_env", "!!str", in.APIKeyEnv)
	return nil
}

// SaveRemote updates remote.* in <homeDir>/config.yaml and, when SetKey is set,
// stores or removes the remote API key in <homeDir>/.env. Comments and symlinks
// are preserved and the resulting config is validated through the Load path.
func SaveRemote(homeDir string, in RemoteInput) (keyEnv string, err error) {
	if strings.TrimSpace(homeDir) == "" {
		return "", errors.New("no kode home directory")
	}
	in, err = in.normalized()
	if err != nil {
		return "", err
	}
	path := filepath.Join(homeDir, "config.yaml")
	change := &envChange{}
	saved, err := editConfigRoot(path, "remote config", func(root *yaml.Node, old Config) error {
		if !SameBaseURL(old.Remote.URL, in.URL) {
			if remote, err := mappingSection(root, "remote", path); err == nil {
				removeKey(remote, "share") // it was said about another server
			}
		}
		in = in.withOwnKeyEnv(old)
		if in.SetKey {
			envName := in.APIKeyEnv
			if envName == "" {
				envName = strings.TrimSpace(old.Remote.APIKeyEnv)
			}
			if envName == "" {
				envName = DefaultRemoteAPIKeyEnv
			}
			if !in.APIKey.IsEmpty() || RemoteKeyEnvUser(old, envName) == "" {
				change.key = envName
				change.value = in.APIKey
				change.remove = in.APIKey.IsEmpty()
			}
		}
		return applyRemoteYAML(root, in, path)
	}, func() (func() error, error) {
		return applyEnvChange(homeDir, change)
	})
	if err != nil {
		return "", err
	}
	if !saved {
		return "", fmt.Errorf("%s does not exist; /setup creates it", path)
	}
	return change.key, nil
}

// RemoteKeyEnvUser names any non-remote consumer of env (a provider or
// web.search), or "" when only remote uses it.
func RemoteKeyEnvUser(cfg Config, env string) string {
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		if cfg.Providers[name].APIKeyEnv == env {
			return "provider " + name
		}
	}
	return otherKeyEnvUser(cfg, env)
}
