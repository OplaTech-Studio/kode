package agent_test

import (
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

func TestACommandThatLeavesSomethingRunning(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]bool{
		"python3 -m http.server 8765 &":                          true,
		"(python3 -m http.server 8765 >log 2>&1 &) ; curl -s :":  true,
		"nohup ./serve > out.txt 2>&1 & sleep 1; curl localhost": true,
		"make a & make b & wait":                                 false,
		"go test ./... 2>&1 | tail -3":                           false,
		"test -f a && echo 'a & b'":                              false,
		"curl 'http://localhost/?a=1&b=2'":                       false,
		"if then (":                                              false,
	} {
		if got := agent.LeavesRunning(cmd); got != want {
			t.Errorf("%q leaves something running: %v, want %v", cmd, got, want)
		}
	}
}
