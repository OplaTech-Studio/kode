package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Nobody can approve a line for MEMORY.md with -p, and every later session
// starts with that file, so it takes a flag of its own.
func TestPrintPinsMemoryOnlyWithTheFlag(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		flags  []string
		pinned bool
	}{
		"without it":                   {nil, false},
		"edits allowed":                {[]string{"--permission-mode", "acceptEdits"}, false},
		"with it":                      {[]string{"--pin-memory"}, true},
		"not while only planning":      {[]string{"--pin-memory", "--permission-mode", "plan"}, false},
		"not with the tool taken away": {[]string{"--pin-memory", "--disallowed-tools", "memory_upsert"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeSSEServer(t, func(turn, _ int) []string {
				if turn == 1 {
					return []string{sseToolCallFrame("c1", "memory_upsert", map[string]any{
						"subject": "tests", "relation": "run_with", "object": "make check", "pin_to_memory_md": true,
					}), "data: [DONE]"}
				}
				return sseAnswerFrames("done")
			})
			e := &printEnv{}
			e.homeDir, e.repoDir = newTUITestRepo(t, srv.URL, "")
			run := e.run(t, strings.NewReader(""), append(tc.flags, "-p", "remember this")...)
			files, err := filepath.Glob(filepath.Join(e.homeDir, "projects", "*", "MEMORY.md"))
			if err != nil || run.err != nil {
				t.Fatal(err, run.err, run.stderr)
			}
			if (len(files) == 1) != tc.pinned {
				t.Fatalf("MEMORY.md files: %q, want one: %v\n%s", files, tc.pinned, run.stderr)
			}
			if !tc.pinned {
				return
			}
			const line = "- tests run_with make check"
			if raw, err := os.ReadFile(files[0]); err != nil || strings.TrimSpace(string(raw)) != line {
				t.Errorf("MEMORY.md = %q, %v", raw, err)
			}
			if !strings.Contains(run.stderr, "pinned to MEMORY.md: "+line) {
				t.Errorf("the line is not reported: %s", run.stderr)
			}
		})
	}
	if _, err := parseFlags([]string{"--pin-memory", "hello"}); err == nil || !strings.Contains(err.Error(), "-p") {
		t.Errorf("in a session: %v", err)
	}
}
