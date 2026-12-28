package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// SaveToolPack turns a pack of tools on or off in the user's config.yaml at path,
// as SaveTUI sets the renderer.
func SaveToolPack(path, pack string, on bool) (saved bool, err error) {
	if pack == PackCore || !slices.Contains(offeredPacks, pack) {
		return false, fmt.Errorf("%q is no pack of tools that can be turned on or off", pack)
	}
	return editConfigRoot(path, "setting tools.packs", func(root *yaml.Node, old Config) error {
		tools, err := mappingSection(root, "tools", path)
		if err != nil {
			return err
		}
		packs := without(old.Tools.Packs, pack)
		if on {
			packs = append(packs, pack)
		}
		setList(tools, "packs", packs)
		if !on { // or it would be back as one that the model finds
			setList(tools, "deferred", without(old.Tools.Deferred, pack))
		}
		return nil
	}, nil)
}

func without(list []string, item string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return s == item })
}

// setList sets key in mapping m to a list on one line.
func setList(m *yaml.Node, key string, items []string) {
	list := mappingValue(m, key, yaml.SequenceNode)
	*list = yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle, LineComment: list.LineComment}
	for _, item := range items {
		list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: item})
	}
}

// SaveWebSearch sets the service that web_search asks, "" for none, in the
// config.yaml of homeDir, and its key, unless it is empty, in the .env beside it.
func SaveWebSearch(homeDir, provider, address string, key Secret) (saved bool, err error) {
	if err := CheckAPIKeyValue(key.Value()); err != nil {
		return false, err
	}
	path := filepath.Join(homeDir, "config.yaml")
	return editConfigRoot(path, "setting web.search", func(root *yaml.Node, _ Config) error {
		web, err := mappingSection(root, "web", path)
		if err != nil {
			return err
		}
		if provider == "" {
			removeKey(web, "search")
			return nil
		}
		search, err := mappingSection(web, "search", path)
		if err != nil {
			return err
		}
		setScalar(search, "provider", "!!str", provider)
		// The service has its own usual address and name of the key.
		removeKey(search, "url")
		removeKey(search, "api_key_env")
		if address = strings.TrimSpace(address); address != "" {
			setScalar(search, "url", "!!str", address)
		}
		return nil
	}, func() (func() error, error) {
		if key.IsEmpty() {
			return applyEnvChange(homeDir, nil)
		}
		return applyEnvChange(homeDir, &envChange{key: DefaultWebSearchKeyEnv(provider), value: key})
	})
}
