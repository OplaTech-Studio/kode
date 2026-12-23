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
)

// maxPromptsPerServer bounds the prompts of one server.
const maxPromptsPerServer = 200

// offer is what a server has for a session. The user trusts a server with the
// offer it has at that time: its tools and prompts, and whether it has
// resources. Which resources those are may change, as files and tables do; what
// it says about them reaches the model only as untrusted data.
type offer struct {
	caps    capabilities // as the server said when it was connected
	tools   []ToolInfo
	prompts []PromptInfo
	digest  string
	// toolsDigest is what kode pinned before prompts and resources were part
	// of the pin.
	toolsDigest string
}

// refusedOffer is the error for an offer that breaks a rule, however often the
// server is asked.
type refusedOffer struct{ error }

func readOffer(ctx context.Context, server string, c rpcConn, caps capabilities) (offer, error) {
	raw, err := listTools(ctx, c)
	if err != nil {
		return offer{}, err
	}
	got := offer{caps: caps}
	if got.tools, got.toolsDigest, err = ValidateAndSanitizeTools(server, raw); err != nil {
		return offer{}, refusedOffer{err}
	}
	var prompts []wirePrompt
	if caps.Prompts != nil {
		var complete bool
		prompts, complete, err = listAll[wirePrompt](ctx, c, "prompts/list", "prompts", maxPromptsPerServer)
		var rpcErr *rpcError
		switch {
		case errors.As(err, &rpcErr) && rpcErr.Code == codeMethodNotFound:
			// Some servers announce prompts without having any.
		case err != nil:
			return offer{}, err
		case !complete:
			return offer{}, refusedOffer{fmt.Errorf("server advertised more than %d prompts", maxPromptsPerServer)}
		}
	}
	slices.SortFunc(prompts, func(a, b wirePrompt) int { return cmp.Compare(a.Name, b.Name) })
	got.prompts = promptInfos(server, prompts)
	if caps.Resources != nil {
		got.tools = withResourceTool(server, got.tools)
	}

	encoded, err := json.Marshal(map[string]any{"tools": got.toolsDigest, "prompts": prompts, "resources": caps.Resources != nil})
	if err != nil {
		return offer{}, err
	}
	sum := sha256.Sum256(encoded)
	got.digest = hex.EncodeToString(sum[:])
	return got, nil
}
