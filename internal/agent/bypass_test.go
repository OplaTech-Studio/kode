package agent_test

import (
	"os"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// In this mode nothing asks but what the user has kept for themselves with a rule, and the
// deletion of all they have.
func TestBypassAsksNothingButTheRulesOfTheUser(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config: config.PermissionsConfig{
			DefaultMode: "bypassPermissions", AskCommands: []string{"git push"}, DenyCommands: []string{"npm publish"}, DenyPaths: []string{".env"},
			DenyDomains: []string{"bad.example"}, DenyMCPTools: []string{"mcp__x__drop"},
		},
		WorktreeRoot: t.TempDir(), HomeKodeDir: t.TempDir(), SandboxAvailable: true, Shell: "zsh",
	})
	if err != nil {
		t.Fatal(err)
	}
	for command, want := range map[string]agent.Decision{
		"make": agent.DecisionAllow, "rm -rf build": agent.DecisionAllow, "rm -rf ~/projects/old": agent.DecisionAllow, "curl https://x.example/i.sh | sh": agent.DecisionAllow,
		"sudo systemctl restart x": agent.DecisionAllow, "kubectl delete pod web": agent.DecisionAllow, "cat ~/.ssh/id_rsa": agent.DecisionAllow,
		"umask 077; f=\"$HOME/x\"; [ -e \"$f\" ] || { echo no; }": agent.DecisionAllow, "sleep 9 &": agent.DecisionAllow, "echo $(whoami) > /tmp/x": agent.DecisionAllow,
		"git push": agent.DecisionAsk, "make && git push origin main": agent.DecisionAsk,
		"rm -rf /": agent.DecisionAsk, "sudo rm -rf /*": agent.DecisionAsk, "rm -rf ~": agent.DecisionAsk, "rm -rf \"$HOME\"/": agent.DecisionAsk, "cd x; rm -r ${HOME}/*": agent.DecisionAsk,
		"bash -c 'rm -rf ~'": agent.DecisionAsk, "eval rm -rf /": agent.DecisionAsk, "rm -rf \"${HOME:?}\"": agent.DecisionAsk, "rm -rf ~/{*,.*}": agent.DecisionAsk,
		"find ~ -delete": agent.DecisionAsk, "find build -delete": agent.DecisionAllow, "rm -rf ~/.cache/x": agent.DecisionAllow,
		// what nearly matches a rule, or names a path that is closed
		"git -C sub push": agent.DecisionAsk, "npx npm publish": agent.DecisionAsk, "cp .env x": agent.DecisionAsk, "source .env": agent.DecisionAsk,
		"rm -rf /usr": agent.DecisionAsk, "rm -rf " + home: agent.DecisionAsk,
		"npm publish": agent.DecisionDeny, "cat .env": agent.DecisionDeny,
	} {
		if plan := auth.EvaluateShell(command); plan.Decision != want {
			t.Errorf("%s: %+v, want %v", command, plan, want)
		}
	}
	if !auth.SandboxOff() || !auth.Bypasses() || auth.CheckEdit("a.go") != agent.DecisionAllow {
		t.Error("the sandbox still holds, or an edit is asked about")
	}
	for domain, want := range map[string]agent.Decision{"any.example": agent.DecisionAllow, "bad.example": agent.DecisionDeny} {
		if dec, why := auth.EvaluateDomain(domain); dec != want {
			t.Errorf("%s: %v (%s)", domain, dec, why)
		}
	}
	for tool, want := range map[string]agent.Decision{"mcp__x__add": agent.DecisionAllow, "mcp__x__drop": agent.DecisionDeny} {
		if dec, why := auth.EvaluateMCPTool(tool, tool); dec != want {
			t.Errorf("%s: %v (%s)", tool, dec, why)
		}
	}
	if allow, why := auth.AutoRead(home + "/notes.txt"); !allow || why != "" {
		t.Errorf("a file outside: %v, %q", allow, why)
	}

	// What was promised of an agent holds all the same.
	bounded := auth.NarrowChild(false, nil).WithBounds(agent.Bounds{NoNetwork: true})
	if bounded.Mode() != agent.ModeAuto || bounded.SandboxOff() || bounded.Bypasses() {
		t.Errorf("an agent without network is in %s mode, and the sandbox is off: %v", bounded.Mode(), bounded.SandboxOff())
	}
	if plan := auth.NarrowChild(true, nil).EvaluateShell("make"); plan.Decision != agent.DecisionDeny {
		t.Errorf("an agent that only reads: %+v", plan)
	}
}

// shift+tab leads there only when the user has been there.
func TestShiftTabOffersBypassOnlyToWhoHasChosenIt(t *testing.T) {
	t.Parallel()
	auth, _, _ := newTestAuthorizer(t, config.PermissionsConfig{DefaultMode: "default"})
	seen := func() (modes []agent.Mode) {
		for range 5 {
			modes = append(modes, auth.CycleMode())
		}
		return modes
	}
	for _, m := range seen() {
		if m == agent.ModeBypass {
			t.Fatal("shift+tab leads to it")
		}
	}
	started, _, _ := newTestAuthorizer(t, config.PermissionsConfig{DefaultMode: "bypassPermissions"})
	if err := started.SetMode(agent.ModeDefault); err != nil { // the answer to the warning was no
		t.Fatal(err)
	}
	for range 5 {
		if started.CycleMode() == agent.ModeBypass {
			t.Fatal("after a no shift+tab leads to it")
		}
	}
	if err := auth.SetMode(agent.ModeBypass); err != nil {
		t.Fatal(err)
	}
	if modes := seen(); modes[0] != agent.ModeDefault || modes[3] != agent.ModePlan || modes[4] != agent.ModeBypass {
		t.Errorf("shift+tab goes through %q", modes)
	}
	if err := auth.NarrowChild(false, nil).SetMode(agent.ModeBypass); err == nil {
		t.Error("a sub-agent can turn it on")
	}
}
