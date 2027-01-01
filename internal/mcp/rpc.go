// Package mcp implements kode's Model Context Protocol client over stdio and
// Streamable HTTP transports, with strict schema validation, tool-poisoning
// digest pinning, OS-sandboxed project stdio servers, and per-tool authorization.
package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// MaxMCPFrameBytes caps a single JSON-RPC frame or HTTP response at 4 MiB.
	MaxMCPFrameBytes = 4 << 20
	// MaxToolsPerServer bounds the number of tools one MCP server may advertise.
	// GitHub, Atlassian or Google Workspace come with close to a hundred and more; once
	// they are many, the model looks tools up instead of having them in each request.
	MaxToolsPerServer = 512
	// MaxInputSchemaBytes caps a single tool's JSON Schema at 16 KiB.
	MaxInputSchemaBytes = 16 << 10
	// MaxInputSchemaDepth caps JSON nesting depth inside a tool's inputSchema.
	MaxInputSchemaDepth = 32
	// MaxToolDescriptionRunes caps sanitized tool and property descriptions.
	MaxToolDescriptionRunes = 400
	// UntrustedResultTag wraps every external MCP tool output returned to the model.
	UntrustedResultTag = "untrusted_mcp_result"

	mcpProtocolVersion = "2025-03-26"
	codeMethodNotFound = -32601
)

var (
	errClientClosed  = errors.New("mcp client is closed")
	errSessionGone   = errors.New("the MCP server ended this session")
	errFrameTooLarge = fmt.Errorf("mcp frame exceeds %d MiB limit", MaxMCPFrameBytes>>20)
)

// ServerSource identifies where an MCP server was configured.
type ServerSource string

const (
	SourceGlobal      ServerSource = "global"
	SourceProjectYAML ServerSource = "project (.kode.yaml)"
	SourceProjectJSON ServerSource = "project (.mcp.json)"
)

func (s ServerSource) IsProject() bool {
	return s == SourceProjectYAML || s == SourceProjectJSON
}

// TrustState describes whether an MCP server is approved and matches its pinned digests.
type TrustState string

const (
	TrustTrusted            TrustState = "trusted"
	TrustUntrusted          TrustState = "untrusted"
	TrustDefinitionModified TrustState = "definition modified — re-trust required"
	TrustToolsModified      TrustState = "tools or prompts modified — re-trust required"
)

// ConnState reports the active runtime state of an MCP server.
type ConnState string

const (
	ConnDisconnected ConnState = "disconnected"
	ConnConnected    ConnState = "connected"
	ConnDisabled     ConnState = "disabled"
	ConnBlocked      ConnState = "blocked"
	ConnError        ConnState = "error"
)

// ToolInfo holds one validated, sanitized tool exposed by an MCP server.
type ToolInfo struct {
	RawName     string
	ExposedName string
	Description string
	Parameters  json.RawMessage
	resources   bool // kode's own tool for the resources of the server
}

// ServerStatus summarizes one configured MCP server for /mcp and /doctor.
type ServerStatus struct {
	Name        string
	Source      ServerSource
	Transport   string
	Endpoint    string
	AuthSummary string
	Enabled     bool
	Trust       TrustState
	State       ConnState
	Error       string
	TakesSignIn bool
	Offline     bool // trusted, but its sandbox has no network
	Tools       []ToolInfo
	LeftOut     []string // the tools that cannot be used, and why
	Prompts     []PromptInfo
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcOutgoing struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
}

// cancelNotice tells a server that nobody waits for call id any more.
func cancelNotice(id int64) rpcOutgoing {
	return rpcOutgoing{
		JSONRPC: "2.0",
		Method:  "notifications/cancelled",
		Params:  map[string]any{"requestId": id, "reason": "request cancelled or timed out"},
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

type wireToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (t wireToolDef) same(other wireToolDef) bool {
	return t.Name == other.Name && t.Description == other.Description && bytes.Equal(t.InputSchema, other.InputSchema)
}

type wireContentItem struct {
	Type     string               `json:"type"`
	Text     string               `json:"text,omitempty"`
	Data     string               `json:"data,omitempty"`
	MimeType string               `json:"mimeType,omitempty"`
	Resource *wireResourceContent `json:"resource,omitempty"`
	// of a resource_link
	URI  string `json:"uri,omitempty"`
	Name string `json:"name,omitempty"`
}

type wireResourceContent struct {
	URI      string `json:"uri,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

type wireCallToolResult struct {
	Content    []wireContentItem `json:"content"`
	Structured json.RawMessage   `json:"structuredContent,omitempty"`
	IsError    bool              `json:"isError,omitempty"`
}

func parseRPCID(raw json.RawMessage) (int64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var id int64
	if err := json.Unmarshal([]byte(trimmed), &id); err == nil {
		return id, true
	}
	var strID string
	if err := json.Unmarshal([]byte(trimmed), &strID); err == nil {
		if parsed, pErr := strconv.ParseInt(strings.TrimSpace(strID), 10, 64); pErr == nil {
			return parsed, true
		}
	}
	return 0, false
}

func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "kode",
			"version": "1.0.0",
		},
	}
}
