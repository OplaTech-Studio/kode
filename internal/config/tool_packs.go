package config

import (
	"fmt"
	"slices"
	"strings"
)

// Tool packs: the groups of tools a session can offer the model.
const (
	PackCore      = "core"
	PackWeb       = "web"
	PackBrowser   = "browser"
	PackDebug     = "debug"
	PackArtifacts = "artifacts"
	// PackMCP is every tool of the configured MCP servers.
	PackMCP = "mcp"
)

var offeredPacks = []string{PackCore, PackWeb, PackBrowser, PackDebug, PackArtifacts}

// ToolsConfig chooses which tools the model is offered. Every offered tool's
// schema goes with every request, so a pack that is off costs nothing.
type ToolsConfig struct {
	// Packs are the packs offered besides core, which is always on.
	Packs []string `yaml:"packs"`
}

func (t ToolsConfig) validate() []error {
	var errs []error
	for i, p := range t.Packs {
		if !slices.Contains(offeredPacks, p) {
			errs = append(errs, fmt.Errorf("tools.packs[%d] %q must be one of %v", i, p, offeredPacks))
		}
	}
	return errs
}

// keepOnly drops the packs a project's .kode.yaml leaves out of keep (nil
// keeps all) and returns a notice for every pack the project cannot turn on.
func (t *ToolsConfig) keepOnly(keep []string) []string {
	if keep == nil {
		return nil
	}
	var notices []string
	for _, p := range keep {
		if p != PackCore && !slices.Contains(t.Packs, p) {
			notices = append(notices, fmt.Sprintf("project .kode.yaml: ignored tools.packs %q; a project may only leave out packs that ~/.kode/config.yaml turns on (%s)",
				p, strings.Join(append([]string{PackCore}, t.Packs...), ", ")))
		}
	}
	t.Packs = slices.DeleteFunc(slices.Clone(t.Packs), func(p string) bool { return !slices.Contains(keep, p) })
	return notices
}
