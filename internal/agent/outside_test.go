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
// commands of a client that show something, and what reads their output: never code of the
// project, a wrapper around another command, a file, a key, or what a rule asks about.
func TestWhatAYesForTheSessionCoversOutsideTheSandbox(t *testing.T) {
	t.Parallel()
	auth, repo, _ := newTestAuthorizer(t, config.PermissionsConfig{
		DefaultMode: "default", AllowCommands: []string{"kubectl", "make"}, AskCommands: []string{"kubectl logs prod"},
	})
	if err := os.Symlink("/etc", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pod.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, first := range []string{"kubectl get pods", "kubectl logs web", "docker ps", "helm list"} {
		kinds, agreed := auth.Outside(first)
		if len(kinds) != 1 || agreed {
			t.Fatalf("%s before any yes: %q, %v", first, kinds, agreed)
		}
		if err := auth.AllowOutside(kinds); err != nil {
			t.Fatal(err)
		}
	}
	for command, kinds := range map[string]string{
		"kubectl get pods -A":                                "kubectl get",
		"kubectl -n web get pods -o wide | head -5":          "kubectl get",
		"kubectl get pods -n web --output=json | grep -i up": "kubectl get",
		"kubectl get pods && docker ps -a | wc -l":           "docker ps, kubectl get",
		"kubectl logs deploy/web --tail=100 | tail -n 5":     "kubectl logs",
		"helm list -A": "helm list",
	} {
		if got, agreed := auth.Outside(command); strings.Join(got, ", ") != kinds || !agreed {
			t.Errorf("%s: %q, %v", command, got, agreed)
		}
	}
	for _, command := range []string{
		// another command behind the one that is agreed to
		"kubectl get pods; command kubectl delete pod web", "kubectl get pods; nohup kubectl delete ns prod", "env kubectl get pods", "timeout 5 docker ps",
		"exec helm list", "kubectl get pods | xargs kubectl delete pod", "kubectl get pods; make", "kubectl get pods; kubectl describe pod web",
		"kubectl get pods; git status", "cd sub && kubectl get pods", "kubectl get pods; go list ./...", "kubectl get pods; ls",
		"kubectl get pods; grep -rn hidden .", "kubectl get pods | grep x pod.yaml", "kubectl get pods | head pod.yaml", "kubectl get pods | head -n x",
		"kubectl get $(make name)", "KUBECONFIG=k kubectl get pods", "kubectl get pods > pods.txt", "kubectl get pods &", "! kubectl get pods", "./kubectl get pods",
		// an option that the client does not know there takes the next word with it
		"kubectl -w get proxy", "kubectl -A get pods", "docker -a ps kill", "helm -a list uninstall web", "kubectl get -- pods",
		// a file, a place or a server
		"kubectl get -f pod.yaml", "kubectl get pod.yaml", "kubectl get link/x", "kubectl get ~/x", "kubectl get ../x", "kubectl get --kubeconfig=k pods",
		"kubectl get --server https://elsewhere pods", "kubectl get pods -o go-template-file=/etc/hosts", "kubectl get pods -o=go-template-file=x",
		"kubectl get pods --output=custom-columns-file=x", "kubectl get pods --output jsonpath-file=x", "kubectl get pods -ojson", "kubectl get --raw /api",
		// a key, or what changes something
		"kubectl get secret web -o yaml", "kubectl get pods,secrets", "kubectl delete pod web", "kubectl config set clusters.prod.server elsewhere:6443",
		"kubectl exec web reboot", "kubectl cp web:x .envrc", "kubectl rollout undo deploy/web", "helm repo remove x", "helm get values web", "helm status web -o json", "helm list --output=yaml",
		"aws ec2 describe-instances", "gcloud compute instances list", "docker run -v /:/host alpine", "docker inspect web", "ssh -o ProxyCommand=x host",
		// gh asks the git of a directory that is no repository of the user
		"gh pr list",
		"kubectl logs prod", "make", "ls",
	} {
		if kinds, agreed := auth.Outside(command); agreed {
			t.Errorf("%s runs without a question, as %q", command, kinds)
		}
	}
	for _, command := range []string{"kubectl delete pod web", "gh pr checkout 12", "gh api user", "gh repo view elsewhere.example/o/r", "gh pr -c list close 5", "gh -s pr list close 5", "aws s3 ls", "kubectl config view"} {
		if kinds, _ := auth.Outside(command); len(kinds) != 0 {
			t.Errorf("%s can be agreed to for the session, as %q", command, kinds)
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

func TestWhatNeedsASignInIsReadFromTheCommandsNotTheText(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]bool{
		"gh pr view 47": true, "cd sub && kubectl get pods": true, "git add . && git push -u origin main": true, "git -C sub push": true,
		"env docker ps": true, "if true; then ssh host; fi": true,
		"git commit -m push": false, "git commit -m 'Images\n\ndocker compose starts them'": false, "cat <<'X'\ngh pr list\nX": false, "echo kubectl": false, "go test ./...": false,
	} {
		if got := agent.SignsIn(command); got != want {
			t.Errorf("%s: %v", command, got)
		}
	}
}

// With the sandbox off, what the rules allow runs, and a person or the second model decides
// about everything else, without a word of a sandbox that would leave it to the person.
func TestTheSandboxTurnedOff(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	for _, dir := range []string{".git/HEAD", "sub"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	unheld := func(mode, root string) *agent.Authorizer {
		auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
			Config:       config.PermissionsConfig{DefaultMode: mode, AllowCommands: []string{"go test"}, DenyCommands: []string{"rm"}, DenyPaths: []string{".env"}},
			WorktreeRoot: root, HomeKodeDir: t.TempDir(), SandboxAvailable: true, SandboxOff: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return auth
	}
	for _, mode := range []string{"default", "auto"} {
		auth := unheld(mode, repo)
		for command, want := range map[string]agent.Decision{
			"go test ./...": agent.DecisionAllow, "git status": agent.DecisionAllow, "ls sub": agent.DecisionAllow, "grep -n x a.txt": agent.DecisionAllow,
			"make": agent.DecisionAsk, "echo x > out.txt": agent.DecisionAsk, "python3 -c 'print(1)'": agent.DecisionAsk,
			"cd sub && git status": agent.DecisionAsk,                                                                                                                                         // the agent can have made a repository there, which names a program
			"grep -rn hidden .":    agent.DecisionAsk, "rg hidden": agent.DecisionAsk, "git log -p": agent.DecisionAsk, "git status -vv": agent.DecisionAsk, "mv sub sub2": agent.DecisionAsk, // deny_paths hides nothing now
			"rm -rf x": agent.DecisionDeny, "cat .env": agent.DecisionDeny,
		} {
			if plan := auth.EvaluateShell(command); plan.Decision != want || strings.Contains(plan.Reason, "OS sandbox") || plan.HideDenied {
				t.Errorf("%s, %s: %+v", mode, command, plan)
			}
		}
	}
	bounded := unheld("auto", repo).NarrowChild(false, nil).WithBounds(agent.Bounds{NoNetwork: true})
	if plan := bounded.EvaluateShell("sh show.sh"); !plan.HideDenied || bounded.SandboxOff() {
		t.Errorf("an agent that the sandbox holds all the same: %+v", plan)
	}
	if plan := unheld("auto", t.TempDir()).EvaluateShell("git status"); plan.Decision != agent.DecisionAsk {
		t.Errorf("git in a directory that is no repository: %+v", plan)
	}
}
