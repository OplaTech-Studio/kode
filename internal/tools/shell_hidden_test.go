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

// hiding runs commands in a workspace with forbidden files and tells what the
// sandbox would have hidden from them.
type hiding struct {
	root    string
	prints  string
	tracked string // what git says it has of the forbidden files
	common  string // what git says where the repository is
	online  bool   // the model asks for the network
	answer  ui.ApprovalResult

	run func(command string) (out tools.CallOutput, hid []string, asked string)
}

func newHiding(t *testing.T, rules ...string) *hiding {
	t.Helper()
	env, _ := newMentionTestRegistry(t, config.PermissionsConfig{DefaultMode: "auto", DenyPaths: rules})
	h := &hiding{root: env.ws.WorktreeRoot, prints: "ok", common: filepath.Join(env.ws.WorktreeRoot, ".git")}
	usual := sandbox.DefaultPolicy(env.ws, false).DenyReadPaths
	var hid []string
	var asked string
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.SandboxStatus = sandbox.Status{Available: true, Backend: "seatbelt"}
		o.Approver = &fakeApprover{interactive: true, onShell: func(p ui.ShellPrompt) (ui.ApprovalResult, error) {
			asked = p.Reason
			if p.Recheck != nil && p.Recheck() {
				t.Errorf("%s: the dialog would answer itself", p.Command)
			}
			return h.answer, nil
		}}
		o.Runner = func(_ context.Context, spec procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
			switch {
			case spec.Path == "git" && slices.Contains(spec.Args, "ls-files"):
				return procgroup.Result{Stdout: []byte(h.tracked)}, nil
			case spec.Path == "git" && slices.Contains(spec.Args, "rev-parse"):
				return procgroup.Result{Stdout: []byte(h.common + "\n")}, nil
			}
			hid = nil
			for _, p := range policy.DenyReadPaths {
				if !slices.Contains(usual, p) {
					hid = append(hid, strings.TrimPrefix(p, h.root+"/"))
				}
			}
			return procgroup.Result{Stdout: []byte(h.prints + "\n"), ExitCode: 1}, nil
		}
	})
	for i := range 7 {
		writeWorktreeFile(t, h.root, fmt.Sprintf("k%d.pem", i), "x")
	}
	writeWorktreeFile(t, h.root, ".git/hooks.pem", "x")
	h.run = func(command string) (tools.CallOutput, []string, string) {
		hid, asked = nil, ""
		out, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command, "network": h.online}))
		if err != nil {
			t.Fatal(err)
		}
		return out, hid, asked
	}
	return h
}

// What deny_paths forbids is hidden from every command that no person has looked
// at. A git command keeps the files of git, but not where kode cannot see what a
// command does.
func TestDeniedFilesAreHiddenFromCommands(t *testing.T) {
	t.Parallel()
	h := newHiding(t, "*.pem")
	keys := []string{"k0.pem", "k1.pem", "k2.pem", "k3.pem", "k4.pem", "k5.pem", "k6.pem"}
	for command, want := range map[string][]string{
		"grep -rn x .":  slices.Concat([]string{".git/hooks.pem"}, keys),
		"git log -1":    keys,
		"python3 x.py":  slices.Concat([]string{".git/hooks.pem"}, keys),
		"T=git; $T log": slices.Concat([]string{".git/hooks.pem"}, keys),
		// The name of git in a command is not git at work, and beside it nothing else reads what is closed.
		"grep -rn x .git":               slices.Concat([]string{".git/hooks.pem"}, keys),
		"grep -rn x . && echo git":      slices.Concat([]string{".git/hooks.pem"}, keys),
		"grep -rn x . && git status":    slices.Concat([]string{".git/hooks.pem"}, keys),
		"git log -1 | head -3; echo ok": keys,
	} {
		if _, hid, asked := h.run(command); !slices.Equal(hid, want) || asked != "" {
			t.Errorf("%s: hidden %q, asked %q", command, hid, asked)
		}
	}
	h.tracked = "k0.pem\x00"
	if _, hid, _ := h.run("python3 x.py"); !slices.Contains(hid, ".git/objects") || !slices.Contains(hid, ".git/modules") {
		t.Errorf("git has a copy of the file, and hidden is %q", hid)
	}
	if _, hid, _ := h.run("git log -1"); slices.Contains(hid, ".git/objects") {
		t.Errorf("git itself cannot work: hidden is %q", hid)
	}
}

// A yes to the network, which the second model may give, opens none of the forbidden files: a command
// could send them away.
func TestTheNetworkOpensNoDeniedFile(t *testing.T) {
	t.Parallel()
	h := newHiding(t, "*.pem")
	h.answer = ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}
	for _, command := range []string{"python3 x.py", "sh show.sh", "curl https://example.com; sh show.sh"} {
		var want []string
		for _, h.online = range []bool{false, true} {
			_, hid, asked := h.run(command)
			if want == nil {
				want = hid
			}
			if len(hid) != 8 || !slices.Equal(hid, want) || h.online && !strings.Contains(asked, "network") {
				t.Errorf("%s, network %v: hidden %q, asked %q", command, h.online, hid, asked)
			}
		}
	}
	h.tracked = "k0.pem\x00"
	if _, _, asked := h.run("git log -p"); !strings.Contains(asked, "deny_paths") {
		t.Errorf("git has a copy of the file, and asked is %q", asked)
	}
}

// A command does not see a forbidden file that the one just before it has made.
func TestAForbiddenFileIsHiddenAsSoonAsItIsThere(t *testing.T) {
	t.Parallel()
	h := newHiding(t, "*.pem")
	for i := range 20 {
		h.run("python3 make.py")
		name := fmt.Sprintf("new%d.pem", i)
		writeWorktreeFile(t, h.root, name, "x")
		if _, hid, _ := h.run("python3 x.py"); !slices.Contains(hid, name) {
			t.Fatalf("%s is there and not hidden: %q", name, hid)
		}
	}
}

// The model hears of the files that a command wanted, and of no others.
func TestTheModelHearsWhichFileWasHidden(t *testing.T) {
	t.Parallel()
	h := newHiding(t, "*.pem")
	h.prints = "open k3.pem: Operation not permitted"
	if out, _, _ := h.run("python3 x.py"); !strings.Contains(out.Content, "deny_paths hide this from your commands: k3.pem. If") {
		t.Errorf("the answer is %q", out.Content)
	}
	for _, other := range []string{"git@example.com: Permission denied (publickey).", "k3.pem is fine"} {
		h.prints = other
		if out, _, _ := h.run("python3 x.py"); strings.Contains(out.Content, "deny_paths") {
			t.Errorf("%q is answered with %q", other, out.Content)
		}
	}
}

// A person is asked when kode cannot list what is forbidden, but only about a
// command that kode cannot follow.
func TestAPersonIsAskedWhenKodeCannotHideTheFiles(t *testing.T) {
	t.Parallel()
	h := newHiding(t, "*.pem", "/srv/*/keys")
	if out, _, asked := h.run("python3 x.py"); !strings.Contains(asked, "may read what deny_paths forbids") || !strings.Contains(asked, "/srv/*/keys") || !out.UserRejected {
		t.Errorf("asked %q, %+v", asked, out)
	}
	if out, hid, asked := h.run("git log -1"); asked != "" || len(hid) != 7 || out.UserRejected {
		t.Errorf("a command that kode can follow goes without what can be listed: asked %q, hidden %q", asked, hid)
	}

	h = newHiding(t, "*.pem")
	h.tracked, h.common = "k0.pem\x00", ""
	if _, _, asked := h.run("python3 x.py"); !strings.Contains(asked, "git has a copy") {
		t.Errorf("asked %q", asked)
	}
}
