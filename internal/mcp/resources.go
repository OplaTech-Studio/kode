package mcp

// The resources of a server, which one tool of kode's lists and reads.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// resourceTool is the name under each server, so that the permission rules
	// and hooks for the tools of a server hold for its resources too.
	resourceTool        = "mcp_resource"
	maxListedResources  = 500
	resourceDescription = "List the resources of the MCP server %s, or read one by its uri."
)

var resourceSchema = json.RawMessage(`{"type":"object","properties":{"uri":{"type":"string","description":"The resource to read; without it, the resources are listed"}}}`)

// withResourceTool adds the tool that reads the resources of server, unless the
// server has a tool of that name or its own name leaves no room for one.
func withResourceTool(server string, infos []ToolInfo) []ToolInfo {
	name, err := config.FormatMCPToolName(server, resourceTool)
	if err != nil || slices.ContainsFunc(infos, func(ti ToolInfo) bool { return ti.ExposedName == name }) {
		return infos
	}
	return append(infos, ToolInfo{
		RawName: resourceTool, ExposedName: name, Description: fmt.Sprintf(resourceDescription, server), Parameters: resourceSchema, resources: true,
	})
}

type wireResource struct {
	URI         string `json:"uri"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

func (r wireResource) line(scrub func(string) string) string {
	line := ui.ClipOneLine(applyScrub(scrub, r.URI+r.URITemplate), 512)
	if r.Name != "" {
		line += "  " + ui.ClipOneLine(applyScrub(scrub, r.Name), 80)
	}
	if r.MimeType != "" {
		line += " (" + ui.ClipOneLine(applyScrub(scrub, r.MimeType), 80) + ")"
	}
	if r.Description != "" {
		line += ": " + ui.ClipOneLine(applyScrub(scrub, r.Description), 200)
	}
	return line
}

// useResources does what the resource tool is asked for.
func useResources(ctx context.Context, c rpcConn, args json.RawMessage, scrub func(string) string) (wireCallToolResult, error) {
	var a struct {
		URI string `json:"uri"`
	}
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return wireCallToolResult{}, errors.New("invalid arguments: want {\"uri\": \"...\"} or {}")
		}
	}
	if uri := strings.TrimSpace(a.URI); uri != "" {
		return readResource(ctx, c, uri)
	}
	return listResources(ctx, c, scrub)
}

func listResources(ctx context.Context, c rpcConn, scrub func(string) string) (wireCallToolResult, error) {
	found, complete, err := listAll[wireResource](ctx, c, "resources/list", "resources", maxListedResources)
	if err != nil {
		return wireCallToolResult{}, err
	}
	var b strings.Builder
	write := func(list []wireResource, complete bool) {
		for _, r := range list {
			b.WriteString(r.line(scrub) + "\n")
		}
		if !complete {
			_, _ = fmt.Fprintf(&b, "[the server has more; these are the first %d]\n", len(list))
		}
	}
	write(found, complete)
	// A server need not know of templates.
	templates, complete, err := listAll[wireResource](ctx, c, "resources/templates/list", "resourceTemplates", maxListedResources)
	if err != nil && !errors.As(err, new(*rpcError)) {
		return wireCallToolResult{}, err
	}
	if len(templates) > 0 {
		b.WriteString("\nresources whose uri has parts in braces to fill in:\n")
		write(templates, complete)
	}
	if b.Len() == 0 {
		b.WriteString("the server has no resources now")
	}
	return wireCallToolResult{Content: []wireContentItem{{Type: "text", Text: b.String()}}}, nil
}

func readResource(ctx context.Context, c rpcConn, uri string) (out wireCallToolResult, err error) {
	var res struct {
		Contents []wireResourceContent `json:"contents"`
	}
	if err := c.call(ctx, "resources/read", map[string]any{"uri": uri}, &res); err != nil {
		return out, err
	}
	for _, part := range res.Contents {
		item := wireContentItem{Type: "resource", Resource: &part}
		if strings.HasPrefix(part.MimeType, "image/") && part.Blob != "" {
			item = wireContentItem{Type: "image", MimeType: part.MimeType, Data: part.Blob}
		}
		out.Content = append(out.Content, item)
	}
	return out, nil
}
