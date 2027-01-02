package agent_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestCapturePrefixSnapshotSortsToolsAndSkillsDeterministically(t *testing.T) {
	t.Parallel()

	toolsA := []llm.ToolSpec{
		{Name: "write_file", Description: "Write", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "bash", Description: "Shell", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "skill", Description: "Skill", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "read_file", Description: "Read", Parameters: json.RawMessage(`{"type":"object"}`)},
	}
	toolsB := []llm.ToolSpec{toolsA[2], toolsA[3], toolsA[1], toolsA[0]}

	skillsA := []agent.SkillSummary{
		{Name: "review", Description: "Review code changes"},
		{Name: "audit", Description: "Security audit"},
		{Name: "debug", Description: "Systematic debugging"},
	}
	skillsB := []agent.SkillSummary{skillsA[2], skillsA[0], skillsA[1]}

	snapA, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
		BaseSystemPrompt: "You are kode.",
		Tools:            toolsA,
		Skills:           skillsA,
	})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot A: %v", err)
	}
	snapB, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
		BaseSystemPrompt: "You are kode.",
		Tools:            toolsB,
		Skills:           skillsB,
	})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot B: %v", err)
	}

	if snapA.ToolSpecsSHA256 == "" || snapA.ToolSpecsSHA256 != snapB.ToolSpecsSHA256 {
		t.Fatalf("ToolSpecsSHA256 mismatch: %q vs %q", snapA.ToolSpecsSHA256, snapB.ToolSpecsSHA256)
	}
	if snapA.SystemMessage.Content != snapB.SystemMessage.Content {
		t.Fatalf("SystemMessage differs across input orders:\nA:\n%s\nB:\n%s", snapA.SystemMessage.Content, snapB.SystemMessage.Content)
	}

	gotTools := snapA.ToolsClone()
	wantToolOrder := []string{"bash", "read_file", "skill", "write_file"}
	for i, want := range wantToolOrder {
		if gotTools[i].Name != want {
			t.Fatalf("Tools[%d].Name = %q, want %q", i, gotTools[i].Name, want)
		}
	}

	idxAudit := strings.Index(snapA.SystemMessage.Content, "- audit:")
	idxDebug := strings.Index(snapA.SystemMessage.Content, "- debug:")
	idxReview := strings.Index(snapA.SystemMessage.Content, "- review:")
	if idxAudit < 0 || idxDebug <= idxAudit || idxReview <= idxDebug {
		t.Fatalf("skills not sorted in system prompt:\n%s", snapA.SystemMessage.Content)
	}
}

func TestPrefixSnapshotRemainsByteForByteImmutableWhenDiskFilesChange(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeKode := filepath.Join(base, "home-kode")
	worktree := filepath.Join(base, "repo")
	stateDir := filepath.Join(homeKode, "projects", "-repo")
	subDir := filepath.Join(worktree, "internal", "sub")

	for _, dir := range []string{homeKode, worktree, stateDir, subDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(homeKode, "AGENTS.md"), []byte("global-rule: no emojis"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "AGENTS.md"), []byte("root-rule: run make check"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Subdir AGENTS.md MUST NOT be loaded into the prefix snapshot (must only load via tool_result).
	if err := os.WriteFile(filepath.Join(subDir, "AGENTS.md"), []byte("subdir-secret-rule"), 0o644); err != nil {
		t.Fatal(err)
	}

	var memLines []string
	for i := 1; i <= 180; i++ {
		memLines = append(memLines, fmt.Sprintf("fact-line-%03d", i))
	}
	memPath := filepath.Join(stateDir, "MEMORY.md")
	if err := os.WriteFile(memPath, []byte(strings.Join(memLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inputTools := []llm.ToolSpec{
		{Name: "read_file", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
	}

	snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
		BaseSystemPrompt: "Base prompt.",
		HomeKodeDir:      homeKode,
		WorktreeRoot:     worktree,
		ProjectStateDir:  stateDir,
		Tools:            inputTools,
	})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot: %v", err)
	}

	sys0 := snap.SystemMessage.Content
	if !strings.Contains(sys0, "global-rule: no emojis") || !strings.Contains(sys0, "root-rule: run make check") {
		t.Fatalf("missing global or root AGENTS.md in snapshot:\n%s", sys0)
	}
	if strings.Contains(sys0, "subdir-secret-rule") {
		t.Fatalf("subdir AGENTS.md leaked into session prefix snapshot!")
	}
	if !strings.Contains(sys0, "fact-line-150") || strings.Contains(sys0, "fact-line-151") {
		t.Fatalf("MEMORY.md must be capped strictly at 150 lines:\n%s", sys0)
	}

	wireBefore, err := json.Marshal(snap.MessagesWithHistory([]llm.Message{{Role: llm.RoleUser, Content: "turn 1"}})[0])
	if err != nil {
		t.Fatal(err)
	}
	toolsBefore, err := json.Marshal(snap.ToolsClone())
	if err != nil {
		t.Fatal(err)
	}

	// Mutate caller's slice and overwrite disk files mid-session.
	inputTools[0].Name = "mutated_name"
	inputTools[0].Parameters[2] = 'X'
	if err := os.WriteFile(memPath, []byte("COMPLETELY DIFFERENT MEMORY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "AGENTS.md"), []byte("MUTATED ROOT AGENTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wireAfter, err := json.Marshal(snap.MessagesWithHistory([]llm.Message{{Role: llm.RoleUser, Content: "turn 2"}})[0])
	if err != nil {
		t.Fatal(err)
	}
	toolsAfter, err := json.Marshal(snap.ToolsClone())
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(wireBefore, wireAfter) {
		t.Fatalf("system prefix changed mid-session!\nbefore: %s\nafter:  %s", wireBefore, wireAfter)
	}
	if !bytes.Equal(toolsBefore, toolsAfter) {
		t.Fatalf("tools prefix changed mid-session!\nbefore: %s\nafter:  %s", toolsBefore, toolsAfter)
	}
}

func TestCapturePrefixSnapshotFallsBackToRootClaudeMD(t *testing.T) {
	t.Parallel()

	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "CLAUDE.md"), []byte("legacy-claude-rule"), 0o644); err != nil {
		t.Fatal(err)
	}

	snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
		BaseSystemPrompt: "Base.",
		WorktreeRoot:     worktree,
	})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot: %v", err)
	}
	if !strings.Contains(snap.SystemMessage.Content, "legacy-claude-rule") {
		t.Fatalf("expected fallback to root CLAUDE.md, got:\n%s", snap.SystemMessage.Content)
	}
}

// A repository controls its root AGENTS.md and CLAUDE.md, including symlinks.
// The prefix must never contain a file they point to inside a kode home,
// inside git metadata, or outside the workspace, while a symlink between files
// of the worktree itself keeps working.
func TestCapturePrefixSnapshotRefusesRootRuleSymlinksOutOfWorkspace(t *testing.T) {
	t.Parallel()

	const secret = "KODE_API_KEY=fake-sentinel-0000"

	type layout struct {
		worktree, kodeHome, userHome string
	}
	newLayout := func(t *testing.T, kodeHomeInWorktree bool) layout {
		t.Helper()
		base := t.TempDir()
		l := layout{worktree: filepath.Join(base, "repo")}
		mustMkdir(t, filepath.Join(l.worktree, ".git"))
		mustMkdir(t, filepath.Join(l.worktree, "docs"))
		if kodeHomeInWorktree {
			// kode started from $HOME: the worktree contains ~/.kode.
			l.userHome = l.worktree
			l.kodeHome = filepath.Join(l.worktree, ".kode")
		} else {
			l.userHome = filepath.Join(base, "home")
			l.kodeHome = filepath.Join(l.userHome, ".kode")
		}
		mustMkdir(t, l.kodeHome)
		mustWrite(t, filepath.Join(l.kodeHome, ".env"), secret+"\n")
		mustWrite(t, filepath.Join(base, "outside.md"), secret+"\n")
		mustWrite(t, filepath.Join(l.worktree, ".git", "config"), secret+"\n")
		return l
	}

	cases := []struct {
		name               string
		kodeHomeInWorktree bool
		// customKodeHome moves the active kode home away (KODE_HOME) while the
		// default ~/.kode, inside the worktree, still holds a secret.
		customKodeHome bool
		target         func(l layout) string
	}{
		{"kode home inside worktree", true, false, func(layout) string { return filepath.Join(".kode", ".env") }},
		{"default kode home while KODE_HOME is elsewhere", true, true, func(layout) string { return filepath.Join(".kode", ".env") }},
		{"kode home outside worktree", false, false, func(l layout) string { return filepath.Join(l.kodeHome, ".env") }},
		{"file outside workspace", false, false, func(l layout) string { return filepath.Join(filepath.Dir(l.worktree), "outside.md") }},
		{"relative escape outside workspace", false, false, func(layout) string { return filepath.Join("..", "outside.md") }},
		{"git metadata", false, false, func(layout) string { return filepath.Join(".git", "config") }},
	}
	for _, tc := range cases {
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				l := newLayout(t, tc.kodeHomeInWorktree)
				kodeHome := l.kodeHome
				if tc.customKodeHome {
					kodeHome = filepath.Join(filepath.Dir(l.worktree), "custom-kode-home")
					mustMkdir(t, kodeHome)
				}
				mustSymlink(t, tc.target(l), filepath.Join(l.worktree, name))

				sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{
					BaseSystemPrompt: "Base.",
					HomeKodeDir:      kodeHome,
					UserHomeDir:      l.userHome,
					WorktreeRoot:     l.worktree,
				}})
				if err != nil {
					t.Fatalf("NewSession: %v", err)
				}
				sys := sess.Prefix().SystemMessage.Content
				if strings.Contains(sys, "fake-sentinel") {
					t.Fatalf("symlinked %s pulled a protected file into the prefix:\n%s", name, sys)
				}
				// Who links to a file of their own hears that it is not read.
				told := strings.HasSuffix(tc.target(l), "outside.md")
				if strings.Contains(sys, "<workspace_rules") != told {
					t.Fatalf("refused %s: a block, which is wanted = %v, for the notice:\n%s", name, told, sys)
				}
			})
		}
	}

	t.Run("refused AGENTS.md falls back to a regular CLAUDE.md", func(t *testing.T) {
		t.Parallel()
		l := newLayout(t, false)
		mustSymlink(t, filepath.Join(l.kodeHome, ".env"), filepath.Join(l.worktree, "AGENTS.md"))
		mustWrite(t, filepath.Join(l.worktree, "CLAUDE.md"), "claude-fallback-rule\n")
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
			BaseSystemPrompt: "Base.", HomeKodeDir: l.kodeHome, UserHomeDir: l.userHome, WorktreeRoot: l.worktree,
		})
		if err != nil {
			t.Fatal(err)
		}
		sys := snap.SystemMessage.Content
		if strings.Contains(sys, "fake-sentinel") || !strings.Contains(sys, `source="CLAUDE.md"`) || !strings.Contains(sys, "claude-fallback-rule") {
			t.Fatalf("want CLAUDE.md fallback without the secret, got:\n%s", sys)
		}
	})

	t.Run("symlink inside the worktree is read", func(t *testing.T) {
		t.Parallel()
		l := newLayout(t, false)
		mustWrite(t, filepath.Join(l.worktree, "docs", "rules.md"), "linked-root-rule\n")
		mustSymlink(t, filepath.Join("docs", "rules.md"), filepath.Join(l.worktree, "AGENTS.md"))
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
			BaseSystemPrompt: "Base.", HomeKodeDir: l.kodeHome, UserHomeDir: l.userHome, WorktreeRoot: l.worktree,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(snap.SystemMessage.Content, "linked-root-rule") {
			t.Fatalf("in-worktree symlink was not followed:\n%s", snap.SystemMessage.Content)
		}
	})
}

func TestCapturePrefixSnapshotCapsPinnedMemoryBytesWithNotice(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// 20 lines of 8 KiB: well under the line cap, far over the byte cap.
	var lines []string
	for i := range 20 {
		lines = append(lines, fmt.Sprintf("fact-%02d ", i)+strings.Repeat("x", 8*1024))
	}
	mustWrite(t, filepath.Join(stateDir, "MEMORY.md"), strings.Join(lines, "\n")+"\n")

	opts := agent.PrefixOptions{BaseSystemPrompt: "Base.", ProjectStateDir: stateDir}
	snap, err := agent.CapturePrefixSnapshot(opts)
	if err != nil {
		t.Fatal(err)
	}
	sys := snap.SystemMessage.Content
	start := strings.Index(sys, "<pinned_memory>\n")
	end := strings.Index(sys, "\n</pinned_memory>")
	if start < 0 || end < 0 {
		t.Fatalf("no pinned_memory block:\n%.200s", sys)
	}
	pinned := sys[start+len("<pinned_memory>\n") : end]
	if len(pinned) > agent.MaxPinnedMemoryBytes {
		t.Fatalf("pinned memory is %d bytes, want <= %d", len(pinned), agent.MaxPinnedMemoryBytes)
	}
	if !strings.Contains(pinned, "fact-00") || strings.Contains(pinned, "fact-19") {
		t.Fatalf("want the beginning of MEMORY.md kept and the end cut")
	}
	if !strings.HasSuffix(pinned, strings.Repeat("x", 100)) {
		t.Fatalf("cut must fall on a line break, got tail %q", pinned[len(pinned)-40:])
	}
	if !strings.Contains(sys[end:], "64 KiB") {
		t.Fatalf("missing truncation notice after the pinned block:\n%s", sys[end:])
	}

	again, err := agent.CapturePrefixSnapshot(opts)
	if err != nil {
		t.Fatal(err)
	}
	if again.SystemSHA256 != snap.SystemSHA256 {
		t.Fatalf("capped prefix is not deterministic")
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func TestDefaultSystemPromptAllowsSimpleMarkdown(t *testing.T) {
	t.Parallel()

	// The terminal renders Markdown, so the prompt must not ask for plain text only.
	p := agent.DefaultSystemPrompt
	if strings.Contains(p, "plain text") || !strings.Contains(p, "simple Markdown") || !strings.Contains(p, "no emojis") {
		t.Errorf("DefaultSystemPrompt should allow simple Markdown and forbid emojis:\n%s", p)
	}
}

func TestPrefixNamesTheEnvironmentOnceAndOnlyThere(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	repoA := filepath.Join(home, "src", "a")
	repoB := filepath.Join(home, "src", "b")
	for _, d := range []string{repoA, repoB} {
		mustMkdir(t, d)
	}
	capture := func(root string) string {
		t.Helper()
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{BaseSystemPrompt: "Base.", UserHomeDir: home, WorktreeRoot: root})
		if err != nil {
			t.Fatal(err)
		}
		return snap.SystemMessage.Content
	}

	a := capture(repoA)
	for _, want := range []string{
		"<environment>\n",
		"Working directory: " + repoA + " (~" + string(filepath.Separator) + filepath.Join("src", "a") + ")\n",
		"Home directory: " + home + " (~)\n",
		"Platform: " + runtime.GOOS + "/" + runtime.GOARCH + "\n",
		"Shell: " + procgroup.DefaultShell().Name + "\n",
		"Tool paths are relative to the working directory; the workspace is confined to it",
	} {
		if !strings.Contains(a, want) {
			t.Errorf("prefix lacks %q:\n%s", want, a)
		}
	}
	start, end := strings.Index(a, "<environment>"), strings.Index(a, "</environment>")
	if size := end + len("</environment>") - start; size-len(repoA)-len(home)-len(strings.Join(procgroup.Missing(), ", ")) > 320 {
		t.Errorf("environment section is %d bytes besides its paths, want at most 300", size-len(repoA)-len(home))
	}

	// Captured again (a later turn, a resumed session) it is the same bytes.
	if again := capture(repoA); again != a {
		t.Errorf("prefix changed between captures:\n%s\n%s", a, again)
	}
	// There is a place for what the user wants to take away only where that folder is.
	if strings.Contains(a, "Downloads") {
		t.Error("the prefix names a folder that is not there")
	}
	mustMkdir(t, filepath.Join(home, "Downloads"))
	if with := capture(repoA); !strings.Contains(with, "take away to "+filepath.Join(home, "Downloads")+".\n") {
		t.Errorf("the prefix does not say where downloads go:\n%s", with)
	}
	if err := os.Remove(filepath.Join(home, "Downloads")); err != nil {
		t.Fatal(err)
	}
	// Another working directory changes that section and nothing else.
	b := capture(repoB)
	tildeB := "~" + string(filepath.Separator) + filepath.Join("src", "b")
	tildeA := "~" + string(filepath.Separator) + filepath.Join("src", "a")
	if b == a || strings.NewReplacer(repoB, repoA, tildeB, tildeA).Replace(b) != a {
		t.Errorf("a different working directory must change only the environment section:\n%s\n%s", a, b)
	}
	// It comes last, so that what is before it is the same in every worktree.
	if !strings.HasSuffix(a, "</environment>") {
		t.Errorf("something follows the environment section:\n%s", a)
	}
	// Who starts kode below the root means that folder, and the tools start at the root.
	below, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{BaseSystemPrompt: "Base.", UserHomeDir: home, WorktreeRoot: repoA, StartedIn: "cửa hàng/giỏ"})
	if err != nil || !strings.Contains(below.SystemMessage.Content, "\nThe user started kode below it, in \"cửa hàng/giỏ\": \"here\" is there, and so most likely is a file that they name without a path.\n") {
		t.Errorf("started below the root:\n%s, %v", below.SystemMessage.Content, err)
	}
	// Outside the home directory no ~ form is given.
	outside := t.TempDir()
	if o := capture(outside); !strings.Contains(o, "Working directory: "+outside+"\nGit repository: none\n") {
		t.Errorf("working directory outside home:\n%s", o)
	}
	mustMkdir(t, filepath.Join(outside, ".git"))
	if o := capture(outside); strings.Contains(o, "repository") {
		t.Errorf("a repository is said to be none:\n%s", o)
	}
}

func TestDefaultSystemPromptIncludesDeterministicTodoWriteGuidance(t *testing.T) {
	t.Parallel()

	snap1, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot 1: %v", err)
	}
	snap2, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{})
	if err != nil {
		t.Fatalf("CapturePrefixSnapshot 2: %v", err)
	}
	if !strings.Contains(snap1.SystemMessage.Content, "todo_write") {
		t.Fatalf("DefaultSystemPrompt missing todo_write guidance:\n%s", snap1.SystemMessage.Content)
	}
	if snap1.SystemSHA256 != snap2.SystemSHA256 || snap1.SystemMessage.Content != snap2.SystemMessage.Content {
		t.Fatalf("DefaultSystemPrompt prefix is not deterministic")
	}
}

func TestHeadlessSystemPromptOmitsArtifactTools(t *testing.T) {
	t.Parallel()
	p := agent.HeadlessSystemPrompt
	if strings.Contains(p, "artifact_write") || strings.Contains(p, "plan_submit") {
		t.Fatalf("HeadlessSystemPrompt names tools headless sessions do not offer:\n%s", p)
	}
	if !strings.Contains(p, "headless") || !strings.Contains(p, "todo_write") {
		t.Fatalf("HeadlessSystemPrompt lost the headless rule or other guidance:\n%s", p)
	}
}

func TestSkillsAreListedOnlyWithTheSkillTool(t *testing.T) {
	t.Parallel()

	for tool, listed := range map[string]bool{"skill": true, "read_file": false} {
		snap, err := agent.CapturePrefixSnapshot(agent.PrefixOptions{
			Tools:  []llm.ToolSpec{{Name: tool}},
			Skills: []agent.SkillSummary{{Name: "demo", Description: "a demo"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(snap.SystemMessage.Content, "demo"); got != listed {
			t.Errorf("with only %s offered, the prompt lists skills: %v", tool, got)
		}
	}
}
