package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// mcpJSONWireServer is a server in .mcp.json, with the names that other MCP
// clients use, besides kode's own.
type mcpJSONWireServer struct {
	// Type must agree with command (stdio) or url (http).
	Type      string            `json:"type"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]Secret `json:"env"`
	EnvKeys   []string          `json:"env_keys"`
	URL       string            `json:"url"`
	Headers   map[string]Secret `json:"headers"`
	APIKeyEnv string            `json:"api_key_env"`
	OAuth     MCPOAuthConfig    `json:"oauth"`
	Enabled   *bool             `json:"enabled"`
	Disabled  bool              `json:"disabled"`
	Timeout   mcpJSONTimeout    `json:"timeout"`
}

// mcpJSONTimeout is a duration such as "30s", or a number of milliseconds as
// Claude Code writes it, where less than a second means nothing.
type mcpJSONTimeout Duration

func (d *mcpJSONTimeout) UnmarshalJSON(raw []byte) error {
	var ms float64
	if json.Unmarshal(raw, &ms) == nil {
		if ms >= 1000 {
			*d = mcpJSONTimeout(min(ms, float64(time.Hour.Milliseconds())) * float64(time.Millisecond))
		}
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	if text = strings.TrimSpace(text); text == "" {
		return nil
	}
	parsed, err := time.ParseDuration(text)
	*d = mcpJSONTimeout(parsed)
	return err
}

type mcpJSONWireDoc struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

// ParseAndResolveProjectMCPJSON decodes and validates a repository's .mcp.json
// (<= 1 MiB) and looks up what its servers take from the environment. Other
// clients write fields that kode does not know, so those are ignored, and a
// server that is not valid is left out alone; notices says so.
func ParseAndResolveProjectMCPJSON(raw []byte, cfg Config) (servers map[string]MCPServerConfig, notices []string, err error) {
	if len(raw) > maxConfigFileBytes {
		return nil, nil, fmt.Errorf(".mcp.json exceeds %d bytes", maxConfigFileBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil, errors.New(".mcp.json is empty")
	}
	var doc mcpJSONWireDoc
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("decode .mcp.json: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("decode .mcp.json: unexpected trailing JSON tokens")
	}
	if doc.MCPServers == nil {
		return nil, nil, errors.New("decode .mcp.json: missing \"mcpServers\" object")
	}

	ignored := unknownMembers(trimmed, reflect.TypeFor[mcpJSONWireDoc]())
	forbidden := cfg.forbiddenProjectMCPEnvKeys()
	servers = make(map[string]MCPServerConfig, len(doc.MCPServers))
	for _, name := range slices.Sorted(maps.Keys(doc.MCPServers)) {
		srv, err := parseMCPJSONServer(doc.MCPServers[name])
		if err == nil {
			one := MCPConfig{Servers: map[string]MCPServerConfig{name: srv}}
			resolveMCPConfigSecrets(&one, cfg.lookupEnvForMCP, false)
			srv = one.Servers[name]
			err = errors.Join(validateMCPConfig("mcp", one, true, forbidden)...)
		}
		if err != nil {
			notices = append(notices, fmt.Sprintf(".mcp.json: server %q is left out: %s", name, strings.ReplaceAll(err.Error(), "\n", "; ")))
			continue
		}
		servers[name] = srv
		ignored = append(ignored, unknownMembers(doc.MCPServers[name], reflect.TypeFor[mcpJSONWireServer]())...)
	}
	if len(ignored) > 0 {
		slices.Sort(ignored)
		notices = append(notices, ".mcp.json: ignored fields that kode does not know: "+strings.Join(slices.Compact(ignored), ", "))
	}
	return servers, notices, nil
}

func parseMCPJSONServer(raw json.RawMessage) (MCPServerConfig, error) {
	var ws mcpJSONWireServer
	if err := json.Unmarshal(raw, &ws); err != nil {
		return MCPServerConfig{}, err
	}
	switch strings.ToLower(strings.TrimSpace(ws.Type)) {
	case "":
	case "stdio":
		if strings.TrimSpace(ws.Command) == "" {
			return MCPServerConfig{}, errors.New("type stdio needs command")
		}
	case "http", "streamable-http", "streamable_http":
		if strings.TrimSpace(ws.URL) == "" {
			return MCPServerConfig{}, fmt.Errorf("type %s needs url", ws.Type)
		}
	default:
		return MCPServerConfig{}, fmt.Errorf("unsupported type %q (stdio or http)", ws.Type)
	}
	if ws.Disabled {
		ws.Enabled = new(bool)
	}
	return MCPServerConfig{
		Command:   ws.Command,
		Args:      ws.Args,
		EnvKeys:   ws.EnvKeys,
		SetEnv:    ws.Env,
		URL:       ws.URL,
		Headers:   ws.Headers,
		APIKeyEnv: ws.APIKeyEnv,
		OAuth:     ws.OAuth,
		Enabled:   ws.Enabled,
		Timeout:   Duration(ws.Timeout),
	}, nil
}

// unknownMembers returns the members of the JSON object raw that the struct t,
// or a struct in it, has no field for.
func unknownMembers(raw json.RawMessage, t reflect.Type) (unknown []string) {
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members) // whoever decodes it into t reports an error
	fields := reflect.VisibleFields(t)
	for name, value := range members {
		i := slices.IndexFunc(fields, func(f reflect.StructField) bool {
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			return strings.EqualFold(tag, name)
		})
		switch {
		case i < 0:
			unknown = append(unknown, name)
		case fields[i].Type.Kind() == reflect.Struct:
			for _, inner := range unknownMembers(value, fields[i].Type) {
				unknown = append(unknown, name+"."+inner)
			}
		}
	}
	return unknown
}
