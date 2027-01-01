package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// movedKeyPrefix begins the names of the variables that credentials are moved to. What they
// hold counts as secret, whatever the rest of the name says.
const movedKeyPrefix = "KODE_MCP_"

// maxForeignConfigBytes bounds the file of another agent with its MCP servers. It holds
// much else there, such as what was typed in each project, and grows for years.
const maxForeignConfigBytes = 64 << 20

// ForeignServer is an MCP server in the configuration of another agent. Nothing of its
// values may be shown: Entry has a variable in the place of each that is not plainly harmless.
type ForeignServer struct {
	Name  string // as kode would call it
	Entry MCPServerConfig
	Here  bool   // it is set for the folder that kode works in, not for all
	Why   string // it cannot be taken over, and why
	// Without names what kode leaves out of the entry: settings that it does not know, and the
	// names of variables, as the other agent gives a server all of them.
	Without []string
	keys    []movedKey
}

// hiddenName stands for a name that looks like a credential.
const hiddenName = "(hidden)"

// movedKey is a value that goes to ~/.kode/.env, and the name that is asked for it.
type movedKey struct {
	variable string
	value    Secret
}

type foreignServers struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

// Shown are the variables and the headers that the server gets: with their values where these
// are harmless, and else only by name.
func (s ForeignServer) Shown() (env, headers []string) {
	each := func(values map[string]Secret) (out []string) {
		for _, name := range slices.Sorted(maps.Keys(values)) {
			if value := values[name].Value(); strings.Contains(value, "${"+movedKeyPrefix) {
				out = append(out, name+" (its value is hidden)")
			} else {
				out = append(out, name+"="+value)
			}
		}
		return out
	}
	headers = each(s.Entry.Headers)
	if id := s.Entry.OAuth.ClientID; id != "" {
		headers = append(headers, "signs in as the application "+id)
	}
	return each(s.Entry.SetEnv), headers
}

// ReadForeignServers reads the MCP servers that the JSON file at path, such as ~/.claude.json,
// has for all folders and for those in dirs. A missing file has none. isKey tells a text
// that looks like a credential by itself. homeDir has the .env that variables may come from.
func ReadForeignServers(path string, dirs []string, homeDir string, isKey func(text string) bool) ([]ForeignServer, error) {
	raw, err := ReadRegularFileMax(path, maxForeignConfigBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		foreignServers
		Projects map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New(filepath.Base(path) + ": " + plainJSONError(raw, err))
	}
	known, _ := dotEnvNames(filepath.Join(homeDir, ".env")) // what is wrong with it shows when it is written
	getEnv := func(name string) (string, bool) {
		if value, ok := os.LookupEnv(name); ok {
			return value, true
		}
		value, ok := known[name]
		return value, ok
	}
	var out []ForeignServer
	add := func(servers map[string]json.RawMessage, here bool) {
		before := len(out)
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			s := foreignServer(name, servers[name], getEnv, isKey)
			s.Here = here
			at := slices.IndexFunc(out, func(o ForeignServer) bool { return strings.EqualFold(o.Name, s.Name) })
			switch {
			case at >= before && s.Why == "":
				s = ForeignServer{Name: s.Name, Here: here, Why: "kode would call it like another one of these"}
			case at >= 0 && at < before:
				continue // that of the folder counts there, as in the file that it comes from
			}
			out = append(out, s)
		}
	}
	for _, dir := range dirs {
		var of foreignServers
		_ = json.Unmarshal(doc.Projects[dir], &of) // a folder that holds something else has none
		add(of.MCPServers, true)
	}
	add(doc.MCPServers, false)
	return out, nil
}

var notOfSlug = regexp.MustCompile(`[^A-Za-z0-9-]+`)

// foreignServer reads one entry. What is wrong with it is said without any of its values.
func foreignServer(name string, raw json.RawMessage, getEnv func(string) (string, bool), isKey func(string) bool) ForeignServer {
	likeAKey := func(name string) bool { return isKey(name) || longRun(name) || strings.Contains(name, "=") }
	if likeAKey(name) {
		return ForeignServer{Name: hiddenName, Why: "its name looks like a credential"}
	}
	s := ForeignServer{Name: strings.Trim(notOfSlug.ReplaceAllString(name, "-"), "-")}
	if s.Name == "" || len(s.Name) > maxMCPSlugBytes {
		return ForeignServer{Name: name, Why: "kode cannot use its name"}
	}
	if s.Why = foreignKind(raw); s.Why != "" {
		return s
	}
	entry, err := parseMCPJSONServer(raw)
	if err != nil {
		s.Why = "its entry is not as kode reads it"
		return s
	}
	k := &keyMover{keyPatterns: patterns(), server: s.Name, isKey: isKey}
	entry = k.take(entry)
	if k.why != "" {
		s.Why = k.why
		return s
	}
	check := MCPConfig{Servers: map[string]MCPServerConfig{s.Name: entry}}
	resolveMCPConfigSecrets(&check, func(name string) (string, bool) {
		if i := slices.IndexFunc(k.moved, func(m movedKey) bool { return m.variable == name }); i >= 0 {
			return k.moved[i].value.Value(), true
		}
		return getEnv(name)
	}, true)
	if err := errors.Join(validateMCPConfig("mcp", check, false, nil)...); err != nil {
		s.Why = strings.ReplaceAll(strings.ReplaceAll(err.Error(), "mcp.servers."+s.Name, "its entry"), "\n", "; ")
		return s
	}
	s.Entry, s.keys, s.Without = entry, k.moved, unknownMembers(raw, reflect.TypeFor[mcpJSONWireServer]())
	if len(entry.EnvKeys) > 0 {
		s.Without = append(s.Without, "env_keys")
	}
	if entry.APIKeyEnv != "" {
		s.Without = append(s.Without, "api_key_env")
	}
	for i, member := range s.Without {
		if likeAKey(member) {
			s.Without[i] = hiddenName
		}
	}
	slices.Sort(s.Without)
	return s
}

// foreignKind says why kode cannot run a server of this kind, or "".
func foreignKind(raw json.RawMessage) string {
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members) // what is wrong with it is said by who reads all of it
	var kind string
	_ = json.Unmarshal(members["type"], &kind)
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "stdio", "http", "streamable-http", "streamable_http":
	case "sse":
		return "it speaks the older SSE protocol, which kode does not"
	case "ws":
		return "it speaks WebSocket, which kode does not"
	default:
		return "the program that it comes from starts it itself"
	}
	for _, other := range []struct{ member, why string }{
		{"headersHelper", "a program makes its headers, which kode does not run"},
		{"cwd", "it runs in a folder of its own, which kode cannot set"},
		{"envFile", "it reads its variables from a file, which kode does not"},
	} {
		if members[other.member] != nil {
			return other.why
		}
	}
	var signIn map[string]json.RawMessage
	_ = json.Unmarshal(members["oauth"], &signIn)
	for member := range signIn {
		if member != "clientId" && member != "callbackPort" {
			return "its sign-in has settings that kode does not know"
		}
	}
	return ""
}

// UserMCPServers are the names under mcp.servers in <homeDir>/config.yaml as it is now.
func UserMCPServers(homeDir string) []string {
	path := filepath.Join(homeDir, "config.yaml")
	raw, err := readConfigFile(path)
	cfg := DefaultConfig()
	if err != nil || overlayYAML(raw, &cfg, path) != nil {
		return nil // SaveForeignServers says what is wrong with it
	}
	return slices.Sorted(maps.Keys(cfg.MCP.Servers))
}

// SaveForeignServers adds servers to mcp.servers of <homeDir>/config.yaml and their
// credentials to <homeDir>/.env, all of them or none. A server whose name is taken
// meanwhile is left alone, and so is a variable that has another value: it gets another
// name. It returns the names of those that were added.
func SaveForeignServers(homeDir string, servers []ForeignServer) (added []string, err error) {
	path, envPath := filepath.Join(homeDir, "config.yaml"), filepath.Join(homeDir, ".env")
	var keys []movedKey
	saved, err := editConfigRoot(path, "adding MCP servers", func(root *yaml.Node, old Config) error {
		mcp, err := mappingSection(root, "mcp", path)
		if err != nil {
			return err
		}
		section, err := mappingSection(mcp, "servers", path)
		if err != nil {
			return err
		}
		taken, err := dotEnvNames(envPath)
		if err != nil {
			return err
		}
		for _, s := range servers {
			clash := slices.ContainsFunc(slices.Concat(slices.Collect(maps.Keys(old.MCP.Servers)), added), func(name string) bool { return strings.EqualFold(name, s.Name) })
			if clash || s.Why != "" {
				continue
			}
			renamed := map[string]string{}
			for _, key := range s.keys {
				name := freeName(key.variable, func(name string) bool {
					value, is := taken[name]
					return is && value != key.value.Value()
				})
				if _, is := taken[name]; !is {
					taken[name] = key.value.Value()
					keys = append(keys, movedKey{variable: name, value: key.value})
				}
				renamed[key.variable] = name
			}
			entry := s.Entry.mapTexts(func(text string, _ bool) string { // all at once: one name may be that of another before
				return mcpVariable.ReplaceAllStringFunc(text, func(ref string) string {
					if name, is := renamed[mcpVariable.FindStringSubmatch(ref)[1]]; is {
						return "${" + name + "}"
					}
					return ref
				})
			})
			node, err := foreignServerNode(entry)
			if err != nil {
				return err
			}
			section.Content = append(section.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: yamlStrTag, Value: s.Name}, node)
			added = append(added, s.Name)
		}
		return nil
	}, func() (func() error, error) { return addDotEnvKeys(envPath, keys) })
	if err != nil {
		return nil, err
	}
	if !saved {
		return nil, fmt.Errorf("%s does not exist; /setup creates it", path)
	}
	return added, nil
}

// foreignServerNode is entry as config.yaml has it. Its values are written out, as no
// credential is left in them; a Secret would hide them.
func foreignServerNode(entry MCPServerConfig) (*yaml.Node, error) {
	plain := func(values map[string]Secret) map[string]string {
		out := make(map[string]string, len(values))
		for name, v := range values {
			out[name] = v.Value()
		}
		return out
	}
	var node yaml.Node
	err := node.Encode(struct {
		Command string            `yaml:"command,omitempty"`
		Args    []string          `yaml:"args,omitempty"`
		Env     map[string]string `yaml:"env,omitempty"`
		URL     string            `yaml:"url,omitempty"`
		Headers map[string]string `yaml:"headers,omitempty"`
		OAuth   MCPOAuthConfig    `yaml:"oauth,omitempty"`
		Enabled *bool             `yaml:"enabled,omitempty"`
		Timeout Duration          `yaml:"timeout,omitempty"`
	}{entry.Command, entry.Args, plain(entry.SetEnv), entry.URL, plain(entry.Headers), entry.OAuth, entry.Enabled, entry.Timeout})
	return &node, err
}

// dotEnvNames are the variables in the .env file at path, with their values.
func dotEnvNames(path string) (map[string]string, error) {
	names := map[string]string{}
	raw, err := readConfigFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return names, nil
	}
	for line := range strings.Lines(string(raw)) {
		if name, value, ok := dotEnvLine(line); ok {
			names[name] = dotEnvValue(value)
		}
	}
	return names, err
}

// addDotEnvKeys writes keys, and undo takes them all back.
func addDotEnvKeys(path string, keys []movedKey) (undo func() error, err error) {
	var undos []func() error
	undo = func() error {
		var errs []error
		for _, one := range slices.Backward(undos) {
			errs = append(errs, one())
		}
		return errors.Join(errs...)
	}
	for _, key := range keys {
		one, err := upsertDotEnvKey(path, key.variable, key.value.Value())
		if err != nil {
			return nil, errors.Join(fmt.Errorf("write %s: %w", path, err), undo())
		}
		undos = append(undos, one)
	}
	return undo, nil
}
