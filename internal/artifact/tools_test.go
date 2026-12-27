package artifact

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fakeReviewer answers plan_submit with a fixed decision and records the
// plan it was shown; onReview runs first (to add comments as the user would).
type fakeReviewer struct {
	can      bool
	dec      Decision
	err      error
	seen     []Meta
	onReview func(m Meta)
}

func (f *fakeReviewer) CanAnswer() bool { return f.can }

func (f *fakeReviewer) ReviewPlan(_ context.Context, m Meta) (Decision, error) {
	f.seen = append(f.seen, m)
	if f.onReview != nil {
		f.onReview(m)
	}
	return f.dec, f.err
}

type toolRig struct {
	store *Store
	auth  *agent.Authorizer
	tools map[string]tools.Tool
	ctx   context.Context
}

func newToolRig(t *testing.T, mode string, rv PlanReviewer) *toolRig {
	t.Helper()
	dir := t.TempDir()
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:           config.PermissionsConfig{DefaultMode: mode},
		WorktreeRoot:     dir,
		SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	st := newTestStore(t, "s1")
	list, err := NewProvider(ProviderOptions{Store: st, Reviewer: rv, Authorizer: auth, WorkspaceRoot: root}).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := &toolRig{store: st, auth: auth, tools: map[string]tools.Tool{}}
	for _, tl := range list {
		r.tools[tl.Spec().Name] = tl
	}
	r.ctx = tools.WithAgentContext(context.Background(), tools.AgentContext{Name: "main", Authorizer: auth})
	return r
}

func (r *toolRig) call(t *testing.T, name string, args map[string]any) tools.CallOutput {
	t.Helper()
	raw, _ := json.Marshal(args)
	out, err := r.tools[name].Execute(r.ctx, raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

const planText = "# Plan\n\n1. add cache\n2. add tests\n"

func TestArtifactWriteAndReadThroughTools(t *testing.T) {
	t.Parallel()
	r := newToolRig(t, "plan", nil)
	out := r.call(t, "artifact_write", map[string]any{"name": "cache-plan.md", "kind": "plan", "content": planText})
	if out.IsError || out.Summary != "plan · revision 1 · 4 lines · /artifacts to open" || !strings.Contains(out.Content, "call plan_submit") {
		t.Fatalf("write = %+v", out)
	}
	out = r.call(t, "artifact_write", map[string]any{"name": "cache-plan.md", "kind": "plan", "content": planText + "3. ship\n"})
	if out.Summary != "plan · revision 2 · 5 lines · /artifacts to open" {
		t.Fatalf("second write = %+v", out)
	}
	m, _ := r.store.Find(context.Background(), "cache-plan.md")
	if _, err := r.store.Comment(m.ID, Comment{LineStart: 3, LineEnd: 4, Body: "split step 2"}); err != nil {
		t.Fatal(err)
	}
	out = r.call(t, "artifact_read", map[string]any{"name": "cache-plan.md"})
	for _, want := range []string{"revision 2, status draft", "    3\t1. add cache", "lines 3-4", "split step 2"} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("read lacks %q:\n%s", want, out.Content)
		}
	}
	if risk, label := r.tools["artifact_write"].Risk(json.RawMessage(`{"name":"x.md"}`)); risk != tools.RiskEditFile || label != "artifact_write: x.md" {
		t.Errorf("Risk = %v, %q", risk, label)
	}
	if out := r.call(t, "artifact_read", map[string]any{"name": "nope.md"}); !out.IsError {
		t.Errorf("reading a missing artifact did not fail: %+v", out)
	}
}

func TestArtifactWriteImportsWorkspaceMediaOnly(t *testing.T) {
	t.Parallel()
	r := newToolRig(t, "default", nil)
	root := r.tools["artifact_write"].(*writeTool).opts.WorkspaceRoot
	if err := root.WriteFile("shot.png", []byte("\x89PNG..."), 0o600); err != nil {
		t.Fatal(err)
	}
	out := r.call(t, "artifact_write", map[string]any{"name": "login.png", "kind": "media", "path": "shot.png"})
	if out.IsError || !strings.HasPrefix(out.Summary, "media ·") {
		t.Fatalf("import = %+v", out)
	}
	for _, p := range []string{"../outside.png", "/etc/hosts"} {
		if out := r.call(t, "artifact_write", map[string]any{"name": "x.png", "kind": "media", "path": p}); !out.IsError {
			t.Errorf("imported %s from outside the workspace: %+v", p, out)
		}
	}
}

// Opening a FIFO for reading waits for a writer, ignoring cancellation.
func TestArtifactWriteRefusesAFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()
	r := newToolRig(t, "default", nil)
	root := r.tools["artifact_write"].(*writeTool).opts.WorkspaceRoot
	if err := syscall.Mkfifo(filepath.Join(root.Name(), "shot.png"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan tools.CallOutput, 1)
	go func() {
		out, _ := r.tools["artifact_write"].Execute(r.ctx, json.RawMessage(`{"name":"shot.png","kind":"media","path":"shot.png"}`))
		done <- out
	}()
	select {
	case out := <-done:
		if !out.IsError {
			t.Errorf("imported a FIFO: %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("artifact_write is blocked on the FIFO")
	}
}

func TestPlanSubmitOutcomes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		dec        Decision
		wantMode   agent.Mode
		wantStatus Status
		want       []string
	}{
		{"approve in accept edits", Decision{Outcome: OutcomeApproved, Mode: agent.ModeAcceptEdits}, agent.ModeAcceptEdits, StatusApproved,
			[]string{"approved plan", "now accept edits", "Implement the plan", "use a map"}},
		{"approve in auto", Decision{Outcome: OutcomeApproved, Mode: agent.ModeAuto}, agent.ModeAuto, StatusApproved, []string{"now auto"}},
		{"nobody answers", Decision{Outcome: OutcomeApproved, Mode: agent.ModeAuto, Unasked: true}, agent.ModeAuto, StatusApproved, []string{"Nobody answered", "This approves plan"}},
		{"approve each edit", Decision{Outcome: OutcomeApproved, Mode: agent.ModeDefault}, agent.ModeDefault, StatusApproved, []string{"default (approve each edit)"}},
		{"reject", Decision{Outcome: OutcomeRejected, Reason: "too big"}, agent.ModePlan, StatusRejected, []string{"rejected plan", "Reason: too big", "do not edit files"}},
		{"request changes", Decision{Outcome: OutcomeChangesRequested}, agent.ModePlan, StatusChangesRequested,
			[]string{"requested changes", "plan_submit again", `line 3: "1. add cache"`, "use a map"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rv := &fakeReviewer{can: true, dec: tc.dec}
			r := newToolRig(t, "plan", rv)
			// A sub-agent made by the main agent follows the session's mode.
			child := r.auth.NarrowChild(false, nil)
			rv.onReview = func(m Meta) {
				if m.Status != StatusSubmitted {
					t.Errorf("reviewer saw status %s, want submitted", m.Status)
				}
				if _, err := r.store.Comment(m.ID, Comment{LineStart: 3, LineEnd: 3, Body: "use a map"}); err != nil {
					t.Error(err)
				}
			}
			r.call(t, "artifact_write", map[string]any{"name": "p.md", "kind": "plan", "content": planText})
			out := r.call(t, "plan_submit", map[string]any{"name": "p.md"})
			if out.IsError {
				t.Fatalf("plan_submit = %+v", out)
			}
			for _, w := range tc.want {
				if !strings.Contains(out.Content, w) {
					t.Errorf("result lacks %q:\n%s", w, out.Content)
				}
			}
			if r.auth.Mode() != tc.wantMode || child.Mode() != tc.wantMode {
				t.Errorf("mode = %s, sub-agent %s; want %s", r.auth.Mode(), child.Mode(), tc.wantMode)
			}
			m, _ := r.store.Find(context.Background(), "p.md")
			if m.Status != tc.wantStatus {
				t.Errorf("status = %s, want %s", m.Status, tc.wantStatus)
			}
			if open, _ := r.store.Open(m.ID); len(open) != 0 {
				t.Errorf("comments returned with the decision are still undelivered: %+v", open)
			}
		})
	}
}

func TestPlanSubmitRefusals(t *testing.T) {
	t.Parallel()
	t.Run("nobody can answer in -p", func(t *testing.T) {
		t.Parallel()
		r := newToolRig(t, "plan", nil)
		r.call(t, "artifact_write", map[string]any{"name": "p.md", "kind": "plan", "content": planText})
		out := r.call(t, "plan_submit", map[string]any{"name": "p.md"})
		if m, _ := r.store.Find(t.Context(), "p.md"); out.IsError || !strings.Contains(out.Content, "is handed in") || m.Status != StatusSubmitted || r.auth.Mode() != agent.ModePlan {
			t.Fatalf("plan_submit = %+v, mode %s", out, r.auth.Mode())
		}
	})
	t.Run("-p with --permission-mode auto approves itself", func(t *testing.T) {
		t.Parallel()
		r := newToolRig(t, "auto", &fakeReviewer{can: false})
		r.call(t, "artifact_write", map[string]any{"name": "p.md", "kind": "plan", "content": planText})
		out := r.call(t, "plan_submit", map[string]any{"name": "p.md"})
		m, _ := r.store.Find(context.Background(), "p.md")
		if out.IsError || !strings.Contains(out.Content, "approved automatically") || !strings.Contains(out.Content, "--permission-mode auto") ||
			m.Status != StatusApproved || r.auth.Mode() != agent.ModeAuto {
			t.Fatalf("plan_submit = %+v, status %s, mode %s", out, m.Status, r.auth.Mode())
		}
	})
	t.Run("a document is not a plan", func(t *testing.T) {
		t.Parallel()
		rv := &fakeReviewer{can: true}
		r := newToolRig(t, "plan", rv)
		r.call(t, "artifact_write", map[string]any{"name": "notes.md", "content": "x"})
		if out := r.call(t, "plan_submit", map[string]any{"name": "notes.md"}); !out.IsError || len(rv.seen) != 0 {
			t.Fatalf("plan_submit on a doc = %+v", out)
		}
	})
	t.Run("sub-agents cannot submit", func(t *testing.T) {
		t.Parallel()
		rv := &fakeReviewer{can: true}
		r := newToolRig(t, "plan", rv)
		r.call(t, "artifact_write", map[string]any{"name": "p.md", "kind": "plan", "content": planText})
		ctx := tools.WithAgentContext(context.Background(), tools.AgentContext{Name: "helper", IsSubagent: true, Authorizer: r.auth.NarrowChild(false, nil)})
		out, err := r.tools["plan_submit"].Execute(ctx, json.RawMessage(`{"name":"p.md"}`))
		if err != nil || !out.IsError || len(rv.seen) != 0 {
			t.Fatalf("sub-agent plan_submit = %+v, %v", out, err)
		}
	})
	t.Run("ctrl+c in the review cancels the turn", func(t *testing.T) {
		t.Parallel()
		r := newToolRig(t, "plan", &fakeReviewer{can: true, err: ui.ErrInputInterrupted})
		r.call(t, "artifact_write", map[string]any{"name": "p.md", "kind": "plan", "content": planText})
		if _, err := r.tools["plan_submit"].Execute(r.ctx, json.RawMessage(`{"name":"p.md"}`)); err == nil {
			t.Fatal("an interrupted review did not end the turn")
		}
		if r.auth.Mode() != agent.ModePlan {
			t.Fatalf("mode changed to %s", r.auth.Mode())
		}
	})
}

// TestHeadlessProviderOmitsPlanTools: with nobody to review a plan, the
// provider offers artifact_read only, so a headless task cannot detour into
// artifact_write/plan_submit instead of doing the work.
func TestHeadlessProviderOmitsPlanTools(t *testing.T) {
	t.Parallel()
	st := newTestStore(t, "s1")
	list, err := NewProvider(ProviderOptions{Store: st, Headless: true}).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Spec().Name != "artifact_read" {
		names := make([]string, len(list))
		for i, tl := range list {
			names[i] = tl.Spec().Name
		}
		t.Fatalf("headless tools = %v, want [artifact_read]", names)
	}
	full, err := NewProvider(ProviderOptions{Store: st}).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 3 {
		t.Fatalf("interactive tools = %d, want 3", len(full))
	}
}

// Nothing else can read an artifact, so a paragraph on one long line is whole.
func TestLongLinesOfAnArtifactAreWhole(t *testing.T) {
	t.Parallel()
	r := newToolRig(t, "plan", nil)
	paragraph := strings.Repeat("a sentence of the plan. ", 400) + "THE END"
	r.call(t, "artifact_write", map[string]any{"name": "prose.md", "content": "# Plan\n" + paragraph + "\nlast\n"})
	if got := r.call(t, "artifact_read", map[string]any{"name": "prose.md"}).Content; !strings.Contains(got, paragraph) || !strings.Contains(got, "\tlast") {
		t.Errorf("%d bytes without the whole paragraph", len(got))
	}
}

// A long plan is read in parts, each with the comments on its lines, where
// before its middle was cut out.
func TestLongArtifactsAreReadInParts(t *testing.T) {
	t.Parallel()
	r := newToolRig(t, "plan", nil)
	var text strings.Builder
	for i := range 800 {
		fmt.Fprintf(&text, "%s step %d\n", strings.Repeat("-", 30), i+1)
	}
	r.call(t, "artifact_write", map[string]any{"name": "long.md", "kind": "plan", "content": text.String()})
	m, err := r.store.Find(context.Background(), "long.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []int{10, 700, 800} {
		if _, err := r.store.Comment(m.ID, Comment{LineStart: line, LineEnd: line, Body: fmt.Sprintf("about step %d", line)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name        string
		args        map[string]any
		want, avoid []string
	}{
		{"the start", nil, []string{" step 1\n", " step 500\n", "pass start_line=501", "about step 10\n", "(2 comments on other lines)"}, []string{"step 501\n", "about step 700"}},
		{"the rest", map[string]any{"start_line": 501}, []string{" step 501\n", " step 800\n", "about step 700", "about step 800", "(1 comment on other lines)"}, []string{"about step 10\n"}},
		{"a few lines", map[string]any{"start_line": 20, "end_line": 22}, []string{" step 22\n", "(3 comments on other lines)"}, []string{"step 23", "about step"}},
		{"past the end", map[string]any{"start_line": 900}, []string{"past EOF", "(3 comments on other lines)"}, []string{"about step"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"name": "long.md"}
			maps.Copy(args, tc.args)
			got := r.call(t, "artifact_read", args).Content
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("lacks %q", want)
				}
			}
			for _, avoid := range tc.avoid {
				if strings.Contains(got, avoid) {
					t.Errorf("has %q", avoid)
				}
			}
		})
	}
}

// An import copies the file, so it takes the right to read it, also through a
// link.
func TestMediaImportHonorsDenyPaths(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(worktree, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"secrets/scan.png", "logo.png"} {
		if err := os.WriteFile(filepath.Join(worktree, name), png, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("secrets", "scan.png"), filepath.Join(worktree, "link.png")); err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{Config: config.PermissionsConfig{DenyPaths: []string{"secrets/"}}, WorktreeRoot: worktree})
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	tool := &writeTool{ProviderOptions{Store: newTestStore(t, "s1"), Authorizer: auth, WorkspaceRoot: root}}
	for path, denied := range map[string]bool{"logo.png": false, "secrets/scan.png": true, "link.png": true} {
		raw, _ := json.Marshal(map[string]any{"name": "copy.png", "kind": "media", "path": path})
		out, err := tool.Execute(context.Background(), raw)
		if err != nil || out.IsError != denied {
			t.Errorf("import of %s: refused %v, want %v: %s %v", path, out.IsError, denied, out.Content, err)
		}
	}
}

// The dialog says that approving failed, so nothing may be allowed by it.
func TestAPlanWhoseApprovalCannotBeSavedOpensNoMode(t *testing.T) {
	t.Parallel()
	rv := &fakeReviewer{can: true, dec: Decision{Outcome: OutcomeApproved, Mode: agent.ModeAuto}}
	r := newToolRig(t, "plan", rv)
	rv.onReview = func(m Meta) {
		dir := filepath.Join(r.store.Dir(), m.ID)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	r.call(t, "artifact_write", map[string]any{"name": "cache-plan.md", "kind": "plan", "content": planText})
	out := r.call(t, "plan_submit", map[string]any{"name": "cache-plan.md"})
	if !out.IsError && os.Geteuid() != 0 { // root writes anywhere
		t.Errorf("plan_submit = %+v, want that it could not be saved", out)
	}
	if mode := r.auth.Mode(); out.IsError && mode != agent.ModePlan {
		t.Errorf("nothing was approved, and the session is in %s mode", mode)
	}
}
