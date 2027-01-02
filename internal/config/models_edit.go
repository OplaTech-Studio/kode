package config

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const maxModelNameBytes = 256

// yamlFloatTag is the YAML tag of a scalar that is read as a float.
const yamlFloatTag = "!!float"

// CheckModelName accepts a model name kode can save and send: not empty, at
// most 256 bytes, without whitespace, control or format characters.
func CheckModelName(name string) error {
	if name == "" {
		return errors.New("model name must not be empty")
	}
	if len(name) > maxModelNameBytes {
		return fmt.Errorf("model name is longer than %d bytes", maxModelNameBytes)
	}
	if strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar
	}) {
		return errors.New("model name must not contain spaces or control characters")
	}
	return nil
}

// SaveModelChoice adds spec to models.choices in the user's config.yaml at
// path, or updates the entry for the same model (any case). Like SaveTUI it
// keeps comments and a symlinked file, never creates the file (saved is false
// then) and writes only a result that loads.
func SaveModelChoice(path string, spec ModelSpec) (saved bool, err error) {
	if err := CheckModelName(spec.Model); err != nil {
		return false, err
	}
	return editConfigFile(path, "adding "+spec.Model+" to models.choices", func(models *yaml.Node, _ Config) error {
		seq, err := choicesSeq(models, path)
		if err != nil {
			return err
		}
		if i := choiceIndex(seq, spec); i >= 0 {
			setModelFields(seq.Content[i], spec)
			return nil
		}
		seq.Content = append(seq.Content, newModelNode(spec))
		return nil
	})
}

// CompleteModel adds to what the config.yaml at path says of the model of spec what spec knows and
// the file does not: its prices, its reasoning levels, and that it reads images. What the user has
// written there stays, also where it says no. It returns the model as the file has it then, or spec
// where the file does not have it.
func CompleteModel(path string, spec ModelSpec) (ModelSpec, error) {
	done, complete := spec, errors.New("there is nothing to add")
	_, err := editConfigFile(path, "completing "+spec.Model, func(models *yaml.Node, old Config) error {
		nodes := modelNodes(models, old, spec)
		added, known := false, newModelNode(spec)
		for i, n := range nodes {
			changed, got, err := completeModelNode(n, known, spec.Efforts, old)
			if err != nil {
				return err
			}
			added = added || changed
			if i == 0 {
				done = got
			}
		}
		if !added {
			return complete
		}
		return nil
	})
	if errors.Is(err, complete) {
		err = nil
	}
	if err != nil {
		return spec, err
	}
	return done, nil
}

func modelNodes(models *yaml.Node, old Config, spec ModelSpec) []*yaml.Node {
	var nodes []*yaml.Node
	for _, role := range []struct {
		key  string
		spec ModelSpec
	}{{"main", old.Models.Main}, {"strong", old.Models.Strong}} {
		if role.spec.Same(spec) && hasKey(models, role.key) {
			nodes = append(nodes, mappingValue(models, role.key, yaml.MappingNode))
		}
	}
	if hasKey(models, "choices") {
		seq := mappingValue(models, "choices", yaml.SequenceNode)
		if i := choiceIndex(seq, spec); i >= 0 {
			nodes = append(nodes, seq.Content[i])
		}
	}
	return nodes
}

func completeModelNode(n, known *yaml.Node, efforts []string, old Config) (added bool, got ModelSpec, err error) {
	if err := n.Decode(&got); err != nil {
		return false, ModelSpec{}, err
	}
	for _, key := range []string{"pricing", "efforts", "vision"} {
		if !hasKey(known, key) || hasKey(n, key) {
			continue
		}
		if key == "efforts" && got.ReasoningEffort != "" && !slices.Contains(efforts, got.ReasoningEffort) {
			continue
		}
		value := *mappingValue(known, key, yaml.ScalarNode)
		*mappingValue(n, key, value.Kind) = value
		added = true
	}
	if added {
		got = ModelSpec{}
		if err := n.Decode(&got); err != nil {
			return false, ModelSpec{}, err
		}
	}
	old.fillKnownModel(&got)
	return added, got, nil
}

// RemoveModelChoice drops spec from models.choices, and from the fallbacks of
// models.main, in the config.yaml at path; a model that is not listed is an error. A
// namesake does not become a fallback in its place: nobody has chosen its provider.
func RemoveModelChoice(path string, spec ModelSpec) (saved bool, err error) {
	return editConfigFile(path, "removing "+spec.Model+" from models.choices", func(models *yaml.Node, old Config) error {
		seq, err := choicesSeq(models, path)
		if err != nil {
			return err
		}
		i := choiceIndex(seq, spec)
		if i < 0 {
			return fmt.Errorf("%s is not in models.choices", spec.Model)
		}
		seq.Content = slices.Delete(seq.Content, i, i+1)
		rest := ModelsConfig{Choices: slices.DeleteFunc(slices.Clone(old.Models.Choices), spec.Same)}
		left := slices.DeleteFunc(slices.Clone(old.Models.Main.Fallbacks), func(name string) bool {
			was, ok := old.Models.Backup(name)
			_, stays := rest.FindChoice(name)
			return ok && was.Same(spec) || !stays
		})
		if len(left) == len(old.Models.Main.Fallbacks) {
			return nil
		}
		return setFallbacks(models, path, left)
	})
}

// ToggleFallback adds spec to or removes it from models.main.fallbacks on the
// list read under the config file lock, so concurrent sessions keep each
// other's backups. When add is true, spec joins models.choices if not already
// listed. It returns the saved fallback list when saved is true.
func ToggleFallback(path string, spec ModelSpec, add bool) (names []string, saved bool, err error) {
	if add {
		if err := CheckModelName(spec.Model); err != nil {
			return nil, false, err
		}
	}
	saved, err = editConfigFile(path, "setting models.main.fallbacks", func(models *yaml.Node, old Config) error {
		cur := slices.Clone(old.Models.Main.Fallbacks)
		if add {
			if first, named := old.Models.Backup(spec.Model); named && !first.Same(spec) {
				return fmt.Errorf("%s of %s is already listed before it", spec.Model, cmp.Or(first.Provider, DefaultProvider))
			}
			if !old.Models.Offers(spec) {
				seq, err := choicesSeq(models, path)
				if err != nil {
					return err
				}
				seq.Content = append(seq.Content, newModelNode(spec))
			}
			if !slices.ContainsFunc(cur, func(n string) bool { return strings.EqualFold(strings.TrimSpace(n), spec.Model) }) {
				cur = append(cur, spec.Model)
			}
		} else {
			cur = slices.DeleteFunc(cur, func(n string) bool {
				return strings.EqualFold(strings.TrimSpace(n), spec.Model)
			})
		}
		if err := setFallbacks(models, path, cur); err != nil {
			return err
		}
		names = cur
		return nil
	})
	if err != nil || !saved {
		return nil, saved, err
	}
	return names, true, nil
}

func setFallbacks(models *yaml.Node, path string, names []string) error {
	main, err := mappingSection(models, "main", path)
	if err != nil {
		return err
	}
	setStrings(main, "fallbacks", names)
	return nil
}

// SaveTierModel points models.<tier>, strong or fast, at spec.
func SaveTierModel(path, tier string, spec ModelSpec) (saved bool, err error) {
	if err := CheckModelName(spec.Model); err != nil {
		return false, err
	}
	if tier == "fast" { // it never takes images and offers no levels
		spec.Vision, spec.Efforts = false, nil
	}
	return editConfigFile(path, "setting models."+tier, func(models *yaml.Node, _ Config) error {
		role, err := mappingSection(models, tier, path)
		if err != nil {
			return err
		}
		setModelFields(role, spec)
		return nil
	})
}

// SaveMainModel makes spec models.main. The model it replaces is added to
// models.choices when it is not listed there, so /model still offers it.
func SaveMainModel(path string, spec ModelSpec) (saved bool, err error) {
	if err := CheckModelName(spec.Model); err != nil {
		return false, err
	}
	return editConfigFile(path, "setting models.main", func(models *yaml.Node, old Config) error {
		if prev := old.Models.Main; prev.Model != "" && !prev.Same(spec) && !old.Models.Offers(prev) {
			seq, err := choicesSeq(models, path)
			if err != nil {
				return err
			}
			seq.Content = append(seq.Content, newModelNode(prev))
		}
		main, err := mappingSection(models, "main", path)
		if err != nil {
			return err
		}
		setModelFields(main, spec)
		return nil
	})
}

// editConfigFile applies edit to the models mapping of the config.yaml at
// path (old is the file as kode loads it) and writes the result atomically,
// after checking it with the same steps Load runs.
func editConfigFile(path, what string, edit func(models *yaml.Node, old Config) error) (bool, error) {
	return editConfigRoot(path, what, func(root *yaml.Node, old Config) error {
		models, err := mappingSection(root, "models", path)
		if err != nil {
			return err
		}
		return edit(models, old)
	}, nil)
}

func lockConfigTarget(path string) (target string, perm fs.FileMode, exists bool, unlock func(), err error) {
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, fs.ErrNotExist) {
		return "", 0, false, func() {}, nil
	}
	unlockPath, err := LockFile(path)
	if err != nil {
		return "", 0, false, nil, err
	}
	target, perm, exists, err = resolveWriteTarget(path)
	if err != nil || !exists {
		unlockPath()
		return "", 0, false, func() {}, err
	}
	unlockDir, err := lockDirBlocking(filepath.Dir(target))
	if err != nil {
		unlockPath()
		return "", 0, false, nil, err
	}
	return target, perm, true, func() {
		unlockDir()
		unlockPath()
	}, nil
}

// editConfigRoot is editConfigFile over the whole top-level mapping. A
// non-nil beforeWrite runs once the edited file has passed the Load checks
// and before it replaces the old one; the undo it returns runs when that
// write fails, so a change to another file (~/.kode/.env) is put back. The lock
// of config.yaml covers .env too.
func editConfigRoot(path, what string, edit func(root *yaml.Node, old Config) error, beforeWrite func() (undo func() error, err error)) (bool, error) {
	target, perm, exists, unlock, err := lockConfigTarget(path)
	if err != nil || !exists {
		return false, err
	}
	defer unlock()
	raw, err := readConfigFile(target)
	if err != nil {
		return false, fmt.Errorf("read config %s: %w", target, err)
	}
	old := DefaultConfig()
	old.Models.Main.ContextWindow = 0 // fillKnownModels fills what the file leaves out
	if err := overlayYAML(raw, &old, path); err != nil {
		return false, err
	}
	old.fillKnownModels()
	old.Tools.deferTheRest()
	doc, root, err := parseConfigDoc(raw, path)
	if err != nil {
		return false, err
	}
	if err := edit(root, old); err != nil {
		return false, err
	}
	data, err := encodeConfigDoc(doc, root, raw, path)
	if err != nil {
		return false, err
	}
	if _, err := loadConfigBytes(data, path); err != nil {
		return false, fmt.Errorf("config %s after %s: %w", path, what, err)
	}
	undo := func() error { return nil }
	if beforeWrite != nil {
		if undo, err = beforeWrite(); err != nil {
			return false, err
		}
	}
	if err := AtomicWriteFile(target, data, perm); err != nil {
		err = fmt.Errorf("write %s: %w", target, err)
		if undoErr := undo(); undoErr != nil {
			err = errors.Join(err, fmt.Errorf("restore .env: %w", undoErr))
		}
		return false, err
	}
	return true, nil
}

// choicesSeq returns the models.choices sequence, adding an empty one.
func choicesSeq(models *yaml.Node, path string) (*yaml.Node, error) {
	seq, err := sequenceValue(models, "choices", path)
	if err != nil {
		return nil, fmt.Errorf("config %s: models.choices is not a list", path)
	}
	return seq, nil
}

// choiceIndex is the index of the entry in seq for spec, or -1.
func choiceIndex(seq *yaml.Node, spec ModelSpec) int {
	return slices.IndexFunc(seq.Content, func(n *yaml.Node) bool {
		if n.Kind != yaml.MappingNode {
			return false
		}
		var entry ModelSpec
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch n.Content[i].Value {
			case "model":
				entry.Model = n.Content[i+1].Value
			case "provider":
				entry.Provider = n.Content[i+1].Value
			}
		}
		return entry.Same(spec)
	})
}

func newModelNode(spec ModelSpec) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode}
	setModelFields(n, spec)
	return n
}

// setModelFields writes spec into a models.<role> or choices entry mapping,
// removing the fields spec leaves unset so nothing of the previous model stays.
func setModelFields(n *yaml.Node, spec ModelSpec) {
	provider := spec.Provider
	if provider == "" {
		provider = "default"
	}
	setScalar(n, "provider", "!!str", provider)
	setScalar(n, "model", "!!str", spec.Model)
	setScalar(n, "context_window", "!!int", strconv.Itoa(spec.ContextWindow))
	if p := spec.Pricing; p != (ModelPricing{}) && !p.isDeepSeeks(spec.Model) {
		*mappingValue(n, "pricing", yaml.MappingNode) = *pricingNode(p)
	} else {
		removeKey(n, "pricing")
	}
	if spec.ReasoningEffort != "" {
		setScalar(n, "reasoning_effort", "!!str", spec.ReasoningEffort)
	} else {
		removeKey(n, "reasoning_effort")
	}
	setStrings(n, "efforts", spec.Efforts)
	if spec.Vision {
		setScalar(n, "vision", "!!bool", "true")
	} else {
		removeKey(n, "vision")
	}
}

// setStrings makes key of n the list of values, and leaves it out when there is none.
func setStrings(n *yaml.Node, key string, values []string) {
	if len(values) == 0 {
		removeKey(n, key)
		return
	}
	list := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
	for _, v := range values {
		list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v})
	}
	*mappingValue(n, key, yaml.SequenceNode) = *list
}

func pricingNode(p ModelPricing) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
	setScalar(n, "input_per_1m", yamlFloatTag, formatRate(p.InputPer1M))
	if p.CachedPer1M > 0 {
		setScalar(n, "cached_per_1m", yamlFloatTag, formatRate(p.CachedPer1M))
	}
	if p.CacheWritePer1M > 0 {
		setScalar(n, "cache_write_per_1m", yamlFloatTag, formatRate(p.CacheWritePer1M))
	}
	setScalar(n, "output_per_1m", yamlFloatTag, formatRate(p.OutputPer1M))
	if long := p.LongPrompt; long != nil {
		rates := pricingNode(long.ModelPricing)
		setScalar(rates, "above_tokens", "!!int", strconv.Itoa(long.AboveTokens))
		*mappingValue(n, "long_prompt", yaml.MappingNode) = *rates
	}
	if p.Peak != nil {
		rates := pricingNode(p.Peak.ModelPricing)
		hours := &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
		for _, h := range p.Peak.Hours {
			hours.Content = append(hours.Content, &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle, Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(h[0])}, {Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(h[1])},
			}})
		}
		*mappingValue(rates, "utc_hours", yaml.SequenceNode) = *hours
		*mappingValue(n, "peak", yaml.MappingNode) = *rates
	}
	return n
}

// formatRate writes a rate as a YAML float that reads back unchanged.
func formatRate(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}
