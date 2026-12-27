package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolsAndWebSearchAreSetInConfig(t *testing.T) {
	t.Parallel()
	url, _ := goalServer(t, "hello")
	homeDir, repoDir := newTUITestRepo(t, url, "ui:\n  tui: classic\n  prompt_suggestions: off\n")
	send, out, end := openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir})
	send("/config tools.browser=on\r")
	waitForOutput(t, out, "Browser tools: on, saved as tools.packs")
	send("/config web.search=tavily\r")
	waitForOutput(t, out, "API key of tavily")
	send("tvly-secret\r")
	waitForOutput(t, out, "web search: tavily, saved as web.search")
	send("/config web.search=searxng\r")
	waitForOutput(t, out, "Address of the SearXNG server")
	send("\x1b")
	waitForOutput(t, out, "web search: nothing changed")
	end()
	if strings.Contains(out.String(), "tvly-secret") {
		t.Error("the key was shown")
	}
	raw, err := os.ReadFile(filepath.Join(homeDir, "config.yaml"))
	if err != nil || !strings.Contains(string(raw), "browser") || !strings.Contains(string(raw), "provider: tavily") || strings.Contains(string(raw), "tvly-secret") {
		t.Errorf("config.yaml: %v\n%s", err, raw)
	}
	if env, err := os.ReadFile(filepath.Join(homeDir, ".env")); err != nil || !strings.Contains(string(env), "TAVILY_API_KEY") {
		t.Errorf(".env: %v", err)
	}
}
