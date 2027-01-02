package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// newArtifactRig is an app with its tools, a session and the /artifacts
// glue, without a terminal.
func newArtifactRig(t *testing.T) (*app, *artifactUI) {
	t.Helper()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1/v1")
	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	sess, _, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	active := newActiveSession()
	inst.Artifacts.SetSession(active.currentID)
	u := &artifactUI{
		app: inst, store: inst.Artifacts, session: sess, active: active, now: time.Now, next: new(string),
		prompter: ui.NewPrompter(ui.PrompterOptions{NonInteractive: true, Out: &bytes.Buffer{}, Styles: ui.NewStyles(true)}),
	}
	return inst, u
}

// keyFeed types into a terminal prompter a step at a time: the test waits for
// what kode shows before the key that answers it, as a person does, so a
// dialog that opens is never handed keys typed before it existed.
type keyFeed struct {
	in     *io.PipeWriter
	inR    *io.PipeReader
	out    *lockedTestBuf
	styles ui.Styles
	seen   int
}

func newKeyFeed(t *testing.T) *keyFeed {
	t.Helper()
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close() })
	return &keyFeed{in: inW, inR: inR, out: &lockedTestBuf{}, styles: ui.NewStyles(true)}
}

// prompter is a prompter on that terminal, as the REPL builds one.
func (f *keyFeed) prompter() *ui.Prompter {
	ed := ui.NewEditor(ui.EditorOptions{In: f.inR, Out: f.out, Styles: f.styles, Terminal: smallTTY{100, 30}})
	return ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: f.out, Styles: f.styles})
}

// press types keys as one batch, as a terminal delivers them.
func (f *keyFeed) press(t *testing.T, keys string) {
	t.Helper()
	if _, err := io.WriteString(f.in, keys); err != nil {
		t.Fatalf("type %q: %v", keys, err)
	}
}

// see waits until what kode printed since the last see shows want.
func (f *keyFeed) see(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		text := f.out.String()
		if i := strings.Index(text[f.seen:], want); i >= 0 {
			f.seen += i + len(want)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("never saw %q; it printed:\n%s", want, text[f.seen:])
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func lastUserMessage(s *agent.Session) string {
	h := s.History()
	if len(h) == 0 {
		return ""
	}
	return h[len(h)-1].Content
}

func TestArtifactCommentsReachTheNextMessageOnce(t *testing.T) {
	t.Parallel()
	_, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindDoc, "report.md", "alpha\nbeta\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 2, LineEnd: 2, Body: "cite the source"}); err != nil {
		t.Fatal(err)
	}
	if n := u.deliverComments(context.Background()); n != 1 {
		t.Fatalf("delivered %d comments, want 1", n)
	}
	msg := lastUserMessage(u.session)
	if !strings.Contains(msg, "<artifact_comments>") || !strings.Contains(msg, `line 2: "beta"`) || !strings.Contains(msg, "cite the source") {
		t.Fatalf("context block = %q", msg)
	}
	saved, err := u.app.Sessions.Load(t.Context(), u.app.Workspace.CWD, u.active.currentID())
	if err != nil || !strings.Contains(fmt.Sprint(saved.History), "cite the source") {
		t.Errorf("they count as sent and are not in the saved session: %v", err)
	}
	if n := u.deliverComments(context.Background()); n != 0 {
		t.Fatalf("comments delivered again: %d", n)
	}
	if strings.Count(lastUserMessage(u.session), "cite the source") != 1 {
		t.Fatal("the block was added twice")
	}
}

// When saving state.db fails (full disk or unwritable storage), deliverComments
// must not mark comments delivered on disk so they are not lost on restart.
func TestDeliverCommentsKeepsCommentsUndeliveredWhenSessionSaveFails(t *testing.T) {
	t.Parallel()
	inst, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindDoc, "report.md", "alpha\nbeta\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 2, LineEnd: 2, Body: "do not lose me"}); err != nil {
		t.Fatal(err)
	}
	// Block state.db opening/writing with a directory (works even as root).
	if err := os.MkdirAll(inst.Workspace.StateDBPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if n := u.deliverComments(t.Context()); n != 0 {
		t.Fatalf("deliverComments on failed save returned %d, want 0", n)
	}
	if msg := lastUserMessage(u.session); strings.Contains(msg, "do not lose me") {
		t.Fatalf("in-memory session kept unsaved comment block: %q", msg)
	}
	open, err := u.store.Open(m.ID)
	if err != nil || len(open) != 1 || open[0].Body != "do not lose me" {
		t.Fatalf("comments after failed session save = %+v, %v; want still undelivered", open, err)
	}
	// Once state.db is writable again, reusing the SAME live session delivers
	// the comment exactly once with no duplicate.
	if err := os.RemoveAll(inst.Workspace.StateDBPath); err != nil {
		t.Fatal(err)
	}
	if n := u.deliverComments(t.Context()); n != 1 || strings.Count(lastUserMessage(u.session), "do not lose me") != 1 {
		t.Fatalf("delivery after recovery = %d, msg=%q", n, lastUserMessage(u.session))
	}
	if open, err := u.store.Open(m.ID); err != nil || len(open) != 0 {
		t.Fatalf("comments after successful delivery = %+v, %v; want none open", open, err)
	}
}

func TestArtifactsApproveOutsidePlanSubmitSwitchesModeAndTellsTheAgent(t *testing.T) {
	t.Parallel()
	inst, u := newArtifactRig(t)
	if err := inst.Authorizer.SetMode(agent.ModePlan); err != nil {
		t.Fatal(err)
	}
	m, _ := u.store.Write(artifact.KindPlan, "plan.md", "1. do it\n")
	shown, err := u.apply(context.Background(), m, ui.ArtifactDecision{Action: ui.ArtifactApprove, Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Authorizer.Mode() != agent.ModeAuto || !strings.Contains(shown, "approved plan.md · mode auto") {
		t.Fatalf("mode %s, shown %q", inst.Authorizer.Mode(), shown)
	}
	if got, _ := u.store.Get(m.ID); got.Status != artifact.StatusApproved {
		t.Fatalf("status = %s", got.Status)
	}
	if msg := lastUserMessage(u.session); !strings.Contains(msg, `approved plan "plan.md"`) || !strings.Contains(msg, "now auto") {
		t.Fatalf("note = %q", msg)
	}

	// The model has written another one until then.
	if _, err := u.store.Write(artifact.KindPlan, "plan.md", "1. do something else\n"); err != nil {
		t.Fatal(err)
	}
	if shown, err := u.apply(t.Context(), m, ui.ArtifactDecision{Action: ui.ArtifactApprove, Mode: "default"}); err == nil || !strings.Contains(err.Error(), "you have read revision 1 of plan.md, and there is revision 2 by now") {
		t.Errorf("a plan that nobody has read: %q, %v", shown, err)
	}
	if got, _ := u.store.Get(m.ID); got.Status == artifact.StatusApproved || inst.Authorizer.Mode() != agent.ModeAuto {
		t.Errorf("status %s, mode %s", got.Status, inst.Authorizer.Mode())
	}
}

func TestArtifactsCtrlGRunsTheEditorAndSavesARevision(t *testing.T) {
	t.Parallel()
	_, u := newArtifactRig(t)
	m, _ := u.store.Write(artifact.KindDoc, "notes.md", "first\n")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	u.editor = []string{self, "--wait"}
	var got procgroup.Spec
	u.runTerminal = func(_ context.Context, spec procgroup.Spec) (int, error) {
		got = spec
		path := spec.Args[len(spec.Args)-1]
		return 0, os.WriteFile(path, []byte("first\nadded by the user\n"), 0o600)
	}
	note, err := u.edit(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "revision 2") {
		t.Fatalf("note = %q", note)
	}
	if text, _ := u.store.Content(m.ID); text != "first\nadded by the user\n" {
		t.Fatalf("content = %q", text)
	}
	if got.Path != self || got.Args[0] != "--wait" || filepath.Dir(got.Args[len(got.Args)-1]) != filepath.Join(u.store.Dir(), m.ID) {
		t.Fatalf("editor spec = %+v", got)
	}
	if left, _ := filepath.Glob(filepath.Join(u.store.Dir(), m.ID, "edit-*")); len(left) != 0 {
		t.Fatalf("editing copy left behind: %v", left)
	}
	// An editor that fails or changes nothing saves nothing.
	u.runTerminal = func(context.Context, procgroup.Spec) (int, error) { return 1, nil }
	if note, _ := u.edit(context.Background(), m); !strings.Contains(note, "nothing saved") {
		t.Fatalf("failed editor note = %q", note)
	}
}

func TestAttachToolsReviewsPlansOnlyAtATerminal(t *testing.T) {
	t.Parallel()
	inst, _ := newArtifactRig(t)
	// The rig attaches without a terminal approver: headless sessions get
	// artifact_read only, so no plan detour is offered.
	if _, ok := inst.Tools.Get("plan_submit"); ok {
		t.Fatal("plan_submit is registered headless")
	}
	if _, ok := inst.Tools.Get("artifact_write"); ok {
		t.Fatal("artifact_write is registered headless")
	}
	if _, ok := inst.Tools.Get("artifact_read"); !ok {
		t.Fatal("artifact_read is not registered")
	}
	p := ui.NewPrompter(ui.PrompterOptions{NonInteractive: true, Out: &bytes.Buffer{}, Styles: ui.NewStyles(true)})
	var r artifact.PlanReviewer = planReviewer{prompter: p, store: inst.Artifacts}
	if r.CanAnswer() {
		t.Fatal("a prompter without a terminal claims it can review plans")
	}
}

// planSubmitFrames is a model that writes a plan, submits it, then answers.
func planSubmitFrames(turn, _ int) []string {
	call := func(id, name string, args any) string {
		raw, _ := json.Marshal(args)
		frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}},
		}}}}})
		return "data: " + string(frame)
	}
	var first string
	switch turn {
	case 1:
		first = call("c1", "artifact_write", map[string]string{"name": "p.md", "kind": "plan", "content": "# Plan\n1. edit\n"})
	case 2:
		first = call("c2", "plan_submit", map[string]string{"name": "p.md"})
	default:
		first = `data: {"choices":[{"delta":{"content":"done"}}]}`
	}
	return []string{first, `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, `data: [DONE]`}
}

func TestPrintModePlanSubmit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mode, want string }{
		// An explicit plan-mode start keeps the plan tools; nobody can
		// approve, and the plan is what was asked for.
		{"plan", "nobody to approve it"},
		// Other headless modes do not offer the plan tools at all.
		{"auto", `unknown tool "plan_submit"`},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			srv := newFakeSSEServer(t, planSubmitFrames)
			base := t.TempDir()
			homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
			if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestProviderConfig(t, homeDir, srv.URL)
			var out, errOut bytes.Buffer
			err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "plan it", PermissionMode: tc.mode},
				strings.NewReader(""), &out, &errOut)
			if err != nil {
				t.Fatalf("runApp: %v\n%s", err, errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("stderr lacks %q:\n%s", tc.want, errOut.String())
			}
			if tc.mode == "plan" && !strings.Contains(errOut.String(), "Artifact(p.md)") {
				t.Fatalf("stderr lacks Artifact(p.md):\n%s", errOut.String())
			}
			if strings.TrimSpace(out.String()) != "done" {
				t.Fatalf("stdout = %q", out.String())
			}
			if _, statErr := os.Stat(filepath.Join(homeDir, "projects")); statErr != nil {
				t.Fatalf("artifact not stored under the test home: %v", statErr)
			}
		})
	}
}
