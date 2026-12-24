package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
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

// DomainLists is every web domain rule list in the order kode shows them.
var DomainLists = []RuleList{RuleAllow, RuleDeny}

// MCPToolLists is every MCP tool rule list in the order kode shows them.
var MCPToolLists = []RuleList{RuleAllow, RuleDeny}

// key is the YAML key of the list: allow_commands, ask_commands, deny_commands.
func (l RuleList) key() string { return string(l) + "_commands" }

// domainKey is the YAML key of a web domain rule list: allow_domains, deny_domains.
func (l RuleList) domainKey() string { return string(l) + "_domains" }

// mcpToolKey is the YAML key of an MCP tool rule list: allow_mcp_tools, deny_mcp_tools.
func (l RuleList) mcpToolKey() string { return string(l) + "_mcp_tools" }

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

// DomainRule is one web domain in allow_domains or deny_domains of one source.
type DomainRule struct {
	List   RuleList
	Domain string
	Source RuleSource
}

// MCPToolRule is one mcp__<server>__<tool> entry in allow_mcp_tools or deny_mcp_tools of one source.
type MCPToolRule struct {
	List   RuleList
	Tool   string
	Source RuleSource
}

const (
	maxRulePrefixBytes = 256
	maxDomainBytes     = 253
	maxDomainLabelLen  = 63
)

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

// NormalizeDomain validates and canonicalizes a web domain or IP literal (lower-case,
// no trailing FQDN dot, no brackets, no port/path/credentials/wildcards/zones).
func NormalizeDomain(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(d, "[") && strings.HasSuffix(d, "]") {
		d = d[1 : len(d)-1]
	}
	d = strings.TrimSuffix(d, ".")
	switch {
	case d == "":
		return "", errors.New("domain must not be empty")
	case len(d) > maxDomainBytes:
		return "", fmt.Errorf("domain is longer than %d bytes", maxDomainBytes)
	case strings.ContainsFunc(d, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r) || r == unicode.ReplacementChar
	}):
		return "", errors.New("domain must not contain whitespace or control characters")
	case strings.ContainsAny(d, `/\?#@%*`):
		return "", errors.New("domain must be a bare host without scheme, path, credentials, zone, or wildcards")
	}
	if ip, err := netip.ParseAddr(d); err == nil {
		if ip.Zone() != "" {
			return "", errors.New("domain must not contain an IPv6 zone")
		}
		return ip.Unmap().String(), nil
	}
	if strings.ContainsRune(d, ':') {
		return "", errors.New("domain must not include a port")
	}
	for label := range strings.SplitSeq(d, ".") {
		if label == "" || len(label) > maxDomainLabelLen {
			return "", fmt.Errorf("invalid domain %q", d)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("invalid domain label %q", label)
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
				return "", fmt.Errorf("invalid character in domain %q", d)
			}
		}
	}
	return d, nil
}

func sameDomain(a, b string) bool {
	na, errA := NormalizeDomain(a)
	nb, errB := NormalizeDomain(b)
	if errA == nil && errB == nil {
		return na == nb
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// DomainList returns the web domain list l (RuleAllow or RuleDeny) of p.
func (p *PermissionsConfig) DomainList(l RuleList) *[]string {
	if l == RuleDeny {
		return &p.DenyDomains
	}
	return &p.AllowDomains
}

// EditDomain removes domain from list from (when set) and adds it to list to
// (when set and not already there).
func (p *PermissionsConfig) EditDomain(from, to RuleList, domain string) error {
	norm, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	if from != "" {
		if from != RuleAllow && from != RuleDeny {
			return fmt.Errorf("unsupported domain rule list %q", from)
		}
		cur := p.DomainList(from)
		i := slices.IndexFunc(*cur, func(s string) bool { return sameDomain(s, norm) })
		if i < 0 {
			return fmt.Errorf("%q is not in the %s domain list", norm, from)
		}
		*cur = slices.Delete(slices.Clone(*cur), i, i+1)
	}
	if to != "" {
		if to != RuleAllow && to != RuleDeny {
			return fmt.Errorf("unsupported domain rule list %q", to)
		}
		cur := p.DomainList(to)
		if !slices.ContainsFunc(*cur, func(s string) bool { return sameDomain(s, norm) }) {
			*cur = append(slices.Clip(*cur), norm)
		}
	}
	return nil
}

// projectPermissionsFile is permissions.yaml as it is stored.
type projectPermissionsFile struct {
	AllowCommands []string `yaml:"allow_commands"`
	AskCommands   []string `yaml:"ask_commands"`
	DenyCommands  []string `yaml:"deny_commands"`
	AllowDomains  []string `yaml:"allow_domains"`
	DenyDomains   []string `yaml:"deny_domains"`
	AllowMCPTools []string `yaml:"allow_mcp_tools,omitempty"`
	DenyMCPTools  []string `yaml:"deny_mcp_tools,omitempty"`
	DenyPaths     []string `yaml:"deny_paths,omitempty"`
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
	for i, d := range f.AllowDomains {
		norm, err := NormalizeDomain(d)
		if err != nil {
			return PermissionsConfig{}, fmt.Errorf("permissions file %s allow_domains[%d]: %w", path, i, err)
		}
		f.AllowDomains[i] = norm
	}
	for i, d := range f.DenyDomains {
		norm, err := NormalizeDomain(d)
		if err != nil {
			return PermissionsConfig{}, fmt.Errorf("permissions file %s deny_domains[%d]: %w", path, i, err)
		}
		f.DenyDomains[i] = norm
	}
	for i, t := range f.AllowMCPTools {
		norm, err := NormalizeMCPToolName(t)
		if err != nil {
			return PermissionsConfig{}, fmt.Errorf("permissions file %s allow_mcp_tools[%d]: %w", path, i, err)
		}
		f.AllowMCPTools[i] = norm
	}
	for i, t := range f.DenyMCPTools {
		norm, err := NormalizeMCPToolName(t)
		if err != nil {
			return PermissionsConfig{}, fmt.Errorf("permissions file %s deny_mcp_tools[%d]: %w", path, i, err)
		}
		f.DenyMCPTools[i] = norm
	}
	return PermissionsConfig{
		AllowCommands: f.AllowCommands,
		AskCommands:   f.AskCommands,
		DenyCommands:  f.DenyCommands,
		AllowDomains:  f.AllowDomains,
		DenyDomains:   f.DenyDomains,
		AllowMCPTools: f.AllowMCPTools,
		DenyMCPTools:  f.DenyMCPTools,
		DenyPaths:     f.DenyPaths,
	}, nil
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
	unlock, err := LockFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	target, perm, exists, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	var raw []byte
	if exists {
		if raw, err = readConfigFile(target); err != nil {
			return fmt.Errorf("read permissions file %s: %w", target, err)
		}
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
	if err := AtomicWriteFile(target, data, perm); err != nil {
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
			if len(seq.Content) == 0 {
				seq.Style = 0 // "[]" cannot stay: the list grows one rule per line
			}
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

// EditDomainRule adds, removes, or moves a web domain rule in config.yaml
// (SourceGlobal) or permissions.yaml (SourceProject), preserving YAML comments
// and symlinks.
func EditDomainRule(path string, src RuleSource, from, to RuleList, domain string) error {
	norm, err := NormalizeDomain(domain)
	if err != nil {
		return err
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("no file to save %s domain rules in", src)
	}
	edit := func(m *yaml.Node) error {
		return editDomainNodes(m, path, from, to, norm)
	}
	switch src {
	case SourceGlobal:
		saved, err := editConfigRoot(path, "editing web domain permissions", func(root *yaml.Node, _ Config) error {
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
		return fmt.Errorf("%s domain rules cannot be edited", src)
	}
}

func editDomainNodes(m *yaml.Node, path string, from, to RuleList, normDomain string) error {
	if from != "" {
		if from != RuleAllow && from != RuleDeny {
			return fmt.Errorf("unsupported domain rule list %q", from)
		}
		seq, err := sequenceValue(m, from.domainKey(), path)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(seq.Content, func(n *yaml.Node) bool { return sameDomain(n.Value, normDomain) })
		if i < 0 {
			return fmt.Errorf("%q is not in %s of %s", normDomain, from.domainKey(), path)
		}
		seq.Content = slices.Delete(seq.Content, i, i+1)
		if len(seq.Content) == 0 {
			seq.Style = yaml.FlowStyle
		}
	}
	if to != "" {
		if to != RuleAllow && to != RuleDeny {
			return fmt.Errorf("unsupported domain rule list %q", to)
		}
		seq, err := sequenceValue(m, to.domainKey(), path)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(seq.Content, func(n *yaml.Node) bool { return sameDomain(n.Value, normDomain) }) {
			if len(seq.Content) == 0 {
				seq.Style = 0 // "[]" cannot stay: the list grows one rule per line
			}
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: normDomain})
		}
	}
	return nil
}

func sameMCPTool(a, b string) bool {
	na, errA := NormalizeMCPToolName(a)
	nb, errB := NormalizeMCPToolName(b)
	if errA == nil && errB == nil {
		return na == nb
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// MCPToolList returns the MCP tool list l (RuleAllow or RuleDeny) of p.
func (p *PermissionsConfig) MCPToolList(l RuleList) *[]string {
	if l == RuleDeny {
		return &p.DenyMCPTools
	}
	return &p.AllowMCPTools
}

// EditMCPTool removes tool from list from (when set) and adds it to list to
// (when set and not already there).
func (p *PermissionsConfig) EditMCPTool(from, to RuleList, tool string) error {
	norm, err := NormalizeMCPToolName(tool)
	if err != nil {
		return err
	}
	if from != "" {
		if from != RuleAllow && from != RuleDeny {
			return fmt.Errorf("unsupported MCP tool rule list %q", from)
		}
		cur := p.MCPToolList(from)
		i := slices.IndexFunc(*cur, func(s string) bool { return sameMCPTool(s, norm) })
		if i < 0 {
			return fmt.Errorf("%q is not in the %s MCP tool list", norm, from)
		}
		*cur = slices.Delete(slices.Clone(*cur), i, i+1)
	}
	if to != "" {
		if to != RuleAllow && to != RuleDeny {
			return fmt.Errorf("unsupported MCP tool rule list %q", to)
		}
		cur := p.MCPToolList(to)
		if !slices.ContainsFunc(*cur, func(s string) bool { return sameMCPTool(s, norm) }) {
			*cur = append(slices.Clip(*cur), norm)
		}
	}
	return nil
}

// EditMCPToolRule adds, removes, or moves an mcp__<server>__<tool> rule in
// config.yaml (SourceGlobal) or permissions.yaml (SourceProject).
func EditMCPToolRule(path string, src RuleSource, from, to RuleList, tool string) error {
	norm, err := NormalizeMCPToolName(tool)
	if err != nil {
		return err
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("no file to save %s MCP tool rules in", src)
	}
	edit := func(m *yaml.Node) error {
		return editMCPToolNodes(m, path, from, to, norm)
	}
	switch src {
	case SourceGlobal:
		saved, err := editConfigRoot(path, "editing MCP tool permissions", func(root *yaml.Node, _ Config) error {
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
		return fmt.Errorf("%s MCP tool rules cannot be edited", src)
	}
}

func editMCPToolNodes(m *yaml.Node, path string, from, to RuleList, normTool string) error {
	if from != "" {
		if from != RuleAllow && from != RuleDeny {
			return fmt.Errorf("unsupported MCP tool rule list %q", from)
		}
		seq, err := sequenceValue(m, from.mcpToolKey(), path)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(seq.Content, func(n *yaml.Node) bool { return sameMCPTool(n.Value, normTool) })
		if i < 0 {
			return fmt.Errorf("%q is not in %s of %s", normTool, from.mcpToolKey(), path)
		}
		seq.Content = slices.Delete(seq.Content, i, i+1)
		if len(seq.Content) == 0 {
			seq.Style = yaml.FlowStyle
		}
	}
	if to != "" {
		if to != RuleAllow && to != RuleDeny {
			return fmt.Errorf("unsupported MCP tool rule list %q", to)
		}
		seq, err := sequenceValue(m, to.mcpToolKey(), path)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(seq.Content, func(n *yaml.Node) bool { return sameMCPTool(n.Value, normTool) }) {
			if len(seq.Content) == 0 {
				seq.Style = 0 // "[]" cannot stay: the list grows one rule per line
			}
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: normTool})
		}
	}
	return nil
}
