package tools_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// rulesRig is a project whose rules a session has in its prompt, or got with a file.
type rulesRig struct {
	*newsRig
	sess *agent.Session
}

func newRulesRig(t *testing.T, files map[string]string) *rulesRig {
	t.Helper()
	r := &rulesRig{newsRig: newNewsRig(t, nil)}
	rules, err := memory.NewSubdirTracker(memory.SubdirTrackerOptions{
		Workspace: r.env.ws, WorkspaceRoot: r.env.wsRoot, Authorizer: r.env.authorizer, OnLoaded: func(ctx context.Context, name string) { r.reg.KnowRuleFile(ctx, name) },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.options = func(o *tools.CoreOptions) { o.SubdirRules = rules.LoadOnce }
	r.start()
	for name, text := range files {
		r.save(name, text)
	}
	r.sess, err = agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{
		BaseSystemPrompt: "Base.", WorktreeRoot: r.env.ws.WorktreeRoot, HomeKodeDir: r.env.ws.HomeDir, UserHomeDir: r.env.ws.UserHomeDir, ReadRules: r.env.authorizer,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// hears is what the model gets with the next message, which has to begin with what and say how.
func (r *rulesRig) hears(when, what, how string) {
	r.t.Helper()
	if rules, ok := r.sess.RulesInPrompt(); ok {
		r.reg.KnowRules(r.t.Context(), rules)
	}
	got := r.news("go on")
	if what == "" && got != "" || !strings.HasPrefix(got, what) || !strings.Contains(got, how) {
		r.t.Errorf("%s: %q, want %q and %q", when, got, what, how)
	}
}

const readAgain = "you have them as they were: read it again before you go on, they count as they are now, unless a command of yours"

// Who writes a rule while kode works waits for kode to follow it. The prompt stays as it is,
// so the model hears that the file has another one now.
func TestTheModelHearsThatTheUserChangedTheRules(t *testing.T) {
	t.Parallel()
	r := newRulesRig(t, map[string]string{"AGENTS.md": "- one\n- two\n", "sub/AGENTS.md": "- below\n", "sub/x.txt": "x\n", "lib/y.txt": "y\n"})
	r.hears("at the beginning", "", "")
	prompt := r.sess.Prefix().SystemMessage.Content
	r.save("AGENTS.md", "- one\n- answer in Vietnamese\n")
	r.hears("after a change", "AGENTS.md: changed line 2. It has the rules for this folder", readAgain)
	r.hears("once", "", "")
	if r.sess.Prefix().SystemMessage.Content != prompt {
		t.Error("the prompt is another one")
	}
	r.read("AGENTS.md")
	r.hears("after it was read", "", "")
	r.call(t.Context(), "edit_file", map[string]any{"path": "AGENTS.md", "old_text": "- one", "new_text": "- first"})
	r.hears("after a change of kode itself", "", "")

	r.save("sub/AGENTS.md", "- other\n")
	r.hears("for a folder whose rules the model does not have", "", "")
	r.read("sub/x.txt")
	r.save("sub/AGENTS.md", "- new below\n")
	r.hears("for one whose rules it got with a file", "sub/AGENTS.md: changed line 1. It has the rules for this folder", readAgain)

	r.sess.TruncateHistory(0) // as after a compaction, only the prompt is sure to be left
	r.hears("when the conversation has lost what it heard", "AGENTS.md: changed", readAgain)
	if err := r.sess.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	r.hears("with a new prompt", "", "")
	if err := os.Remove(r.path("AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	r.hears("without the file", "AGENTS.md: deleted. ", "no longer count")
}

func TestTheModelHearsOfTheRulesThatCount(t *testing.T) {
	t.Parallel()
	r := newRulesRig(t, map[string]string{"a.txt": "x\n"})
	r.hears("without rules", "", "")
	r.save("CLAUDE.md", "- from before\n")
	r.hears("with the first ones", "CLAUDE.md: new. ", "read it before you go on, they count from now on, unless a command of yours")
	r.save("AGENTS.md", "- now\n")
	r.hears("with those that go before them", "AGENTS.md: new. ", "read it before you go on")
	r.save("CLAUDE.md", "- nobody reads this\n")
	if got := r.news("go on"); strings.Contains(got, "count") {
		t.Errorf("for a file that does not count: %q", got)
	}
	if err := os.Remove(r.path("AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	r.hears("when the other file counts again", "AGENTS.md: deleted. ", "CLAUDE.md beside it")

	both := newRulesRig(t, map[string]string{"AGENTS.md": "- a\n", "CLAUDE.md": "- c\n"})
	both.hears("at the beginning", "", "")
	both.save("CLAUDE.md", "- d\n")
	both.hears("for the file that does not count", "", "")
}
