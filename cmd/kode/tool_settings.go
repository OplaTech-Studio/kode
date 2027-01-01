package main

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/desktop"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// toolSettings are the rows of /config for the tools that kode offers. What they
// change holds from the next start on: the tools of a session stay as they are, as
// they are part of what the provider has cached.
type toolSettings struct {
	prompter *ui.Prompter
	homeDir  string // of kode
	shown    string // how its config.yaml is written for the user

	mu     sync.Mutex // the rows are shown and changed while a turn runs as well
	packs  []string
	search string // the service that web_search asks, "" for none
}

func (s *toolSettings) has(pack string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.packs, pack)
}

// asks is the service that web_search asks, or off.
func (s *toolSettings) asks() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cmp.Or(s.search, off)
}

const (
	on, off    = "on", "off"
	nextStart  = " · from the next start of kode on"
	searxng    = "searxng"
	searchKeys = "web.search"
)

func newToolSettings(prompter *ui.Prompter, cfg config.Config, ws config.WorkspacePaths) *toolSettings {
	return &toolSettings{
		prompter: prompter, homeDir: ws.HomeDir, shown: ui.ShortenPath(filepath.Join(ws.HomeDir, "config.yaml"), ws.UserHomeDir, 0),
		packs: slices.Concat(cfg.Tools.Packs, cfg.Tools.Deferred), search: cfg.Web.Search.Provider,
	}
}

func (s *toolSettings) settings() []slash.Setting {
	rows := []slash.Setting{{
		Key: searchKeys, Label: "Web search",
		Choices: []slash.SettingChoice{
			{Value: off, Does: "the agent opens pages, but cannot look for them"},
			{Value: "brave", Does: "asks for a key from brave.com/search/api"},
			{Value: "tavily", Does: "asks for a key from tavily.com"},
			{Value: searxng, Does: "asks for the address of a SearXNG server, no key"},
		},
		Value: s.asks,
		Set:   s.setSearch,
	}}
	for _, p := range []struct{ pack, label, does string }{
		{config.PackWeb, "Web tools", "read web pages and PDFs, and search with web search"},
		{config.PackBrowser, "Browser tools", "open an app in a browser, click through it, look at it"},
		{config.PackTerminal, "Terminal tools", "run a program that draws in a terminal, such as an editor, and type into it"},
		{config.PackDebug, "Debugger tools", "stop a Go program at a line and look at its values"},
		{config.PackArtifacts, "Artifacts", "plans and documents that you read and comment on in kode"},
		{config.PackDesktop, "Work in your apps", "press and fill what is in the windows of your apps, each app after your yes"},
	} {
		if p.pack == config.PackDesktop && desktop.Here() == nil {
			continue // not on this operating system yet
		}
		rows = append(rows, slash.Setting{
			Key: "tools." + p.pack, Label: p.label,
			Choices: []slash.SettingChoice{{Value: on, Does: p.does}, {Value: off, Does: "costs no tokens"}},
			Value: func() string {
				if s.has(p.pack) {
					return on
				}
				return off
			},
			Set: func(_ context.Context, value string) (string, error) { return s.setPack(p.pack, p.label, value) },
		})
	}
	return rows
}

func (s *toolSettings) setPack(pack, label, value string) (string, error) {
	saved, err := config.SaveToolPack(filepath.Join(s.homeDir, "config.yaml"), pack, value == on)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.packs = slices.DeleteFunc(s.packs, func(p string) bool { return p == pack })
	if value == on {
		s.packs = append(s.packs, pack)
	}
	return label + ": " + value + savedNote("tools.packs", pack, s.shown, saved, nil) + nextStart, nil
}

// setSearch asks for what the service needs. Without an answer nothing changes.
func (s *toolSettings) setSearch(ctx context.Context, service string) (string, error) {
	var address string
	var key config.Secret
	var err error
	ok := true
	switch service {
	case off:
		service = ""
	case searxng:
		address, ok, err = s.prompter.AskLine(ctx, "Address of the SearXNG server (https://…, or http://localhost:…)", "")
	default:
		key, ok, err = s.prompter.AskSecret(ctx, "API key of "+service)
		ok = ok && !key.IsEmpty()
	}
	if err != nil || !ok {
		return "web search: nothing changed", err
	}
	saved, err := config.SaveWebSearch(s.homeDir, service, address, key)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.search = service
	s.mu.Unlock()
	value := cmp.Or(service, off)
	return "web search: " + value + savedNote(searchKeys, value, s.shown, saved, nil) + nextStart, nil
}
