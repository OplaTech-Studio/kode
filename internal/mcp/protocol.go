package mcp

// What kode asks of a server, over either transport.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// maxListPages bounds the pages of one list a server sends.
const maxListPages = 20

// rpcConn is a connection to a server.
type rpcConn interface {
	call(ctx context.Context, method string, params, out any) error
	notify(ctx context.Context, method string, params any) error
	Dead() bool
	Close() error
}

// capabilities is what a server says it has.
type capabilities struct {
	Tools     announced `json:"tools"`
	Prompts   announced `json:"prompts"`
	Resources announced `json:"resources"`
}

// announced says that a capability is there. It is an object, which PHP writes as [] when
// it is empty, and some servers as true.
type announced bool

func (a *announced) UnmarshalJSON(raw []byte) error {
	*a = string(raw) != "null" && string(raw) != "false"
	return nil
}

func initialize(ctx context.Context, c rpcConn) (capabilities, error) {
	var res struct {
		Capabilities json.RawMessage `json:"capabilities"`
	}
	var caps capabilities
	if err := c.call(ctx, "initialize", initializeParams(), &res); err != nil {
		return capabilities{}, fmt.Errorf("mcp initialize: %w", err)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return capabilities{}, fmt.Errorf("mcp initialized notification: %w", err)
	}
	_ = json.Unmarshal(res.Capabilities, &caps) // what is no object names none
	return caps, nil
}

// isOfferChange reports a notification that the offer the user has trusted may
// have changed.
func isOfferChange(method string) bool {
	return method == "notifications/tools/list_changed" || method == "notifications/prompts/list_changed"
}

func listTools(ctx context.Context, c rpcConn) ([]wireToolDef, error) {
	all, complete, err := listAll[wireToolDef](ctx, c, "tools/list", "tools", MaxToolsPerServer)
	if err == nil && !complete {
		err = fmt.Errorf("server advertised more than %d tools", MaxToolsPerServer)
	}
	return all, err
}

// listAll returns up to limit items of a list that comes in pages, whose items
// are in the member key. complete says whether that is all of them.
func listAll[T any](ctx context.Context, c rpcConn, method, key string, limit int) (all []T, complete bool, err error) {
	cursor := ""
	for range maxListPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page map[string]json.RawMessage
		if err := c.call(ctx, method, params, &page); err != nil {
			return nil, false, fmt.Errorf("mcp %s: %w", method, err)
		}
		var items []T
		var next string
		err := unmarshalMember(page[key], &items)
		if err = errors.Join(err, unmarshalMember(page["nextCursor"], &next)); err != nil {
			return nil, false, fmt.Errorf("decode %s result: %w", method, err)
		}
		all = append(all, items...)
		if len(all) > limit {
			return all[:limit], false, nil
		}
		if next == "" || next == cursor {
			return all, true, nil
		}
		cursor = next
	}
	return all, false, nil
}

func unmarshalMember(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func callTool(ctx context.Context, c rpcConn, name string, args json.RawMessage) (out wireCallToolResult, err error) {
	var parsed any = map[string]any{}
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			return out, fmt.Errorf("invalid tool arguments JSON: %w", err)
		}
	}
	err = c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": parsed}, &out)
	return out, err
}
