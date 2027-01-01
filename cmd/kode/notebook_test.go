package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A model that has read a notebook finds the tool for its cells by the name that the
// answer gives, although no request has listed it. In a notebook without ids a call
// that was sent together with one that moved the cells does not hit another cell.
func TestTheModelFindsNotebookEditOnceItHasReadANotebook(t *testing.T) {
	t.Parallel()
	edit := func(args string) string {
		return `{"name":"notebook_edit","arguments":{"path":"lab.ipynb",` + args + `}}`
	}
	steps := [][][2]string{
		{{"read_file", `{"path":"lab.ipynb"}`}},
		{{"tool_search", `{"query":"notebook_edit"}`}},
		{
			{"use_tool", edit(`"action":"insert","cell":"1","type":"code","source":"new"`)},
			{"use_tool", edit(`"action":"replace","cell":"2","source":"for b"`)},
			{"use_tool", edit(`"action":"replace","cell":"1","source":"for a"`)},
		},
		{{"use_tool", edit(`"action":"replace","cell":"3","source":"for b"`)}},
	}
	srv := newFakeSSEServer(t, func(turn, _ int) []string {
		if turn > len(steps) {
			return []string{`data: {"choices":[{"delta":{"content":"done"}}]}`, `data: [DONE]`}
		}
		var calls []string
		for i, call := range steps[turn-1] {
			args, _ := json.Marshal(call[1])
			calls = append(calls, fmt.Sprintf(`{"index":%d,"id":"c%d_%d","type":"function","function":{"name":%q,"arguments":%s}}`, i, turn, i, call[0], args))
		}
		return []string{`data: {"choices":[{"delta":{"tool_calls":[` + strings.Join(calls, ",") + `]}}]}`, `data: [DONE]`}
	})
	opts, err := parseFlags([]string{"--output-format", "stream-json", "--permission-mode", "acceptEdits", "-p", "go"})
	if err != nil {
		t.Fatal(err)
	}
	opts.HomeDir, opts.CWD = newTUITestRepo(t, srv.URL, "")
	path := filepath.Join(opts.CWD, "lab.ipynb")
	if err := os.WriteFile(path, []byte(`{"cells": [{"cell_type": "raw", "source": ["a"]}, {"cell_type": "raw", "source": ["b"]}], "nbformat": 4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := runApp(context.Background(), opts, strings.NewReader(""), &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var results []string
	events, _ := decodeNDJSONLines(t, stdout.String())
	for _, ev := range events {
		if ev.Type == "tool_result" {
			results = append(results, ev.Content)
		}
	}
	want := []string{
		"notebook_edit, which tool_search finds", `"name":"notebook_edit"`, "the new cell is number 2; those behind it are now numbered from 3 on",
		"an earlier call of this step gave the cells from number 2 on new numbers", "updated lab.ipynb", "updated lab.ipynb",
	}
	if len(results) != len(want) {
		t.Fatalf("%d results, want %d: %q", len(results), len(want), results)
	}
	for i, w := range want {
		if !strings.Contains(results[i], w) {
			t.Errorf("result %d is %q, want %q", i+1, results[i], w)
		}
	}
	const now = `{"cells": [{"cell_type": "raw", "source": ["for a"]}, {"cell_type": "code", "execution_count": null, "metadata": {}, "outputs": [], "source": ["new"]}, {"cell_type": "raw", "source": ["for b"]}], "nbformat": 4}`
	if got, err := os.ReadFile(path); err != nil || string(got) != now {
		t.Errorf("the notebook is now %s (%v)", got, err)
	}
}

// A model that writes a lab and hands it over hears in both places that nobody has run it.
func TestTheModelHearsThatItsLabHasNotRun(t *testing.T) {
	t.Parallel()
	const shown = "lab.ipynb shows no run of its code cells, as they are now, from the first to the last in a new kernel. "
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		switch {
		case strings.HasSuffix(last, "make a lab"):
			return toolCallJSON(0, "write_file", map[string]any{"path": "lab.ipynb", "content": `{"cells":[{"cell_type":"code","id":"a","execution_count":null,"metadata":{},"source":["x = 1"],"outputs":[]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`}), ""
		case strings.HasPrefix(last, "[kode: the last reply "):
			return "", "It has not been run yet."
		}
		return "", "Your lab is lab.ipynb."
	})
	send, out, end := openSession(t, cliOptions{CWD: r.dir, HomeDir: r.home, PermissionMode: "acceptEdits"})
	send("make a lab\r")
	asked := r.model.wait(t, "lead", 3)
	if got := asked[1].last; !strings.Contains(got, "[kode: "+shown) {
		t.Errorf("the tool answers %q", got)
	}
	if got := asked[2].last; !strings.HasPrefix(got, "[kode: the last reply hands over lab.ipynb") || !strings.Contains(got, shown) {
		t.Errorf("before the answer goes out the model hears %q", got)
	}
	waitForPlain(t, out, "It has not been run yet.")
	end()
}
