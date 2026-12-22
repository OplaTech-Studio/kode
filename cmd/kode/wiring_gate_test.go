package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Gate wiring: a check only counts while make and CI still run it, and still
// run it against the configuration the ratchet compares.

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootDir(t), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// lintCallsWithoutConfig lists the golangci-lint recipe lines that leave the
// config to be looked up: a .golangci.json, .toml or .yaml is found before the
// .yml and silently replaces it. It also reports a Makefile that runs none.
func lintCallsWithoutConfig(makefile string) []string {
	var out []string
	calls := 0
	for line := range strings.SplitSeq(makefile, "\n") {
		if !strings.HasPrefix(line, "\t") || !strings.Contains(line, "golangci-lint") {
			continue
		}
		calls++
		if !strings.Contains(line, " --config "+golangciConfigPath+" ") && !strings.HasSuffix(line, " --config "+golangciConfigPath) {
			out = append(out, "Makefile: golangci-lint must be told --config "+golangciConfigPath+": "+strings.TrimSpace(line))
		}
	}
	if calls == 0 {
		out = append(out, "Makefile: no recipe runs golangci-lint")
	}
	return out
}

func TestMakefileNamesTheLinterConfig(t *testing.T) {
	t.Parallel()

	for _, problem := range lintCallsWithoutConfig(readRepoFile(t, "Makefile")) {
		t.Error(problem)
	}
}
