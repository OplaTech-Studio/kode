package tools

import (
	"strings"
	"testing"
)

func TestTheLabelOfACommandSaysWhatItDoes(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]string{
		"go test ./...": "go test ./...",
		`cd "$(git rev-parse --show-toplevel)" && /Users/ann/work/shop/.venv/bin/python -m pytest a.py`: "…/bin/python -m pytest a.py",
		"cd /Users/ann/work/shop && export A=1 B=\"x y\"; uv sync --frozen":                             "uv sync --frozen",
		"PY=/Users/ann/work/shop/.venv/bin/python\n$PY -m pytest a.py\necho done":                       "$PY -m pytest a.py ...",
		"A=1 make":                         "A=1 make", // it says how make runs
		"cd sub":                           "cd sub",
		"X=$(date)":                        "X=$(date)",
		"ls /etc/hosts src/a/b/c/d.go":     "ls /etc/hosts src/a/b/c/d.go",
		"echo " + strings.Repeat("x", 200): "echo " + strings.Repeat("x", maxCommandLabel-5) + "...",
	} {
		if got := commandLabel(command); got != want {
			t.Errorf("%q\n is shown as %q\n want         %q", command, got, want)
		}
	}
}
