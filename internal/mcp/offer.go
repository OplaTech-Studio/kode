package mcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// maxPromptsPerServer bounds the prompts of one server.
const maxPromptsPerServer = 200

// promptsPatience bounds the wait for the prompts of a server, whose tools are
// there already. A server that needs all of its time for them has none.
const promptsPatience = 5 * time.Second

// offer is what a server has for a session. The user trusts a server with the
// offer it has at that time: its tools and prompts, and whether it has
// resources. Which resources those are may change, as files and tables do; what
// it says about them reaches the model only as untrusted data.
type offer struct {
	caps          capabilities // as the server said when it was connected
	tools         []ToolInfo
	leftOut       []string // the tools that cannot be used, and why
	prompts       []PromptInfo
	promptsErr    error // why they are not known
	toolsDigest   string
	promptsDigest string // of prompts and resources; empty when prompts are not known
}

// refusedOffer is the error for an offer that breaks a rule, however often the
// server is asked.
type refusedOffer struct{ error }

func readOffer(ctx context.Context, server string, c rpcConn, caps capabilities) (offer, error) {
	raw, err := listTools(ctx, c)
	var rpcErr *rpcError
	if err != nil && (caps.Tools != nil || !errors.As(err, &rpcErr) || rpcErr.Code != codeMethodNotFound) {
		return offer{}, err
	}
	got := offer{caps: caps}
	if err := got.readTools(server, raw); err != nil {
		return offer{}, refusedOffer{err}
	}
	if caps.Resources != nil {
		got.tools = withResourceTool(server, got.tools)
	}
	var prompts []wirePrompt
	prompts, got.promptsErr = listPrompts(ctx, c, caps)
	if got.promptsErr != nil {
		return got, ctx.Err()
	}
	got.prompts = promptInfos(server, prompts)
	encoded, err := json.Marshal(map[string]any{"prompts": prompts, "resources": caps.Resources != nil})
	if err != nil {
		return offer{}, err
	}
	sum := sha256.Sum256(encoded)
	got.promptsDigest = hex.EncodeToString(sum[:])
	return got, nil
}

// listPrompts returns the prompts of a server by name.
func listPrompts(ctx context.Context, c rpcConn, caps capabilities) ([]wirePrompt, error) {
	if caps.Prompts == nil {
		return nil, nil
	}
	patience := promptsPatience
	if end, ok := ctx.Deadline(); ok {
		patience = min(patience, time.Until(end)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	prompts, complete, err := listAll[wirePrompt](ctx, c, "prompts/list", "prompts", maxPromptsPerServer)
	var rpcErr *rpcError
	switch {
	case errors.As(err, &rpcErr) && rpcErr.Code == codeMethodNotFound:
		return nil, nil // some servers announce prompts without having any
	case err == nil && !complete:
		err = fmt.Errorf("the server has more than %d prompts", maxPromptsPerServer)
	}
	slices.SortFunc(prompts, func(a, b wirePrompt) int { return cmp.Compare(a.Name, b.Name) })
	return prompts, err
}

// A pin is the digest of the tools, that of the prompts and resources, which is empty
// when the prompts are not known yet, and whether there were resources, with "+" between
// them. The pins of an older kode have the first part only, or the first two.
type pinned struct{ tools, prompts, resources string }

const (
	withResources    = "resources"
	withoutResources = "none"
)

func readPin(pin string) pinned {
	parts := append(strings.SplitN(pin, "+", 3), "", "")
	return pinned{parts[0], parts[1], parts[2]}
}

// matches reports whether o is what pin stands for, as far as both know it. Resources
// are known without the prompts, and give the model a tool.
func (o offer) matches(pin string) bool {
	was := readPin(pin)
	if o.promptsErr != nil && o.caps.Resources != nil && was.prompts != "" && was.resources != withResources {
		return false
	}
	return was.tools == o.toolsDigest && (was.prompts == "" || o.promptsErr != nil || was.prompts == o.promptsDigest)
}

// pin is the pin for o, which replaces old. Prompts that are not known stay as
// they were pinned.
func (o offer) pin(old string) string {
	now := readPin(old)
	now.tools, now.prompts = o.toolsDigest, cmp.Or(o.promptsDigest, now.prompts)
	switch {
	case o.caps.Resources != nil:
		now.resources = withResources
	case o.promptsErr == nil || now.prompts == "":
		now.resources = withoutResources
	case now.resources == "": // it is not known whether there were any
		return now.tools + "+" + now.prompts
	}
	return now.tools + "+" + now.prompts + "+" + now.resources
}
