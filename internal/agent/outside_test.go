package agent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// A person can agree once to a kind of command outside the sandbox. That covers only plain
// commands of a client that runs no code of the project, and never what a rule asks about.
func TestWhatAYesForTheSessionCoversOutsideTheSandbox(t *testing.T) {
	t.Parallel()
	auth, repo, _ := newTestAuthorizer(t, config.PermissionsConfig{
		DefaultMode: "default", AllowCommands: []string{"kubectl", "make"}, AskCommands: []string{"kubectl delete"},
	})
	if err := os.Symlink("/etc", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pod.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, first := range []string{"kubectl get pods", "gh pr list", "docker ps"} {
		kinds, agreed := auth.Outside(first)
		if len(kinds) != 1 || agreed {
			t.Fatalf("%s before any yes: %q, %v", first, kinds, agreed)
		}
		if err := auth.AllowOutside(kinds); err != nil {
			t.Fatal(err)
		}
	}
	for command, want := range map[string]struct {
		kinds  string
		agreed bool
	}{
		"kubectl get pods -A":                         {"kubectl get", true},
		"kubectl -n web get pods -o wide | head -5":   {"kubectl get", true},
		"kubectl get pods && docker ps -a":            {"docker ps, kubectl get", true},
		"gh pr list --state open":                     {"gh pr list", true},
		"kubectl logs web":                            {"kubectl logs", false},
		"kubectl get pods; kubectl logs web":          {"kubectl get, kubectl logs", false},
		"kubectl get -f pod.yaml":                     {"kubectl get", false},
		"kubectl get pod.yaml":                        {"kubectl get", false},
		"kubectl get link/x":                          {"kubectl get", false},
		"kubectl get ~/x":                             {"", false},
		"kubectl get --kubeconfig=k pods":             {"kubectl get", false},
		"kubectl get --server https://elsewhere pods": {"kubectl get", false},
		"kubectl delete pod web":                      {"", false},
		"kubectl get pods; make":                      {"", false},
		"kubectl get pods > pods.txt":                 {"", false},
		"KUBECONFIG=k kubectl get pods":               {"", false},
		"kubectl get $(make name)":                    {"", false},
		"kubectl get secret web -o yaml":              {"kubectl get", false},
		"kubectl get pods,secrets":                    {"kubectl get", false},
		"kubectl drain node-1":                        {"", false},
		"docker run -v /:/host alpine":                {"", false},
		"ssh -o ProxyCommand=x host":                  {"", false},
		"make":                                        {"", false},
		"ls":                                          {"", false},
	} {
		kinds, agreed := auth.Outside(command)
		if got := strings.Join(kinds, ", "); got != want.kinds || agreed != want.agreed {
			t.Errorf("%s: %q, %v, want %q, %v", command, got, agreed, want.kinds, want.agreed)
		}
	}
	if kinds, agreed := auth.NarrowChild(true, nil).Outside("kubectl get pods"); len(kinds) != 0 || agreed {
		t.Errorf("for an agent that only reads: %q, %v", kinds, agreed)
	}
	if err := auth.SetMode(agent.ModePlan); err != nil {
		t.Fatal(err)
	}
	if _, agreed := auth.Outside("kubectl get pods"); agreed {
		t.Error("plan mode does not ask")
	}
}

// With the sandbox off, what the rules allow runs, and a person or the second model decides
// about everything else, without a word of a sandbox that would leave it to the person.
func TestTheSandboxTurnedOff(t *testing.T) {
	t.Parallel()
	for mode, asks := range map[string]map[string]bool{
		"default": {"go test ./...": false, "git status": false, "make": true, "echo x > out.txt": true},
		"auto":    {"go test ./...": false, "git status": false, "make": true, "echo x > out.txt": true, "python3 -c 'print(1)'": true},
	} {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Config: config.PermissionsConfig{DefaultMode: mode, AllowCommands: []string{"go test"}, DenyCommands: []string{"rm"}}, WorktreeRoot: t.TempDir(), HomeKodeDir: t.TempDir(),
			SandboxAvailable: true, SandboxOff: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		for command, asks := range asks {
			plan := auth.EvaluateShell(command)
			if want := map[bool]agent.Decision{true: agent.DecisionAsk, false: agent.DecisionAllow}[asks]; plan.Decision != want || strings.Contains(plan.Reason, "OS sandbox") || plan.HideDenied {
				t.Errorf("%s, %s: %+v", mode, command, plan)
			}
		}
		if plan := auth.EvaluateShell("rm -rf x"); plan.Decision != agent.DecisionDeny {
			t.Errorf("%s: a forbidden command: %+v", mode, plan)
		}
	}
}
