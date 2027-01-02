package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// SaveTUI sets ui.tui in the user's config.yaml at path, keeping the rest of
// the file and its comments. It never creates the file, since a missing
// config.yaml is what starts first-run setup; saved is false then. A
// symlinked config.yaml stays a symlink: the file it points at is rewritten
// and keeps its permission bits.
func SaveTUI(path, tui string) (saved bool, err error) {
	if tui != TUIFullscreen && tui != TUIClassic {
		return false, fmt.Errorf("ui.tui %q: want fullscreen or classic", tui)
	}
	return saveUISetting(path, "tui", tui)
}

// SavePromptSuggestions sets ui.prompt_suggestions like SaveTUI does ui.tui.
func SavePromptSuggestions(path, mode string) (saved bool, err error) {
	if mode, err = suggestionsMode(mode); err != nil {
		return false, err
	}
	return saveUISetting(path, "prompt_suggestions", mode)
}

func saveUISetting(path, key, value string) (saved bool, err error) {
	return saveChoice(path, "ui", key, value)
}

const (
	yamlStrTag  = "!!str"
	yamlBoolTag = "!!bool"
)

// SkipBypassWarningKey is the setting behind PermissionsConfig.SkipBypassWarning.
const SkipBypassWarningKey = "permissions.skip_bypass_warning"

// plainSettings are the settings of one word that SavePlainSetting changes, with
// their YAML tag.
var plainSettings = map[string]string{
	"permissions.default_mode": yamlStrTag,
	"permissions.sandbox":      yamlBoolTag,
	SkipBypassWarningKey:       yamlBoolTag,
	"ui.bell":                  yamlBoolTag,
	"ui.memory_graph":          yamlStrTag,
	"agent.keep_awake":         yamlBoolTag,
	"agents.open_by_default":   yamlBoolTag,
}

// SavePlainSetting sets one of plainSettings, such as ui.bell, like SaveTUI does ui.tui.
// The result has to load, which refuses a value that the setting does not have.
func SavePlainSetting(path, key, value string) (saved bool, err error) {
	section, name, _ := strings.Cut(key, ".")
	tag, known := plainSettings[key]
	if !known {
		return false, fmt.Errorf("%s is not changed here", key)
	}
	return saveScalar(path, section, name, tag, value)
}

// parseConfigDoc decodes config source raw into a YAML node tree for an
// edit that keeps comments; empty source yields an empty mapping.
func parseConfigDoc(raw []byte, path string) (*yaml.Node, *yaml.Node, error) {
	var doc yaml.Node
	var values any // refuses an alias within what it stands for
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, configError(path, raw, err)
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		return nil, nil, fmt.Errorf("config %s: %w", path, err)
	}
	doc = *spelledOut(&doc)
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Tag == "!!null" { // comments only, or "---"
		*root = yaml.Node{Kind: yaml.MappingNode, HeadComment: root.HeadComment, FootComment: root.FootComment}
	}
	if doc.Kind != yaml.DocumentNode || root.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("config %s: top level is not a mapping", path)
	}
	return &doc, root, nil
}

// spelledOut is a copy of n in which each alias is what it stands for: an edit of the
// one place would otherwise change the other, too.
func spelledOut(n *yaml.Node) *yaml.Node {
	c := *n
	if n.Kind == yaml.AliasNode {
		c = *n.Alias
		c.HeadComment, c.LineComment, c.FootComment = n.HeadComment, n.LineComment, n.FootComment
	}
	c.Anchor, c.Content = "", slices.Clone(c.Content)
	if c.Tag == "!!merge" {
		c.Tag = "" // it would be written out before the "<<"
	}
	for i, child := range c.Content {
		c.Content[i] = spelledOut(child)
	}
	return &c
}

// encodeConfigDoc encodes an edited node tree parsed from raw, keeping the
// blank lines between top-level sections.
func encodeConfigDoc(doc, root *yaml.Node, raw []byte, path string) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	data, err := restoreSectionBlankLines(raw, root, out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("encode config %s: %w", path, err)
	}
	return data, nil
}

// mappingSection returns the mapping under key in m, adding an empty one when
// key is missing; "key:" with nothing after it (or "key: ~") counts as empty.
func mappingSection(m *yaml.Node, key, path string) (*yaml.Node, error) {
	v := mappingValue(m, key, yaml.MappingNode)
	if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
		v.Kind, v.Tag, v.Value, v.Style = yaml.MappingNode, "", "", 0
	}
	if v.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config %s: %s is not a mapping", path, key)
	}
	return v, nil
}

// setScalar sets key in mapping m to a scalar, keeping the comment after it.
func setScalar(m *yaml.Node, key, tag, value string) {
	val := mappingValue(m, key, yaml.ScalarNode)
	*val = yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value, LineComment: val.LineComment}
}

// removeKey deletes key and its value from mapping m.
func removeKey(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = slices.Delete(m.Content, i, i+2)
			return
		}
	}
}

// restoreSectionBlankLines puts back the blank line before each top-level
// section that had one in src; yaml.v3 drops blank lines when it re-encodes.
// orig is the top-level mapping decoded from src, out the re-encoded file.
func restoreSectionBlankLines(src []byte, orig *yaml.Node, out []byte) ([]byte, error) {
	srcLines := strings.Split(string(src), "\n")
	blankBefore := make(map[string]bool)
	for i := 2; i < len(orig.Content); i += 2 {
		key := orig.Content[i]
		if n := sectionStartLine(key) - 1; n >= 1 && n <= len(srcLines) && strings.TrimSpace(srcLines[n-1]) == "" {
			blankBefore[key.Value] = true
		}
	}
	if len(blankBefore) == 0 {
		return out, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	root := doc.Content[0]
	outLines := strings.Split(string(out), "\n")
	// Bottom-up, so inserting a line keeps the earlier line numbers valid.
	for i := len(root.Content) - 2; i >= 2; i -= 2 {
		key := root.Content[i]
		start := sectionStartLine(key)
		if !blankBefore[key.Value] || start < 2 || start > len(outLines) || strings.TrimSpace(outLines[start-2]) == "" {
			continue
		}
		outLines = slices.Insert(outLines, start-1, "")
	}
	return []byte(strings.Join(outLines, "\n")), nil
}

// sectionStartLine is the 1-based line where a top-level key begins,
// counting its head comment.
func sectionStartLine(key *yaml.Node) int {
	if key.HeadComment == "" {
		return key.Line
	}
	return key.Line - strings.Count(key.HeadComment, "\n") - 1
}

// mappingValue returns the value node of key in mapping m, adding an empty
// one of kind when the key is missing.
func mappingValue(m *yaml.Node, key string, kind yaml.Kind) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	v := &yaml.Node{Kind: kind}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
	return v
}

// loadConfigBytes loads raw as the user's config.yaml the way Load does,
// without a project file. Required fields left empty in YAML fall back to the
// environment and sibling .env so edits succeed for env-backed configs without
// letting environment overrides mask invalid values written in YAML.
func loadConfigBytes(raw []byte, path string) (Config, error) {
	cfg := DefaultConfig()
	cfg.Models.Main.ContextWindow = 0 // finishLoad fills what the user leaves out
	if err := overlayYAML(raw, &cfg, path); err != nil {
		return Config{}, err
	}
	return finishLoad(cfg, envForUnsetFields(cfg, path))
}

func envForUnsetFields(cfg Config, path string) func(string) (string, bool) {
	allowed := map[string]bool{}
	if strings.TrimSpace(cfg.Providers[DefaultProvider].withDefaults().BaseURL) == "" {
		allowed["KODE_BASE_URL"] = true
	}
	if strings.TrimSpace(cfg.Models.Main.Model) == "" {
		allowed["KODE_MAIN_MODEL"] = true
	}
	if cfg.Remote.Mode == "sync" && strings.TrimSpace(cfg.Remote.URL) == "" {
		allowed["KODE_REMOTE_URL"] = true
	}
	if len(allowed) == 0 {
		return func(string) (string, bool) { return "", false }
	}
	var dotEnv map[string]string
	dotEnvLoaded := false
	return func(key string) (string, bool) {
		if !allowed[key] {
			return "", false
		}
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		if !dotEnvLoaded {
			dotEnvLoaded = true
			if path != "" {
				if parsed, err := parseDotEnvFile(filepath.Join(filepath.Dir(path), ".env")); err == nil {
					dotEnv = parsed
				}
			}
		}
		v, ok := dotEnv[key]
		return v, ok
	}
}
