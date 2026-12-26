package tools_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What deny_paths forbids is hidden from a command that kode cannot follow, and
// a person is asked when kode cannot list it.
func TestDeniedFilesAreHiddenFromWhatKodeCannotFollow(t *testing.T) {
	t.Parallel()
	start := func(rules ...string) (root string, run func(command string) (out tools.CallOutput, hid []string, asked string)) {
		env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: rules})
		var hid []string
		var asked string
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
			o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
			o.Approver = &fakeApprover{interactive: true, onShell: func(p ui.ShellPrompt) (ui.ApprovalResult, error) {
				asked = p.Reason
				return ui.ApprovalResult{}, nil
			}}
			o.Runner = func(_ context.Context, _ procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
				hid = slices.DeleteFunc(slices.Clone(policy.DenyReadPaths), func(p string) bool { return !strings.HasSuffix(p, ".pem") })
				return procgroup.Result{Stderr: []byte("open: Operation not permitted\n"), ExitCode: 1}, nil
			}
		})
		for i := range 7 {
			writeWorktreeFile(t, env.ws.WorktreeRoot, fmt.Sprintf("k%d.pem", i), "x")
		}
		return env.ws.WorktreeRoot, func(command string) (tools.CallOutput, []string, string) {
			hid, asked = nil, ""
			out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command}))
			if err != nil {
				t.Fatal(err)
			}
			return out, hid, asked
		}
	}

	root, run := start("*.pem")
	out, hid, asked := run("python3 x.py")
	if len(hid) != 7 || hid[0] != filepath.Join(root, "k0.pem") || asked != "" {
		t.Errorf("hidden %q, asked %q", hid, asked)
	}
	if want := "hid these from the command: k0.pem, k1.pem, k2.pem, k3.pem, k4.pem, 2 more."; !strings.Contains(out.Content, want) {
		t.Errorf("no %q in %q", want, out.Content)
	}
	if out, hid, _ := run("ls"); len(hid) != 0 || strings.Contains(out.Content, "deny_paths") {
		t.Errorf("a plain command: hidden %q, %q", hid, out.Content)
	}

	_, run = start("*.pem", "/srv/*/keys")
	if out, _, asked := run("python3 x.py"); !strings.Contains(asked, "may read what deny_paths forbids") || !strings.Contains(asked, "/srv/*/keys") || !out.UserRejected {
		t.Errorf("asked %q, %+v", asked, out)
	}
}
