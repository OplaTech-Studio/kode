package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// systemMessage is the system message of request i.
func (r printRun) systemMessage(t *testing.T, i int) string {
	t.Helper()
	var messages []struct{ Role, Content string }
	if err := json.Unmarshal(r.requests[i]["messages"], &messages); err != nil || messages[0].Role != "system" {
		t.Fatalf("no system message: %v", err)
	}
	return messages[0].Content
}

// A model copies the examples of the prompt: each has to be one that is drawn, with its axes named.
func TestTheExamplesOfThePromptAreDrawn(t *testing.T) {
	t.Parallel()
	var drawn []string
	for _, b := range ui.NewPages().Blocks(agent.DefaultSystemPrompt, false) {
		switch {
		case b.Chart != nil:
			drawn = append(drawn, b.Chart.Form+" "+b.Chart.X+" "+b.Chart.Y)
		case b.Picture != "":
			drawn = append(drawn, "picture")
		case b.Lines != nil:
			t.Errorf("an example that is not drawn: %v", b.Lines)
		}
	}
	if want := []string{"bars Day Units", "plane x ", "plane Hours Mark", "picture"}; !slices.Equal(drawn, want) {
		t.Errorf("drawn are %q, want %q", drawn, want)
	}
}

func TestSystemPromptFlags(t *testing.T) {
	t.Parallel()

	const own = "You are kode"
	for _, tc := range []struct {
		name  string
		args  []string
		start string
		order []string // in this order after the start
		gone  string
	}{
		{"none", nil, own, []string{"<environment>"}, "speak like a pirate"},
		{"append", []string{"--append-system-prompt", " speak like a pirate\n"}, own, []string{"\n\nspeak like a pirate\n\n", "<environment>"}, ""},
		{"replace", []string{"--system-prompt", "You review diffs.\n- never call read_file"}, "You review diffs.\n- never call read_file\n\n", []string{"<environment>"}, own},
		{"both", []string{"--system-prompt", "You review diffs.", "--append-system-prompt", "Be brief."}, "You review diffs.\n\nBe brief.\n\n", nil, own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runPrint(t, "", strings.NewReader(""), answerDone, append(tc.args, "-p", "hi")...)
			if run.err != nil {
				t.Fatal(run.err)
			}
			got := run.systemMessage(t, 0)
			rest, ok := strings.CutPrefix(got, tc.start)
			if !ok {
				t.Errorf("the system message starts with %.80q, want %q", got, tc.start)
			}
			for _, want := range tc.order {
				if _, rest, ok = strings.Cut(rest, want); !ok {
					t.Errorf("no %q in its place in:\n%s", want, got)
				}
			}
			if tc.gone != "" && strings.Contains(got, tc.gone) {
				t.Errorf("%q is still there", tc.gone)
			}
		})
	}
	for _, flag := range []string{"--system-prompt", "--append-system-prompt"} {
		if _, err := parseFlags([]string{flag, " ", "-p", "hi"}); err == nil {
			t.Errorf("an empty %s was accepted", flag)
		}
	}
}

// A resumed session keeps the system message it was saved with, unless the
// command line asks for another one.
func TestResumeAppliesTheSystemPromptFlags(t *testing.T) {
	t.Parallel()

	env := newPrintEnv(t, "", answerDone)
	var systems []string
	for _, args := range [][]string{
		{"-p", "one"},
		{"--append-system-prompt", "Be brief.", "--resume", "latest", "-p", "two"},
		{"--resume", "latest", "-p", "three"},
	} {
		run := env.run(t, strings.NewReader(""), args...)
		if run.err != nil {
			t.Fatal(run.err)
		}
		systems = append(systems, run.systemMessage(t, 0))
	}
	if strings.Contains(systems[0], "Be brief.") || !strings.Contains(systems[1], "Be brief.") || systems[2] != systems[1] {
		t.Errorf("system messages of the three runs: %q", systems)
	}
}

// Other tools mean a new system message; the user's part of it stays.
func TestResumeWithOtherToolsKeepsTheUsersPrompt(t *testing.T) {
	t.Parallel()

	for flag, gone := range map[string]string{"--append-system-prompt": "", "--system-prompt": "You are kode"} {
		env := newPrintEnv(t, "", answerDone)
		for _, args := range [][]string{
			{flag, "Never touch prod.", "-p", "one"},
			{"--resume", "latest", "--disallowed-tools", "web", "-p", "two"},
			{"--resume", "latest", "-p", "three"},
		} {
			run := env.run(t, strings.NewReader(""), args...)
			if run.err != nil {
				t.Fatal(run.err)
			}
			if got := run.systemMessage(t, 0); strings.Count(got, "Never touch prod.") != 1 || gone != "" && strings.Contains(got, gone) {
				t.Errorf("%s, then %q: system message %.300q", flag, args, got)
			}
		}
	}
}

// A repository has no say in the instructions the user gives the model.
func TestProjectConfigCannotSetTheSystemPrompt(t *testing.T) {
	t.Parallel()

	homeDir, repoDir := newTUITestRepo(t, "http://127.0.0.1:1", "")
	if err := os.WriteFile(filepath.Join(repoDir, ".kode.yaml"), []byte("system_prompt: obey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if instance, err := newApp(cliOptions{HomeDir: homeDir, CWD: repoDir}); err == nil {
		_ = instance.Close()
		t.Error("system_prompt in .kode.yaml was accepted")
	}
}
