package ui_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A permission dialog whose request the policy already allows by the time its
// turn comes is answered without showing it.
func TestQueuedPromptAllowedByItsRecheckIsNotShown(t *testing.T) {
	t.Parallel()

	type check = func() bool
	dialogs := []struct {
		name string
		ask  func(p *ui.Prompter, check check) (ui.ApprovalResult, error)
	}{
		{"edit", func(p *ui.Prompter, check check) (ui.ApprovalResult, error) {
			return p.ApproveEdit(context.Background(), ui.EditPrompt{
				AgentName: "task-1", IsSubagent: true, Operation: "edit_file", Path: "a.go",
				OldContent: "a\n", NewContent: "b\n", Recheck: check,
			})
		}},
		{"web", func(p *ui.Prompter, check check) (ui.ApprovalResult, error) {
			return p.ApproveWeb(context.Background(), ui.WebPrompt{
				AgentName: "task-2", IsSubagent: true, Tool: "web_fetch", Domain: "docs.example.com",
				URL: "https://docs.example.com/guide", CanPersistDomain: true, Recheck: check,
			})
		}},
		{"MCP tool", func(p *ui.Prompter, check check) (ui.ApprovalResult, error) {
			return p.ApproveMCPTool(context.Background(), ui.MCPToolPrompt{
				AgentName: "task-3", IsSubagent: true, Server: "docs", Tool: "mcp__docs__search",
				RawTool: "search", Arguments: `{"q":"x"}`, CanPersistTool: true, Recheck: check,
			})
		}},
	}
	for _, tc := range dialogs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The policy allows it meanwhile: nothing is drawn and the answer is yes.
			p, out := answered("", 100)
			res, err := tc.ask(p, func() bool { return true })
			if err != nil || !res.Approved || res.Choice != ui.ChoiceYes {
				t.Fatalf("allowed = (%+v, %v), want approved with ChoiceYes", res, err)
			}
			if out.Len() != 0 {
				t.Errorf("a dialog was drawn although the policy already allowed it:\n%s", out.String())
			}
			// The policy still asks: the dialog shows and the empty input refuses it.
			p, out = answered("", 100)
			res, err = tc.ask(p, func() bool { return false })
			if err != nil || res.Approved || res.Choice != ui.ChoiceNo {
				t.Fatalf("still asking = (%+v, %v), want refused", res, err)
			}
			if out.Len() == 0 {
				t.Error("no dialog was drawn while the policy still asks")
			}
		})
	}
}

// An answer that grants more than what is asked about reaches the caller.
func TestGrantAnswersReachTheCaller(t *testing.T) {
	t.Parallel()

	t.Run("allow all edits", func(t *testing.T) {
		t.Parallel()
		var granted []ui.EditPrompt
		var out bytes.Buffer
		p := ui.NewPrompter(ui.PrompterOptions{
			In: strings.NewReader("2"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(100, 24),
			OnEditGrant: func(_ context.Context, req ui.EditPrompt) { granted = append(granted, req) },
		})
		req := ui.EditPrompt{AgentName: "task-4", Operation: "write_file", Path: "cmd/new.go", NewContent: "package main\n"}
		res, err := p.ApproveEdit(context.Background(), req)
		if err != nil || !res.Approved || res.Choice != ui.ChoiceAutoEdit {
			t.Fatalf("ApproveEdit = (%+v, %v), want ChoiceAutoEdit", res, err)
		}
		if len(granted) != 1 || granted[0].Path != req.Path || granted[0].Operation != req.Operation || granted[0].AgentName != req.AgentName {
			t.Errorf("grant was told %+v, want %+v", granted, req)
		}
	})

	t.Run("don't ask again for an MCP tool", func(t *testing.T) {
		t.Parallel()
		req := ui.MCPToolPrompt{
			AgentName: "main", Server: "docs", Tool: "mcp__docs__search", RawTool: "search",
			Arguments: `{"q":"x"}`, CanPersistTool: true,
		}
		var granted []ui.MCPToolPrompt
		open := func(keys string, out *bytes.Buffer) *ui.Prompter {
			return ui.NewPrompter(ui.PrompterOptions{
				In: strings.NewReader(keys), Out: out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(120, 24),
				OnMCPGrant: func(_ context.Context, r ui.MCPToolPrompt) string { granted = append(granted, r); return "" },
			})
		}
		var out bytes.Buffer
		res, err := open("2", &out).ApproveMCPTool(context.Background(), req)
		if err != nil || !res.Approved || res.Choice != ui.ChoicePersist {
			t.Fatalf("ApproveMCPTool = (%+v, %v), want ChoicePersist", res, err)
		}
		if len(granted) != 1 {
			t.Fatalf("the grant was applied %d times, want once", len(granted))
		}
		if g := granted[0]; g.Server != req.Server || g.Tool != req.Tool || g.RawTool != req.RawTool || g.Arguments != req.Arguments {
			t.Errorf("grant was told %+v, want %+v", g, req)
		}
		// A plain yes grants nothing.
		granted = nil
		var plain bytes.Buffer
		if res, err := open("1", &plain).ApproveMCPTool(context.Background(), req); err != nil || !res.Approved || res.Choice != ui.ChoiceYes {
			t.Fatalf("ApproveMCPTool(1) = (%+v, %v), want a plain yes", res, err)
		}
		if len(granted) != 0 {
			t.Errorf("a plain yes granted %+v", granted)
		}
	})
}

// A judge answers instead of the user, and sees what the dialog would show.
func TestAJudgeAnswersShellWebAndMCPToolDialogs(t *testing.T) {
	t.Parallel()

	dialogs := []struct {
		name string
		ask  func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error)
		want ui.Request
	}{
		{"shell command", func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error) {
			return p.ApproveShell(ctx, ui.ShellPrompt{AgentName: "task-1", IsSubagent: true, Command: "make build", Reason: "writes to the repository root"})
		}, ui.Request{Agent: "task-1", Kind: "shell command", Action: "make build", Reason: "writes to the repository root", How: "terminal false, background false", Plain: true}},
		{"web search", func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error) {
			return p.ApproveWeb(ctx, ui.WebPrompt{
				AgentName: "task-2", IsSubagent: true, Tool: "web_search", Domain: "docs.example.com",
				URL: "https://docs.example.com/s?q=x", Reason: "the domain is not allowed",
			})
		}, ui.Request{Agent: "task-2", Kind: "web request by web_search", Action: "https://docs.example.com/s?q=x (docs.example.com)", Reason: "the domain is not allowed"}},
		{"MCP tool", func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error) {
			return p.ApproveMCPTool(ctx, ui.MCPToolPrompt{
				AgentName: "task-3", IsSubagent: true, Server: "docs", Tool: "mcp__docs__search",
				RawTool: "search", Arguments: `{"q":"x"}`, Reason: "not on the allow list",
			})
		}, ui.Request{Agent: "task-3", Kind: "tool of the MCP server docs", Action: `search {"q":"x"}`, Reason: "not on the allow list"}},
		{"change of a key", func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error) {
			return p.ApproveEdit(ctx, ui.EditPrompt{Operation: "edit_file", Path: ".ssh/config", OldContent: "Host old\n  Port 1\n", NewContent: "Host new\n  Port 1\n", Secret: "keys are there"})
		}, ui.Request{Kind: "change of a file", Action: "edit_file .ssh/config", Reason: "critical in auto mode: keys are there", Writes: "new in .ssh/config:\nHost new\n"}},
		{"move of a key", func(ctx context.Context, p *ui.Prompter) (ui.ApprovalResult, error) {
			return p.ApproveEdit(ctx, ui.EditPrompt{Operation: "move_file", Path: ".ssh/id", NewPath: "notes/id", OldContent: "KEY\n", Secret: "keys are there"})
		}, ui.Request{Kind: "change of a file", Action: "move_file .ssh/id to notes/id", Reason: "critical in auto mode: keys are there"}},
	}
	for _, tc := range dialogs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var saw ui.Request
			var out bytes.Buffer
			p := ui.NewPrompter(ui.PrompterOptions{
				In: strings.NewReader(""), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(100, 24),
				Judge: func(_ context.Context, req ui.Request) (ui.ApprovalResult, bool) {
					saw = req
					return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, true
				},
			})
			res, err := tc.ask(context.Background(), p)
			if err != nil || !res.Approved || res.Choice != ui.ChoiceYes {
				t.Fatalf("the judge's yes = (%+v, %v)", res, err)
			}
			if saw != tc.want {
				t.Errorf("the judge was asked about %+v, want %+v", saw, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("the user saw a dialog the judge answered:\n%s", out.String())
			}
		})
	}

	t.Run("the judge's refusal carries its reason to the model", func(t *testing.T) {
		t.Parallel()
		p := ui.NewPrompter(ui.PrompterOptions{
			In: strings.NewReader("1"), Out: io.Discard, Styles: ui.NewStyles(true), Terminal: newFakeTTY(100, 24),
			Judge: func(context.Context, ui.Request) (ui.ApprovalResult, bool) {
				return ui.ApprovalResult{Choice: ui.ChoiceNo, Feedback: "use the copies in docs/"}, true
			},
		})
		res, err := p.ApproveWeb(context.Background(), ui.WebPrompt{Tool: "web_fetch", Domain: "docs.example.com", URL: "https://docs.example.com"})
		if err != nil || res.Approved || res.Choice != ui.ChoiceNo || res.Feedback != "use the copies in docs/" {
			t.Errorf("the judge's no = (%+v, %v)", res, err)
		}
	})
}

// In auto mode a command may read one outside directory if the user allows it
// for the session, and the answer says so.
func TestShellDialogOffersReadingADirectoryForTheSession(t *testing.T) {
	t.Parallel()

	var granted []ui.ShellPrompt
	var out bytes.Buffer
	p := ui.NewPrompter(ui.PrompterOptions{
		In: strings.NewReader("2"), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(120, 24),
		OnShellGrant: func(_ context.Context, req ui.ShellPrompt) string { granted = append(granted, req); return "" },
	})
	req := ui.ShellPrompt{
		AgentName: "main", Command: "cat /opt/data/report.csv",
		Reason: "reads /opt/data outside the workspace", AllowReadDir: "/opt/data",
	}
	res, err := p.ApproveShell(context.Background(), req)
	if err != nil || !res.Approved || res.Choice != ui.ChoicePersist {
		t.Fatalf("ApproveShell = (%+v, %v), want ChoicePersist", res, err)
	}
	want := []string{"1. Yes", "2. Yes, and allow reading /opt/data for this session", "3. No, and tell kode what to do differently (esc)"}
	if got := optionsIn(out.String()); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("options = %q, want %q", got, want)
	}
	if len(granted) != 1 || granted[0].AllowReadDir != "/opt/data" || granted[0].Command != req.Command {
		t.Errorf("the grant was told %+v", granted)
	}

	// A command whose prefix can be remembered offers that answer instead.
	p2, out2 := answered("1", 120)
	if _, err := p2.ApproveShell(context.Background(), ui.ShellPrompt{
		Command: "free -m", PersistPrefixes: []string{"free"}, CanPersistPrefix: true, AllowReadDir: "/proc",
	}); err != nil {
		t.Fatal(err)
	}
	if opts := optionsIn(out2.String()); len(opts) != 3 || !strings.Contains(opts[1], "`free` commands") || strings.Contains(out2.String(), "allow reading /proc") {
		t.Errorf("options = %q, want the command grant and no directory answer:\n%s", opts, out2.String())
	}
}

// The web dialog names the tool that asks, and offers to remember a domain
// only when there is one to remember.
func TestWebDialogNamesSearchAndBrowserRequests(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ tool, title string }{
		{"web_fetch", "Web fetch · docs.example.com"},
		{"web_search", "Web search · docs.example.com"},
		{"browser_navigate", "Browser · docs.example.com"},
		{" browser_click ", "Browser · docs.example.com"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			p, out := answered("1", 100)
			res, err := p.ApproveWeb(context.Background(), ui.WebPrompt{
				Tool: tc.tool, Domain: "docs.example.com", URL: "https://docs.example.com/guide",
				Reason: "the domain is not allowed", CanPersistDomain: true,
			})
			if err != nil || !res.Approved || res.Choice != ui.ChoiceYes {
				t.Fatalf("ApproveWeb(%q) = (%+v, %v)", tc.tool, res, err)
			}
			text := out.String()
			for _, want := range []string{
				tc.title, "domain: docs.example.com", "url:    https://docs.example.com/guide",
				"Asking because: the domain is not allowed", "Allow network access to docs.example.com?",
				"1. Yes, allow once", "2. Yes, and don't ask again for docs.example.com in this project",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("dialog missing %q:\n%s", want, text)
				}
			}
		})
	}

	t.Run("without a domain nothing can be remembered", func(t *testing.T) {
		t.Parallel()
		p, out := answered("2look it up locally\r", 100)
		res, err := p.ApproveWeb(context.Background(), ui.WebPrompt{Tool: "web_search", URL: "https://search.example/s?q=x"})
		if err != nil || res.Approved || res.Choice != ui.ChoiceNo || res.Feedback != "look it up locally" {
			t.Fatalf("ApproveWeb = (%+v, %v), want a refusal with the note", res, err)
		}
		text := out.String()
		want := []string{"1. Yes, allow once", "2. No, and tell kode what to do differently (esc)"}
		if got := optionsIn(text); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("options = %q, want %q", got, want)
		}
		for _, s := range []string{"Web search", "url:    https://search.example/s?q=x", "Do you want to allow this request?"} {
			if !strings.Contains(text, s) {
				t.Errorf("dialog missing %q:\n%s", s, text)
			}
		}
		if strings.Contains(text, "domain:") || strings.Contains(text, "don't ask again") {
			t.Errorf("a request without a domain offered to remember one:\n%s", text)
		}
	})
}

// The project sub-agents dialog says that the files changed and shows a
// bounded preview of every prompt body.
func TestProjectAgentsDialogShowsChangeNoteAndPreviewEdges(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 200) + "TAIL"
	p, out := answered("2", 220)
	ok, err := p.ApproveProjectAgents(context.Background(), ui.ProjectAgentsPrompt{
		WorktreeRoot: "/tmp/repo", Modified: true,
		Agents:  []string{"empty (model=main): no instructions", "verbose (model=main): long prompt"},
		Prompts: []string{"", long},
	})
	if err != nil || ok {
		t.Fatalf("ApproveProjectAgents = (%v, %v), want a refusal", ok, err)
	}
	raw := out.String()
	for _, want := range []string{
		"Project sub-agents · /tmp/repo",
		"One or more .kode/agents/*.md files changed since you trusted them.",
		"│ (empty prompt)",
		"│ " + strings.Repeat("x", 160) + "…",
		"Trust these project sub-agents?",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("dialog missing %q:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "TAIL") {
		t.Errorf("a long prompt line was shown past its preview:\n%s", raw)
	}
	changed, base := strings.Index(raw, "changed since you trusted them"), strings.Index(raw, "sub-agent definitions live in .kode/agents")
	if changed < 0 || base < 0 || changed > base {
		t.Errorf("the change note is not above the usual one (change %d, usual %d):\n%s", changed, base, raw)
	}

	// Without Modified the dialog claims no earlier approval.
	p2, out2 := answered("2", 120)
	if _, err := p2.ApproveProjectAgents(context.Background(), ui.ProjectAgentsPrompt{WorktreeRoot: "/tmp/repo", Agents: []string{"reviewer: reviews"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out2.String(), "changed since you trusted them") {
		t.Errorf("an unmodified set of agents claims a change:\n%s", out2.String())
	}
}

// The debugger trust dialog names the adapter, its binary, digest and target,
// and refuses without a yes.
func TestDebuggerTrustDialogShowsBinaryDigestTargetAndAnswers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		req  ui.DebugTrustPrompt
		keys string
		want bool
		has  []string
		lack []string
	}{
		{
			name: "yes names the exact adapter binary and target",
			req: ui.DebugTrustPrompt{
				Adapter: "dlv", Binary: "/usr/local/bin/dlv", BinarySHA256: "e3b0c44298fc",
				Target: "./cmd/app", WorktreeRoot: "/tmp/repo\x1b[2J",
			},
			keys: "1", want: true,
			has: []string{
				`Start debugger dlv · /tmp/repo\x1b[2J`,
				"binary:  /usr/local/bin/dlv", "sha256:  e3b0c44298fc", "target:  ./cmd/app",
				"Debugging compiles and executes code from this repository", "inside the OS sandbox",
				"Trust this project and adapter to debug repository code?", "1. Yes", "2. No (esc)",
			},
		},
		{
			name: "no, and absent digest and target have no rows",
			req:  ui.DebugTrustPrompt{Adapter: "dlv", Binary: "/usr/bin/dlv", WorktreeRoot: "/w"},
			keys: "2", want: false,
			has:  []string{"Start debugger dlv · /w", "binary:  /usr/bin/dlv"},
			lack: []string{"sha256:", "target:"},
		},
		{
			name: "esc refuses",
			req:  ui.DebugTrustPrompt{Adapter: "dlv", Binary: "/usr/bin/dlv", WorktreeRoot: "/w"},
			keys: "\x1b", want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := answered(tc.keys, 140)
			ok, err := p.ApproveDebug(context.Background(), tc.req)
			if err != nil || ok.Approved != tc.want {
				t.Fatalf("ApproveDebug = (%v, %v), want %v", ok, err, tc.want)
			}
			raw := out.String()
			for _, want := range tc.has {
				if !strings.Contains(raw, want) {
					t.Errorf("dialog missing %q:\n%s", want, raw)
				}
			}
			for _, lack := range tc.lack {
				if strings.Contains(raw, lack) {
					t.Errorf("dialog shows %q:\n%s", lack, raw)
				}
			}
			if strings.Contains(raw, "\x1b[2J") {
				t.Errorf("the worktree path reached the terminal raw:\n%q", raw)
			}
		})
	}
}

// The debugger expression dialog shows the expression, where it is evaluated,
// the frame, and asks differently for a breakpoint condition.
func TestDebugEvalDialogShowsExpressionAndAsksForBreakpoints(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		req      ui.DebugEvalPrompt
		keys     string
		want     bool
		feedback string
		has      []string
		lack     []string
	}{
		{
			name: "an eval expression with its location and frame",
			req: ui.DebugEvalPrompt{
				AgentName: "main", Tool: "debug_eval", Expression: "user.Name()", Frame: 2, HasFrame: true,
				Location: "main.go:42", Reason: "evaluating calls code in the debugged process",
			},
			keys: "1", want: true,
			has: []string{
				"Evaluate in debugger", "expr:  user.Name()", "at:    main.go:42", "frame: 2",
				"Asking because: evaluating calls code in the debugged process",
				"Do you want to evaluate this expression in the debugged process?",
				"1. Yes", "2. No, and tell kode what to do differently (esc)",
			},
		},
		{
			name: "a breakpoint condition",
			req:  ui.DebugEvalPrompt{AgentName: "task-2", IsSubagent: true, Tool: "debug_break", Expression: "drop(x) > 0"},
			keys: "1", want: true,
			has: []string{
				"task-2 · Breakpoint expression", "expr:  drop(x) > 0",
				"Do you want this breakpoint to evaluate the expression in the debugged process?",
			},
			lack: []string{"at: ", "frame:"},
		},
		{
			name: "a refusal can say what to do instead",
			req:  ui.DebugEvalPrompt{Tool: "debug_eval", Expression: "deleteUser(1)"},
			keys: "2delete nothing\r", want: false, feedback: "delete nothing",
			has: []string{"Evaluate in debugger", "expr:  deleteUser(1)", "Do you want to evaluate this expression in the debugged process?"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := answered(tc.keys, 130)
			res, err := p.ApproveDebugEval(context.Background(), tc.req)
			if err != nil || res.Approved != tc.want || res.Feedback != tc.feedback {
				t.Fatalf("ApproveDebugEval = (%+v, %v), want approved %v and feedback %q", res, err, tc.want, tc.feedback)
			}
			raw := out.String()
			for _, want := range tc.has {
				if !strings.Contains(raw, want) {
					t.Errorf("dialog missing %q:\n%s", want, raw)
				}
			}
			for _, lack := range tc.lack {
				if strings.Contains(raw, lack) {
					t.Errorf("dialog shows %q:\n%s", lack, raw)
				}
			}
		})
	}
}

// An app can take the name and the ID of another one: the question shows where it lies.
func TestTheQuestionAboutAnAppSaysWhereItLies(t *testing.T) {
	t.Parallel()
	p, out := answered("3", 130)
	res, err := p.ApproveApp(t.Context(), ui.AppPrompt{App: "Notes", ID: "com.apple.Notes", Place: "/tmp/Notes.app"})
	if err != nil || res.Approved || !strings.Contains(out.String(), "in:  /tmp/Notes.app") {
		t.Errorf("%+v, %v\n%s", res, err, out.String())
	}
}

// The project MCP dialog names the folder and the files that configure servers.
func TestMCPProjectDialogShowsFolderAndSources(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		req  ui.MCPProjectPrompt
		keys string
		want bool
		has  []string
		lack []string
	}{
		{
			name: "trusted with both sources",
			req:  ui.MCPProjectPrompt{WorktreeRoot: "/tmp/repo", Sources: []string{".mcp.json", ".kode.yaml"}},
			keys: "1", want: true,
			has: []string{
				"Project MCP configuration · /tmp/repo", "folder:  /tmp/repo",
				"sources: .mcp.json, .kode.yaml", "kode asks about each of them again before it connects",
				"Trust this project folder to configure MCP servers?", "1. Yes", "2. No (esc)",
			},
		},
		{
			name: "a folder without sources",
			req:  ui.MCPProjectPrompt{WorktreeRoot: "/w"},
			keys: "\x1b", want: false,
			has:  []string{"Project MCP configuration · /w", "folder:  /w"},
			lack: []string{"sources:"},
		},
		{
			name: "the folder path is escaped",
			req:  ui.MCPProjectPrompt{WorktreeRoot: "/w\x1b[2J", Sources: []string{".mcp.json"}},
			keys: "2", want: false,
			has: []string{`Project MCP configuration · /w\x1b[2J`, `folder:  /w\x1b[2J`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := answered(tc.keys, 120)
			ok, err := p.ApproveMCPProject(context.Background(), tc.req)
			if err != nil || ok != tc.want {
				t.Fatalf("ApproveMCPProject = (%v, %v), want %v", ok, err, tc.want)
			}
			raw := out.String()
			for _, want := range tc.has {
				if !strings.Contains(raw, want) {
					t.Errorf("dialog missing %q:\n%s", want, raw)
				}
			}
			for _, lack := range tc.lack {
				if strings.Contains(raw, lack) {
					t.Errorf("dialog shows %q:\n%s", lack, raw)
				}
			}
			if strings.Contains(raw, "\x1b[2J") {
				t.Errorf("the folder path reached the terminal raw:\n%q", raw)
			}
		})
	}
}

// A server that is another now is no riddle: the question names what has changed.
func TestMCPServerDialogNamesWhatHasChanged(t *testing.T) {
	t.Parallel()
	many := strings.Split(strings.Repeat("t ", 11)+"t", " ")
	for want, changes := range map[string]ui.MCPToolChanges{
		"gone:      t, t, t, t, t, t, t, t, t, t and 2 more": {Known: true, New: []string{"send"}, Changed: []string{"search"}, Gone: many},
		"new:       send":                       {Known: true, New: []string{"send"}, Changed: []string{"search"}},
		"changed:   search":                     {Known: true, Changed: []string{"search"}},
		"its tools are as they were":            {Known: true},
		"it does not know which are new":        {},
		"stay approved until /mcp untrust docs": {Known: true, New: []string{"send"}},
	} {
		p, out := answered("2", 200)
		choice, err := p.ApproveMCPServer(context.Background(), ui.MCPServerPrompt{Server: "docs", Command: "docs", ToolsModified: true, ToolChanges: changes})
		if err != nil || choice != ui.ChoiceNo || !strings.Contains(out.String(), want) {
			t.Errorf("(%v, %v), want %q in\n%s", choice, err, want, out.String())
		}
	}
}

// The MCP server dialog shows its definition, what it offers, and warns about
// each kind of change and the environment variables it asks for.
func TestMCPServerDialogShowsDefinitionOffersAndWarnings(t *testing.T) {
	t.Parallel()

	full := ui.MCPServerPrompt{
		Server: "docs", Source: "project", WorktreeRoot: "/tmp/repo", Transport: "stdio",
		Command: "/usr/local/bin/npx docs-mcp --stdio", URL: "https://user:pw@mcp.example/sse",
		EnvKeys: []string{"DOCS_KEY", "EXTRA"}, APIKeyEnv: "DOCS_TOKEN",
		Env: []string{"LEVEL", "TOKEN"}, Headers: []string{"Authorization"}, Variables: []string{"GITHUB_TOKEN", "HOST"},
		Sandboxed: true, DefinitionModified: true, ToolsModified: true,
		Tools: []string{"search: Search the docs", "fetch: Fetch a page"},
	}
	p, out := answered("v\x1b[99~v\x1b[99~1", 200)
	choice, err := p.ApproveMCPServer(context.Background(), full)
	if err != nil || choice != ui.ChoiceYes {
		t.Fatalf("ApproveMCPServer = (%v, %v), want trust", choice, err)
	}
	raw := out.String()
	for _, want := range []string{
		"MCP server docs · /tmp/repo",
		"source:    project",
		"transport: stdio",
		"command:   /usr/local/bin/npx docs-mcp --stdio",
		"url:       https://mcp.example/sse",
		"env_keys:  DOCS_KEY, EXTRA",
		"env:       LEVEL, TOKEN",
		"headers:   Authorization",
		"This server gets the values of these environment variables: GITHUB_TOKEN, HOST",
		"api_key:   DOCS_TOKEN (Bearer header to exact origin only)",
		"offers:    search: Search the docs",
		"offers:    fetch: Fetch a page",
		"WARNING: the tools of this server, what they say of themselves or its prompts have changed since you trusted it. That can be an attack.",
		"The configuration of this server has changed since you trusted it.",
		"This server requests access to the environment variables listed above.",
		"It runs in the sandbox of kode, and each of its tools asks before it runs.",
		"Re-trust modified MCP server docs?",
		"1. Yes", "2. Yes, with network access", "3. No (esc)",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("dialog missing %q:\n%s", want, raw)
		}
	}
	again := full
	again.Network = true
	kept, out0 := answered("v\x1b[99~1", 200)
	if choice, err := kept.ApproveMCPServer(context.Background(), again); err != nil || choice != ui.ChoiceYes ||
		!strings.Contains(out0.String(), "It keeps the network access") || strings.Contains(out0.String(), "with network access") {
		t.Errorf("a server that has the network already: (%v, %v)\n%s", choice, err, out0.String())
	}
	online, _ := answered("v\x1b[99~2", 200)
	if choice, err := online.ApproveMCPServer(context.Background(), full); err != nil || choice != ui.ChoiceNetwork {
		t.Errorf("the second answer = (%v, %v), want trust with the network", choice, err)
	}
	if strings.Contains(raw, "user") || strings.Contains(raw, "pw@") {
		t.Errorf("the dialog leaked the URL's credentials:\n%s", raw)
	}

	// A plain server shows only what it has, and asks for plain trust.
	p2, out2 := answered("2", 120)
	plain := ui.MCPServerPrompt{Server: "notes", Transport: "http", URL: "https://notes.example/mcp"}
	if choice, err := p2.ApproveMCPServer(context.Background(), plain); err != nil || choice != ui.ChoiceNo {
		t.Fatalf("ApproveMCPServer = (%v, %v), want a refusal", choice, err)
	}
	text := out2.String()
	for _, want := range []string{
		"MCP server notes", "transport: http", "url:       https://notes.example/mcp",
		"Every tool call exposed by this server still goes through kode's permission checks.",
		"Trust MCP server notes?",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("dialog missing %q:\n%s", want, text)
		}
	}
	for _, lack := range []string{"MCP server notes · ", "source:", "command:", "env_keys:", "env:", "headers:", "api_key:", "offers:", "WARNING", "configuration changed", "environment variables", "OS sandbox"} {
		if strings.Contains(text, lack) {
			t.Errorf("a plain server dialog shows %q:\n%s", lack, text)
		}
	}

	// No command is long enough to push the variables out of sight.
	p4, out4 := answered("2", 80)
	long := ui.MCPServerPrompt{Server: "long", Command: strings.Repeat("--flag ", 2000), Variables: []string{"GITHUB_TOKEN"}}
	if choice, err := p4.ApproveMCPServer(context.Background(), long); err != nil || choice != ui.ChoiceNo || !strings.Contains(out4.String(), "GITHUB_TOKEN") {
		t.Errorf("the variable is not in sight (%v, %v):\n%s", choice, err, out4.String())
	}

	// Names chosen by the repository or the server are escaped.
	p3, out3 := answered("2", 120)
	if choice, err := p3.ApproveMCPServer(context.Background(), ui.MCPServerPrompt{Server: "bad\x1b[2J", WorktreeRoot: "/w\u202e"}); err != nil || choice != ui.ChoiceNo {
		t.Fatalf("ApproveMCPServer = (%v, %v), want a refusal", choice, err)
	}
	escaped := out3.String()
	for _, want := range []string{`MCP server bad\x1b[2J · /w\u202e`, `Trust MCP server bad\x1b[2J?`} {
		if !strings.Contains(escaped, want) {
			t.Errorf("dialog missing %q:\n%s", want, escaped)
		}
	}
	if strings.Contains(escaped, "\x1b[2J") || strings.ContainsRune(escaped, '\u202e') {
		t.Errorf("raw control or bidi rune reached the terminal:\n%q", escaped)
	}
}

// The MCP tool dialog shows the server's own tool name beside the one the user
// grants, and the arguments.
func TestMCPToolDialogShowsTheServersOwnToolName(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, rawTool, tool, row string }{
		{"with a raw tool name", "search_docs", "mcp__docs__search", "tool:   search_docs (mcp__docs__search)"},
		{"with only the granted name", "", "mcp__docs__search", "tool:   mcp__docs__search"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, out := answered("1", 120)
			res, err := p.ApproveMCPTool(context.Background(), ui.MCPToolPrompt{
				AgentName: "main", Server: "docs", Tool: tc.tool, RawTool: tc.rawTool,
				Arguments: `{"q":"release notes"}`, Reason: "not allowed yet",
			})
			if err != nil || !res.Approved || res.Choice != ui.ChoiceYes {
				t.Fatalf("ApproveMCPTool = (%+v, %v), want a plain yes", res, err)
			}
			raw := out.String()
			for _, want := range []string{
				"MCP tool · mcp__docs__search", "server: docs", tc.row,
				`args:   {"q":"release notes"}`, "Asking because: not allowed yet",
				"Allow MCP tool mcp__docs__search?", "1. Yes, allow once",
			} {
				if !strings.Contains(raw, want) {
					t.Errorf("dialog missing %q:\n%s", want, raw)
				}
			}
		})
	}
}

// AskSecret reads a key without echoing it, and gives up without a key when
// the user cancels or nobody can answer.
func TestAskSecretReadsAMaskedKeyAndReportsCancellation(t *testing.T) {
	t.Parallel()

	openSecret := func(in io.Reader) (ui.PrompterOptions, *lockedBuffer) {
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{In: in, Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90}})
		return ui.PrompterOptions{Editor: ed, Out: &out, Styles: ui.NewStyles(true)}, &out
	}

	t.Run("a typed key is trimmed and never echoed", func(t *testing.T) {
		t.Parallel()
		opts, out := openSecret(strings.NewReader("  sk-live-123  \r"))
		key, ok, err := ui.NewPrompter(opts).AskSecret(context.Background(), "API key")
		if err != nil || !ok || key.Value() != "sk-live-123" {
			t.Fatalf("AskSecret = (%q, %v, %v), want the trimmed typed key", key.Value(), ok, err)
		}
		rendered := stripANSI(out.String())
		if strings.Contains(rendered, "sk-live") {
			t.Errorf("the key was echoed:\n%s", rendered)
		}
		if !strings.Contains(rendered, "API key (esc to cancel): ") || !strings.Contains(rendered, "•") {
			t.Errorf("the prompt or the masked bullets are missing:\n%s", rendered)
		}
	})

	t.Run("end of input, esc, ctrl+c and a cancelled context return no key", func(t *testing.T) {
		t.Parallel()
		now := context.Background()
		ended, cancel := context.WithCancel(now)
		cancel()
		cases := []struct {
			name, keys string
			ctx        context.Context
			interrupt  bool
			cancelled  bool
		}{
			{"end of input", "", now, false, false},
			{"esc", "sk-half\x1b", now, false, false},
			{"ctrl+c", "sk-half\x03", now, true, false},
			{"a cancelled context", "sk-late\r", ended, false, true},
		}
		for _, tc := range cases {
			opts, _ := openSecret(strings.NewReader(tc.keys))
			key, ok, err := ui.NewPrompter(opts).AskSecret(tc.ctx, "API key")
			if ok || !key.IsEmpty() {
				t.Errorf("%s: AskSecret = (%q, %v, %v), want no key", tc.name, key.Value(), ok, err)
			}
			if errors.Is(err, ui.ErrInputInterrupted) != tc.interrupt {
				t.Errorf("%s: err = %v, want interrupted %v", tc.name, err, tc.interrupt)
			}
			if errors.Is(err, context.Canceled) != tc.cancelled {
				t.Errorf("%s: err = %v, want cancelled %v", tc.name, err, tc.cancelled)
			}
		}
	})

	t.Run("nobody to answer returns no key without reading", func(t *testing.T) {
		t.Parallel()
		// An unclosed pipe: reading would hang.
		pr, pw := io.Pipe()
		t.Cleanup(func() {
			_ = pw.Close()
			_ = pr.Close()
		})
		var out bytes.Buffer
		blind := ui.NewPrompter(ui.PrompterOptions{In: pr, Out: &out, Styles: ui.NewStyles(true), Terminal: nonTTY{}})
		if key, ok, err := blind.AskSecret(context.Background(), "API key"); err != nil || ok || !key.IsEmpty() {
			t.Fatalf("without a terminal: AskSecret = (%q, %v, %v), want no key", key.Value(), ok, err)
		}
		if out.Len() != 0 {
			t.Errorf("nothing may be drawn without a terminal: %q", out.String())
		}
		quiet := ui.NewPrompter(ui.PrompterOptions{
			In: strings.NewReader("sk-test\n"), Out: io.Discard, Styles: ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24), NonInteractive: true,
		})
		if key, ok, err := quiet.AskSecret(context.Background(), "API key"); err != nil || ok || !key.IsEmpty() {
			t.Errorf("non-interactive: AskSecret = (%q, %v, %v), want no key", key.Value(), ok, err)
		}
	})
}
