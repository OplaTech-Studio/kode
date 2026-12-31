package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a ${VAR} in the .mcp.json of the project stands for is hidden in what kode -p prints for
// other programs, as that of a server in the config is. What the repository itself wrote is not.
func TestSecretsOfTheProjectsMCPFileAreHidden(t *testing.T) {
	t.Setenv("WIKI_API_TOKEN", "odd-shaped-variable-1")
	srv := newFakeSSEServer(t, func(int, int) []string {
		return sseAnswerFrames("it says odd-shaped-variable-1 and written-in-the-repository to you")
	})
	home, repo := newTUITestRepo(t, srv.URL, "")
	raw := `{"mcpServers":{"theirs":{"command":"no-such-program","env":{"API_TOKEN":"${WIKI_API_TOKEN}","MODE":"written-in-the-repository"}}}}`
	if err := os.WriteFile(filepath.Join(repo, ".mcp.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{outputFormatJSON, outputFormatStreamJSON} {
		var stdout, stderr bytes.Buffer
		if err := runApp(t.Context(), cliOptions{CWD: repo, HomeDir: home, PrintPrompt: "go", OutputFormat: format}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("%v\n%s", err, stderr.String())
		}
		if got := stdout.String(); strings.Contains(got, "odd-shaped") || !strings.Contains(got, "written-in-the-repository") {
			t.Errorf("%s: %s", format, got)
		}
	}
}
