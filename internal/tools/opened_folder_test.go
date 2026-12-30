package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const yesOpens = ", and a yes opens that folder to this one command"

// The yes of a person to a plain cp opens the one folder of documents that it names,
// to that command alone. No yes opens a place with keys, settings or programs.
func TestAYesOpensTheFolderThatAPlainCopyNames(t *testing.T) {
	t.Parallel()
	env, home := homeWithDocuments(t)
	downloads, docs := filepath.Join(home, "Downloads"), filepath.Join(home, "Documents")
	for command, opens := range map[string]string{
		"cp x.pdf " + downloads + "/":             downloads,
		"cp x.pdf " + downloads + "/y.pdf":        downloads,
		"cp -v -p x.pdf y.pdf " + downloads:       downloads,
		"cp 'a b.pdf' " + docs + "/letters":       docs + "/letters",
		"mv x.pdf " + downloads:                   "",
		"cp *.pdf " + downloads:                   "",
		"cp ?R stage " + downloads:                "",
		"cp x " + docs + "/letters/*":             "",
		"cp x " + downloads + " -v":               "",
		"cp x " + docs + "/letters/.envrc":        "",
		"cp x " + docs + "/repo/src/":             "",
		"cp x.pdf " + home + "/":                  "",
		"cp x " + home + "/.ssh/":                 "",
		"cp x " + downloads + "/link/":            "",
		"cp x " + home + "/Library/LaunchAgents/": "",
		"cp x " + home + "/bin/":                  "",
		"cp x " + docs + "/repo/":                 "",
		"cp x " + docs + "/bare/hooks/":           "",
		"cp x " + docs + "/Tool.APP/Contents/":    "",
		"cp x " + docs + "/dotfiles/":             "",
		"cp x " + docs + "/closed/":               "",
		"cp x " + docs + "/":                      "", // what deny_paths closes lies in it
		"cp x " + downloads + "/nowhere/deep/x":   "",
		"cp -R stage/. " + downloads + "/":        "",
		"cp -t " + downloads + " x":               "",
		"cp " + docs + "/letters/a.txt .":         "",
		"mkdir " + downloads + "/new":             "",
		"echo x > " + downloads + "/x":            "",
		"cp x " + downloads + "/ && make":         "",
		`cp "$(make name)" ` + downloads + "/":    "",
		"FOO=1 cp x " + downloads + "/":           "",
		"/bin/cp x " + downloads + "/":            "",
		"cp x " + downloads + "/ 2> " + downloads: "",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			ran := yesTo(t, env, true, nil, command, "make all")
			if got := ran.opened(0); got != opens {
				t.Errorf("the command may write in %q, want %q", got, opens)
			}
			if told := strings.HasSuffix(ran.asked, yesOpens); told != (opens != "") || told && ran.asked != "it writes in "+opens+yesOpens {
				t.Errorf("asking because %q", ran.asked)
			}
			if path := ran.path(0); opens != "" && path != "/usr/bin:/bin" {
				t.Errorf("cp is looked for in %q", path)
			}
			if got := ran.opened(1); got != "" {
				t.Errorf("the next command may write in %q too", got)
			}
		})
	}
}

func TestNothingButThatYesOpensTheFolder(t *testing.T) {
	t.Parallel()
	env, home := homeWithDocuments(t)
	command := "cp x.pdf " + filepath.Join(home, "Downloads", "in") + "/"
	if got := yesTo(t, env, false, nil, command).opened(0); got != "" {
		t.Errorf("after the yes of a rule or a model it may write in %q", got)
	}
	swap := func() {
		in := filepath.Join(home, "Downloads", "in")
		if err := os.Remove(in); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(filepath.Join(home, ".ssh"), in); err != nil {
			t.Error(err)
		}
	}
	if got := yesTo(t, env, true, swap, command).opened(0); got != "" {
		t.Errorf("after the folder was swapped while the question was open it may write in %q", got)
	}
}

// homeWithDocuments has a home with folders for documents, and in them what no yes opens.
func homeWithDocuments(t *testing.T) (*testSuiteEnv, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		"Downloads/in", ".ssh", "bin", "Library/LaunchAgents", "Documents/letters", "Documents/closed", "Documents/repo/.git",
		"Documents/bare/hooks", "Documents/bare/HEAD", "Documents/Tool.APP/Contents", "Documents/repo/src", "Documents/dotfiles",
	} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"Downloads/link": ".ssh", ".zshrc": "Documents/dotfiles/zshrc"} {
		if err := os.WriteFile(filepath.Join(home, "Documents/dotfiles/zshrc"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(home, target), filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	env := setupTestSuiteEnv(t, "default")
	env.ws.UserHomeDir = home
	env.authorizer, err = agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:              config.PermissionsConfig{DefaultMode: "default", DenyPaths: []string{filepath.Join(home, "Documents/closed")}},
		WorktreeRoot:        env.ws.WorktreeRoot,
		HomeKodeDir:         env.ws.HomeDir,
		PermissionsFilePath: env.ws.PermissionsFilePath,
		SandboxTmpDir:       env.ws.SandboxTmpDir,
		SandboxAvailable:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return env, home
}

// ranCommands is what became of commands: why the first was asked about, and with what each ran.
type ranCommands struct {
	asked    string
	specs    []procgroup.Spec
	policies []*sandbox.Policy
}

// opened is where outside the workspace the command i might write that no other command may.
func (r ranCommands) opened(i int) string {
	if r.policies[i] == nil { // outside the sandbox, which the question says
		return ""
	}
	return strings.Join(r.policies[i].ExtraWritePaths, " ")
}

func (r ranCommands) path(i int) string {
	for _, kv := range slices.Backward(r.specs[i].Env) {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok {
			return path
		}
	}
	return ""
}

// yesTo runs commands, each after a yes that byPerson says a person gave. meanwhile runs
// while the first question is open.
func yesTo(t *testing.T, env *testSuiteEnv, byPerson bool, meanwhile func(), commands ...string) (ran ranCommands) {
	t.Helper()
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(_ context.Context, spec procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
			ran.specs, ran.policies = append(ran.specs, spec), append(ran.policies, p)
			return procgroup.Result{}, nil
		}
		o.Workspace, o.SandboxStatus = env.ws, sandbox.Status{Available: true, Backend: "seatbelt"}
		o.Approver = &fakeApprover{interactive: true, onShell: func(req ui.ShellPrompt) (ui.ApprovalResult, error) {
			if ran.asked == "" {
				ran.asked = req.Reason
				if meanwhile != nil {
					meanwhile()
				}
			}
			return ui.ApprovalResult{Approved: true, ByPerson: byPerson, Choice: ui.ChoiceYes}, nil
		}}
	})
	for _, command := range commands {
		if _, err := reg.Execute(t.Context(), "bash", mustJSON(t, map[string]any{"command": command})); err != nil {
			t.Fatal(err)
		}
	}
	if len(ran.specs) != len(commands) {
		t.Fatalf("%d of %d commands ran", len(ran.specs), len(commands))
	}
	return ran
}
