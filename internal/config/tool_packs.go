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
	PackTerminal  = "terminal"
	PackDebug     = "debug"
	PackArtifacts = "artifacts"
	// PackDesktop works in the apps of the user. Each app needs a yes of theirs, so the model
	// hears of it from the start: it used to tell them that kode cannot do such a thing.
	PackDesktop = "desktop"
	// PackMCP is every tool of the configured MCP servers.
	PackMCP = "mcp"
)

var (
	offeredPacks    = []string{PackCore, PackWeb, PackBrowser, PackTerminal, PackDebug, PackArtifacts, PackDesktop}
	deferrablePacks = []string{PackMCP, PackBrowser, PackTerminal, PackDebug, PackDesktop}
)

// ToolsConfig chooses which tools the model is offered. Every offered tool's
// schema goes with every request, so a pack that is off costs nothing.
type ToolsConfig struct {
	// Packs are the packs offered besides core, which is always on.
	Packs []string `yaml:"packs"`
	// Deferred are packs whose tools are offered without their schemas: the
	// model finds them with tool_search and calls them with use_tool, at the
	// price of a search first. They need not be in Packs.
	Deferred []string `yaml:"deferred"`
	// DeferredByDefault says that the user has not chosen Deferred.
	DeferredByDefault bool `yaml:"-"`
	// ProjectOff are the packs of the two lists above that the project's
	// .kode.yaml left out.
	ProjectOff []string `yaml:"-"`
}

// deferTheRest has the model find the packs that the user neither offers outright nor
// has said anything about: one that does not hear of the browser tells the user that
// there is none.
func (t *ToolsConfig) deferTheRest() {
	if t.Deferred != nil {
		return
	}
	t.DeferredByDefault = true
	t.Deferred = slices.DeleteFunc([]string{PackBrowser, PackTerminal, PackDebug, PackDesktop}, func(p string) bool { return slices.Contains(t.Packs, p) })
}

func (t ToolsConfig) validate() []error {
	var errs []error
	for i, p := range t.Packs {
		if !slices.Contains(offeredPacks, p) {
			errs = append(errs, wrongChoice(fmt.Sprintf("tools.packs[%d]", i), p, offeredPacks))
		}
	}
	for i, p := range t.Deferred {
		if !slices.Contains(deferrablePacks, p) {
			errs = append(errs, wrongChoice(fmt.Sprintf("tools.deferred[%d]", i), p, deferrablePacks))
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
	on := slices.Concat([]string{PackCore}, t.Packs, t.Deferred)
	var notices []string
	for _, p := range keep {
		if !slices.Contains(on, p) {
			notices = append(notices, fmt.Sprintf("project .kode.yaml: ignored tools.packs %q; a project may only leave out packs that ~/.kode/config.yaml turns on (%s)",
				p, strings.Join(on, ", ")))
		}
	}
	left := func(p string) bool { return p != PackCore && p != PackMCP && !slices.Contains(keep, p) }
	for _, p := range on {
		if left(p) && !slices.Contains(t.ProjectOff, p) {
			t.ProjectOff = append(t.ProjectOff, p)
		}
	}
	t.Packs = slices.DeleteFunc(slices.Clone(t.Packs), left)
	t.Deferred = slices.DeleteFunc(slices.Clone(t.Deferred), left)
	return notices
}
