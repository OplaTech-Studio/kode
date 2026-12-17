package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// RuleList names one of the three command-prefix rule lists.
type RuleList string

const (
	RuleAllow RuleList = "allow"
	RuleAsk   RuleList = "ask"
	RuleDeny  RuleList = "deny"
)

// RuleLists is every rule list in the order kode shows them.
var RuleLists = []RuleList{RuleAllow, RuleAsk, RuleDeny}

// key is the YAML key of the list: allow_commands, ask_commands, deny_commands.
func (l RuleList) key() string { return string(l) + "_commands" }

// RuleSource is where a permission rule is kept.
type RuleSource string

const (
	// SourceGlobal is permissions in ~/.kode/config.yaml.
	SourceGlobal RuleSource = "global"
	// SourceProject is ~/.kode/projects/<repo-id>/permissions.yaml, where
	// "don't ask again" answers are saved.
	SourceProject RuleSource = "project"
	// SourceRepo is the repository's .kode.yaml: read-only, ask and deny only.
	SourceRepo RuleSource = "repo"
	// SourceSession is --allow and rules added for this session only.
	SourceSession RuleSource = "session"
)

// PermissionRule is one command prefix in one list of one source.
type PermissionRule struct {
	List   RuleList
	Prefix string
	Source RuleSource
}

const maxRulePrefixBytes = 256

// NormalizeRulePrefix collapses whitespace in a command prefix and rejects an
// empty, overlong or control-character prefix.
func NormalizeRulePrefix(raw string) (string, error) {
	p := strings.Join(strings.Fields(raw), " ")
	switch {
	case p == "":
		return "", errors.New("command prefix must not be empty")
	case len(p) > maxRulePrefixBytes:
		return "", fmt.Errorf("command prefix is longer than %d bytes", maxRulePrefixBytes)
	case strings.ContainsFunc(p, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar
	}):
		return "", errors.New("command prefix must not contain control characters")
	}
	return p, nil
}

// List returns the list l of p.
func (p *PermissionsConfig) List(l RuleList) *[]string {
	switch l {
	case RuleAsk:
		return &p.AskCommands
	case RuleDeny:
		return &p.DenyCommands
	default:
		return &p.AllowCommands
	}
}

// EditRule removes prefix from list from (when set) and adds it to list to
// (when set and not already there). Removing a prefix that is not listed is
// an error; nothing changes then. Slices are replaced, never written in place.
func (p *PermissionsConfig) EditRule(from, to RuleList, prefix string) error {
	if from != "" {
		cur := p.List(from)
		i := slices.IndexFunc(*cur, func(s string) bool { return samePrefix(s, prefix) })
		if i < 0 {
			return fmt.Errorf("%q is not in the %s list", prefix, from)
		}
		*cur = slices.Delete(slices.Clone(*cur), i, i+1)
	}
	if to != "" {
		cur := p.List(to)
		if !slices.ContainsFunc(*cur, func(s string) bool { return samePrefix(s, prefix) }) {
			*cur = append(slices.Clip(*cur), prefix)
		}
	}
	return nil
}

func samePrefix(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// projectPermissionsFile is permissions.yaml as it is stored.
type projectPermissionsFile struct {
	AllowCommands []string `yaml:"allow_commands"`
	AskCommands   []string `yaml:"ask_commands"`
	DenyCommands  []string `yaml:"deny_commands"`
}

// LoadProjectPermissions reads the rule lists of a project permissions.yaml.
// A missing or empty file has no rules.
func LoadProjectPermissions(path string) (PermissionsConfig, error) {
	if strings.TrimSpace(path) == "" {
		return PermissionsConfig{}, nil
	}
	raw, err := ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PermissionsConfig{}, nil
		}
		return PermissionsConfig{}, fmt.Errorf("read permissions file %s: %w", path, err)
	}
	return decodeProjectPermissions(raw, path)
}

func decodeProjectPermissions(raw []byte, path string) (PermissionsConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return PermissionsConfig{}, nil
	}
	var f projectPermissionsFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return PermissionsConfig{}, fmt.Errorf("decode permissions file %s: %w", path, err)
	}
	return PermissionsConfig{AllowCommands: f.AllowCommands, AskCommands: f.AskCommands, DenyCommands: f.DenyCommands}, nil
}

// EditPermissionRule applies PermissionsConfig.EditRule to the file of src:
// the permissions section of the user's config.yaml (SourceGlobal; the file
// must exist) or a project permissions.yaml (SourceProject; created when
// missing). Like the other config writers it edits YAML nodes, so comments
// and a symlinked file are kept, and writes only a result that loads.
func EditPermissionRule(path string, src RuleSource, from, to RuleList, prefix string) error {
	return EditPermissionRules(path, src, from, to, []string{prefix})
}

// EditPermissionRules is EditPermissionRule for several prefixes in one write.
func EditPermissionRules(path string, src RuleSource, from, to RuleList, prefixes []string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("no file to save %s rules in", src)
	}
	edit := func(m *yaml.Node) error {
		for _, p := range prefixes {
			if err := editRuleNodes(m, path, from, to, p); err != nil {
				return err
			}
		}
		return nil
	}
	switch src {
	case SourceGlobal:
		saved, err := editConfigRoot(path, "editing permissions", func(root *yaml.Node, _ Config) error {
			m, err := mappingSection(root, "permissions", path)
			if err != nil {
				return err
			}
			return edit(m)
		}, nil)
		if err == nil && !saved {
			err = fmt.Errorf("%s does not exist; /setup creates it", path)
		}
		return err
	case SourceProject:
		return editProjectPermissions(path, edit)
	default:
		return fmt.Errorf("%s rules cannot be edited", src)
	}
}

// editProjectPermissions edits permissions.yaml at path, creating it (0600,
// in a 0700 directory) when it does not exist yet.
func editProjectPermissions(path string, edit func(root *yaml.Node) error) error {
	target, perm, exists, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	var raw []byte
	if exists {
		if raw, err = readConfigFile(target); err != nil {
			return fmt.Errorf("read permissions file %s: %w", target, err)
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create permissions dir: %w", err)
	}
	doc, root, err := parseConfigDoc(raw, path)
	if err != nil {
		return err
	}
	if err := edit(root); err != nil {
		return err
	}
	data, err := encodeConfigDoc(doc, root, raw, path)
	if err != nil {
		return err
	}
	if _, err := decodeProjectPermissions(data, path); err != nil {
		return err
	}
	if err := atomicWriteFile(target, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}
	return nil
}

// editRuleNodes is PermissionsConfig.EditRule on the YAML mapping m that
// holds the *_commands lists.
func editRuleNodes(m *yaml.Node, path string, from, to RuleList, prefix string) error {
	if from != "" {
		seq, err := sequenceValue(m, from.key(), path)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(seq.Content, func(n *yaml.Node) bool { return samePrefix(n.Value, prefix) })
		if i < 0 {
			return fmt.Errorf("%q is not in %s of %s", prefix, from.key(), path)
		}
		seq.Content = slices.Delete(seq.Content, i, i+1)
		if len(seq.Content) == 0 {
			// "key: []": yaml.v3 writes an empty block list after a key's
			// line comment as broken YAML.
			seq.Style = yaml.FlowStyle
		}
	}
	if to != "" {
		seq, err := sequenceValue(m, to.key(), path)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(seq.Content, func(n *yaml.Node) bool { return samePrefix(n.Value, prefix) }) {
			seq.Style = 0
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: strings.Join(strings.Fields(prefix), " ")})
		}
	}
	return nil
}

// sequenceValue returns the list under key in mapping m, adding an empty one;
// "key:" with nothing after it counts as empty.
func sequenceValue(m *yaml.Node, key, path string) (*yaml.Node, error) {
	seq := mappingValue(m, key, yaml.SequenceNode)
	if seq.Kind == yaml.ScalarNode && seq.Tag == "!!null" {
		seq.Kind, seq.Tag, seq.Value, seq.Style = yaml.SequenceNode, "", "", 0
	}
	if seq.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("config %s: %s is not a list", path, key)
	}
	return seq, nil
}
