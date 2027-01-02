package config

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	yamlUnknown = regexp.MustCompile(`^line (\d+): field (\S+) not found in type (.+)$`)
	yamlMisfit  = regexp.MustCompile("(?s)^line (\\d+): cannot unmarshal (!!\\w+)(?: `(.*)`)? into (.+)$")
	yamlSyntax  = regexp.MustCompile(`^yaml: (?:line \d+: )?`)
)

// configError tells what is wrong with the configuration raw in the words of the file and
// not in those of its decoder: the line, the setting and what belongs there.
func configError(path string, raw []byte, err error) error {
	return fmt.Errorf("%s cannot be used:\n  %s", path, strings.Join(plainYAMLErrors(raw, err), "\n  "))
}

// wrongChoice is the error of a setting that takes only some words.
func wrongChoice(name, value string, choices []string) error {
	last := len(choices) - 1
	return fmt.Errorf("%s is %q, and should be %s or %s", name, value, strings.Join(choices[:last], ", "), choices[last])
}

// PadHeader is header, the YAML at the top of text, with a blank line for each line of
// text before it, so that its decoder counts the lines as the file does.
func PadHeader(text, header string) string {
	return strings.Repeat("\n", strings.Count(text[:max(0, strings.Index(text, header))], "\n")) + header
}

// HeaderError is configError for such a header.
func HeaderError(padded string, err error) error {
	return errors.New("frontmatter: " + strings.Join(plainYAMLErrors([]byte(padded), err), "; "))
}

// maxMisfits is how many mistakes of one file are told: each takes a look through all of its
// settings, and a file from a repository may hold a hundred thousand.
const maxMisfits = 10

func plainYAMLErrors(raw []byte, err error) (said []string) {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil {
		return []string{plainSyntax(raw, err.Error())}
	}
	found := []string{err.Error()}
	if misfits, ok := errors.AsType[*yaml.TypeError](err); ok {
		found = misfits.Errors
	}
	all := settingsOf(&doc, "")
	for _, e := range found[:min(len(found), maxMisfits)] {
		said = append(said, plainMisfit(all, e))
	}
	if more := len(found) - len(said); more > 0 {
		said = append(said, fmt.Sprintf("and %d more", more))
	}
	return said
}

// setting is a value of a configuration file and where it stands.
type setting struct {
	path  string // models.main.context_window, "" for the whole file
	line  int    // of its name
	value *yaml.Node
}

func settingsOf(n *yaml.Node, path string) []setting {
	var all []setting
	add := func(name string, line int, value *yaml.Node) {
		at := strings.TrimPrefix(path+"."+name, ".")
		all = append(append(all, setting{at, line, value}), settingsOf(value, at)...)
	}
	switch n.Kind {
	case yaml.DocumentNode:
		all = append(all, setting{"", n.Content[0].Line, n.Content[0]})
		all = append(all, settingsOf(n.Content[0], "")...)
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			add(n.Content[i].Value, n.Content[i].Line, n.Content[i+1])
		}
	case yaml.SequenceNode:
		for i, item := range n.Content {
			add(strconv.Itoa(i+1), item.Line, item)
		}
	}
	return all
}

func plainMisfit(all []setting, said string) string {
	if m := yamlUnknown.FindStringSubmatch(said); m != nil {
		name, section := m[2], ""
		for _, s := range all {
			if inside, found := strings.CutSuffix(s.path, "."+name); found && strconv.Itoa(s.line) == m[1] {
				section = " in " + inside
			}
		}
		return fmt.Sprintf("line %s: there is no setting %q%s%s", m[1], name, section, meantSetting(name, keysOfType(m[3])))
	}
	if m := yamlMisfit.FindStringSubmatch(said); m != nil {
		for _, s := range all {
			if strconv.Itoa(s.value.Line) != m[1] || s.value.ShortTag() != m[2] || m[3] != "" && !strings.HasPrefix(s.value.Value, strings.TrimSuffix(m[3], "...")) {
				continue
			}
			what := s.path
			if what == "" {
				what = "the file"
			}
			return fmt.Sprintf("line %s: %s is %s, and should be %s", m[1], what, plainValue(s.value), plainType(m[4]))
		}
	}
	return said
}

func plainValue(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "a group of settings"
	case yaml.SequenceNode:
		return "a list"
	}
	return strconv.Quote(n.Value)
}

func plainType(name string) string {
	switch {
	case strings.HasPrefix(name, "[]"):
		return "a list, as in [one, two]"
	case strings.HasPrefix(name, "int"), strings.HasPrefix(name, "uint"):
		return "a whole number"
	case strings.HasPrefix(name, "float"):
		return "a number"
	case name == "bool":
		return "true or false"
	case name == "string":
		return "a text"
	case name == "config.Duration":
		return "a time such as 30s, 10m or 2h"
	}
	return `a group of settings, each as "name: value"`
}

// meantSetting ends the sentence about a setting that does not exist with the one that was
// probably meant, or with all there are.
func meantSetting(name string, keys []string) string {
	plain := func(s string) string { return strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(s)) }
	meant := Nearest(name, keys)
	for _, k := range keys {
		if meant == "" && len(name) > 2 && (strings.Contains(plain(k), plain(name)) || strings.Contains(plain(name), plain(k))) {
			meant = k
		}
	}
	switch {
	case meant != "":
		return "; did you mean " + meant + "?"
	case len(keys) == 0:
		return ""
	}
	return "; there are " + strings.Join(keys, ", ")
}

// keysOfType are the settings of the group that is decoded into the type of that name.
func keysOfType(name string) (keys []string) {
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || t.Kind() == reflect.Slice {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return
		}
		seen[t] = true
		for f := range t.Fields() {
			key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if t.String() == name && key != "" && key != "-" {
				keys = append(keys, key)
			}
			walk(f.Type)
		}
	}
	walk(reflect.TypeFor[Config]())
	walk(reflect.TypeFor[projectConfig]())
	walk(reflect.TypeFor[projectPermissionsFile]())
	return keys
}

// plainSyntax tells where raw stops being YAML. The decoder often names the line on which
// the group began, so the line is the one after the longest beginning that can be read.
func plainSyntax(raw []byte, said string) string {
	lines := bytes.SplitAfter(raw, []byte("\n"))
	for i, l := range lines {
		if indent := l[:len(l)-len(bytes.TrimLeft(l, " \t"))]; bytes.ContainsRune(indent, '\t') && len(bytes.TrimSpace(l)) > 0 {
			return fmt.Sprintf("line %d: a tab stands before the text; YAML takes only blanks there", i+1)
		}
	}
	good := min(len(lines), 2000)
	for ; good > 0; good-- {
		if yaml.Unmarshal(bytes.Join(lines[:good], nil), new(yaml.Node)) == nil {
			break
		}
	}
	return fmt.Sprintf("line %d: this is not YAML any more; look at how far the line is indented, and at quotes, brackets and colons (%s)",
		min(good+1, len(lines)), yamlSyntax.ReplaceAllString(said, ""))
}
