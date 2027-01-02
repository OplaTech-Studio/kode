//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With a real shell in the real sandbox: the agent is refused, the user lets the same command run, and
// it can do there what every other command can, and no more.
func TestWhatIsLetRunStaysInTheSandbox(t *testing.T) {
	t.Parallel()
	r := newRefusingRig(t, true)
	outside := filepath.Join(r.app.Workspace.HomeDir, "outside")
	r.write("send.sh", "echo it is sent; echo no > "+outside+" || echo closed\n")
	r.calls("sh send.sh")
	said, err := r.allow(func() {}, "1")
	if err != nil || !strings.Contains(said.Output, "Done, ") || !strings.Contains(said.Output, "closed") {
		t.Errorf("it says %q, %v", said.Output, err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("it wrote outside the project")
	}
}
