package tools_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func newCheckpointTestRegistry(t *testing.T, cpOpts tools.CheckpointOptions) (*testSuiteEnv, *tools.Registry, *tools.CheckpointStore) {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	if cpOpts.Dir == "" {
		cpOpts.Dir = filepath.Join(env.ws.ProjectStateDir, "checkpoints")
	}
	cp := tools.NewCheckpointStore(cpOpts)
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Checkpoints:   cp,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return env, reg, cp
}

func execToolOK(t *testing.T, reg *tools.Registry, name string, args any) tools.CallOutput {
	t.Helper()
	out, err := reg.Execute(context.Background(), name, mustJSON(t, args))
	if err != nil {
		t.Fatalf("%s error: %v", name, err)
	}
	if out.IsError {
		t.Fatalf("%s returned IsError: %s", name, out.Content)
	}
	return out
}

func TestCheckpointMultiTurnEditAndCreatedFileRewind(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})

	origPath := filepath.Join(env.ws.WorktreeRoot, "pkg", "calc.go")
	if err := os.MkdirAll(filepath.Dir(origPath), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("package pkg\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n")
	if err := os.WriteFile(origPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	const sessID = "01950000-0000-7000-8000-000000000001"

	// Turn 1: edit pkg/calc.go twice in the same turn, and create notes/turn1.txt.
	reg.BeginTurn(sessID, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "pkg/calc.go"})
	execToolOK(t, reg, "edit_file", map[string]any{
		"path":     "pkg/calc.go",
		"old_text": "return a + b",
		"new_text": "return a + b + 1",
	})
	execToolOK(t, reg, "edit_file", map[string]any{
		"path":     "pkg/calc.go",
		"old_text": "return a + b + 1",
		"new_text": "return a + b + 2",
	})
	execToolOK(t, reg, "write_file", map[string]any{
		"path":    "notes/turn1.txt",
		"content": "created in turn 1\n",
	})
	reg.EndTurn()

	// Turn 2: edit pkg/calc.go again, edit notes/turn1.txt, and create notes/turn2.txt.
	reg.BeginTurn(sessID, 2)
	execToolOK(t, reg, "edit_file", map[string]any{
		"path":     "pkg/calc.go",
		"old_text": "return a + b + 2",
		"new_text": "return a + b + 3",
	})
	execToolOK(t, reg, "edit_file", map[string]any{
		"path":     "notes/turn1.txt",
		"old_text": "created in turn 1",
		"new_text": "modified in turn 2",
	})
	execToolOK(t, reg, "write_file", map[string]any{
		"path":    "notes/turn2.txt",
		"content": "created in turn 2\nline two\n",
	})
	reg.EndTurn()

	if got := cp.TurnFileCount(sessID, 1); got != 2 {
		t.Fatalf("turn 1 changed file count = %d, want 2", got)
	}
	if got := cp.TurnFileCount(sessID, 2); got != 3 {
		t.Fatalf("turn 2 changed file count = %d, want 3", got)
	}

	// Rewind code-only back to before Turn 2: calc.go returns to +2, turn1.txt returns to "created in turn 1\n", turn2.txt is deleted.
	plan2, err := reg.PlanRestore(sessID, 2)
	if err != nil {
		t.Fatalf("PlanRestore turn 2: %v", err)
	}
	if plan2.RestorableCount() != 3 || plan2.UnrestorableCount() != 0 {
		t.Fatalf("plan2 restorable=%d unrestorable=%d, want 3 and 0: %+v", plan2.RestorableCount(), plan2.UnrestorableCount(), plan2.Files)
	}
	out2, err := reg.ExecuteRestore(context.Background(), plan2, false)
	if err != nil {
		t.Fatalf("ExecuteRestore turn 2: %v", err)
	}
	if len(out2.Restored) != 2 || len(out2.Deleted) != 1 {
		t.Fatalf("out2 = %+v, want 2 restored and 1 deleted", out2)
	}
	if _, err := os.Lstat(filepath.Join(env.ws.WorktreeRoot, "notes", "turn2.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected notes/turn2.txt to be deleted, stat err = %v", err)
	}
	gotTurn1Note, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "notes", "turn1.txt"))
	if err != nil || string(gotTurn1Note) != "created in turn 1\n" {
		t.Fatalf("notes/turn1.txt after turn 2 rewind = %q, err %v", string(gotTurn1Note), err)
	}

	// Now rewind back to before Turn 1: calc.go must restore exact original bytes AND 0755 mode; notes/turn1.txt must be deleted.
	plan1, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore turn 1: %v", err)
	}
	if plan1.RestorableCount() != 2 || plan1.UnrestorableCount() != 0 {
		t.Fatalf("plan1 restorable=%d unrestorable=%d, want 2 and 0: %+v", plan1.RestorableCount(), plan1.UnrestorableCount(), plan1.Files)
	}
	out1, err := reg.ExecuteRestore(context.Background(), plan1, true)
	if err != nil {
		t.Fatalf("ExecuteRestore turn 1: %v", err)
	}
	if len(out1.Restored) != 1 || len(out1.Deleted) != 1 {
		t.Fatalf("out1 = %+v, want 1 restored and 1 deleted", out1)
	}
	gotCalc, err := os.ReadFile(origPath)
	if err != nil || string(gotCalc) != string(origBytes) {
		t.Fatalf("pkg/calc.go = %q, want exact %q (err=%v)", string(gotCalc), string(origBytes), err)
	}
	info, err := os.Lstat(origPath)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("pkg/calc.go mode = %04o (err=%v), want 0755", info.Mode().Perm(), err)
	}
	if _, err := os.Lstat(filepath.Join(env.ws.WorktreeRoot, "notes", "turn1.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected notes/turn1.txt to be deleted, stat err = %v", err)
	}
}

func TestCheckpointRewindRefusesSymlinkTargetAndParentOutsideWorkspace(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})

	outsideDir := t.TempDir()
	outsideVictim := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(outsideVictim, []byte("DO NOT TOUCH OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSubVictim := filepath.Join(outsideDir, "nested.txt")
	if err := os.WriteFile(outsideSubVictim, []byte("DO NOT TOUCH PARENT ESCAPE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideRaceVictim := filepath.Join(outsideDir, "race.txt")
	if err := os.WriteFile(outsideRaceVictim, []byte("DO NOT TOUCH RACE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kodeEnvPath := filepath.Join(env.ws.HomeDir, ".env")
	origKodeEnv, err := os.ReadFile(kodeEnvPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"direct.txt", "kode_env_link.txt", "sub/nested.txt", "race.txt"} {
		abs := filepath.Join(env.ws.WorktreeRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte("original "+rel+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const sessID = "01950000-0000-7000-8000-000000000002"
	reg.BeginTurn(sessID, 1)
	for _, rel := range []string{"direct.txt", "kode_env_link.txt", "sub/nested.txt", "race.txt"} {
		execToolOK(t, reg, "read_file", map[string]any{"path": rel})
		execToolOK(t, reg, "write_file", map[string]any{"path": rel, "content": "turn1 " + rel + "\n"})
	}
	reg.EndTurn()

	// Attack 1: target path replaced by symlink to /outside/victim.txt.
	directAbs := filepath.Join(env.ws.WorktreeRoot, "direct.txt")
	_ = os.Remove(directAbs)
	if err := os.Symlink(outsideVictim, directAbs); err != nil {
		t.Fatal(err)
	}

	// Attack 2: target path replaced by symlink to ~/.kode/.env.
	kodeLinkAbs := filepath.Join(env.ws.WorktreeRoot, "kode_env_link.txt")
	_ = os.Remove(kodeLinkAbs)
	if err := os.Symlink(kodeEnvPath, kodeLinkAbs); err != nil {
		t.Fatal(err)
	}

	// Attack 3: parent directory "sub" replaced by symlink to outsideDir!
	subAbs := filepath.Join(env.ws.WorktreeRoot, "sub")
	_ = os.RemoveAll(subAbs)
	if err := os.Symlink(outsideDir, subAbs); err != nil {
		t.Fatal(err)
	}

	plan, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	// Only race.txt is still legitimate at PlanRestore time; the 3 symlinked paths must be flagged !Restorable.
	if plan.RestorableCount() != 1 || plan.UnrestorableCount() != 3 {
		t.Fatalf("plan restorable=%d unrestorable=%d, want 1 and 3: %+v", plan.RestorableCount(), plan.UnrestorableCount(), plan.Files)
	}

	// Attack 4 (TOCTOU): swap race.txt into a symlink AFTER PlanRestore and BEFORE ExecuteRestore!
	raceAbs := filepath.Join(env.ws.WorktreeRoot, "race.txt")
	_ = os.Remove(raceAbs)
	if err := os.Symlink(outsideRaceVictim, raceAbs); err != nil {
		t.Fatal(err)
	}

	out, err := reg.ExecuteRestore(context.Background(), plan, false)
	if err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if len(out.Restored) != 0 || len(out.Deleted) != 0 || len(out.Skipped) != 4 {
		t.Fatalf("expected all 4 symlinked targets refused and skipped, got %+v", out)
	}

	// Verify zero outside files were touched.
	if got, _ := os.ReadFile(outsideVictim); string(got) != "DO NOT TOUCH OUTSIDE\n" {
		t.Fatalf("outside victim modified: %q", string(got))
	}
	if got, _ := os.ReadFile(outsideSubVictim); string(got) != "DO NOT TOUCH PARENT ESCAPE\n" {
		t.Fatalf("outside parent-symlink victim modified: %q", string(got))
	}
	if got, _ := os.ReadFile(outsideRaceVictim); string(got) != "DO NOT TOUCH RACE\n" {
		t.Fatalf("outside TOCTOU race victim modified: %q", string(got))
	}
	if got, _ := os.ReadFile(kodeEnvPath); string(got) != string(origKodeEnv) {
		t.Fatalf("~/.kode/.env modified: %q", string(got))
	}
}

func TestCheckpointSecretFilesStay0600AndNeverReachModel(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})

	secretPath := filepath.Join(env.ws.WorktreeRoot, ".env")
	const secretPre = "APP_SECRET=top-secret-preimage-token-999\n"
	if err := os.WriteFile(secretPath, []byte(secretPre), 0o600); err != nil {
		t.Fatal(err)
	}

	const sessID = "01950000-0000-7000-8000-000000000003"
	reg.BeginTurn(sessID, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": ".env"})
	writeOut := execToolOK(t, reg, "write_file", map[string]any{
		"path":    ".env",
		"content": "APP_SECRET=rotated\n",
	})
	reg.EndTurn()

	// Tool output and tool specs must never expose checkpoint paths or pre-image secret bytes.
	if strings.Contains(writeOut.Content, "checkpoints") || strings.Contains(writeOut.Content, "top-secret-preimage-token-999") {
		t.Fatalf("write_file output leaked checkpoint path or pre-image secret: %q", writeOut.Content)
	}
	for _, spec := range reg.Specs() {
		if strings.Contains(spec.Name, "checkpoint") || strings.Contains(spec.Description, "checkpoints") {
			t.Fatalf("tool spec %s leaked checkpoint internals: %s", spec.Name, spec.Description)
		}
	}

	// Walk ~/.kode/projects/<id>/checkpoints: every dir must be 0700 and every file must be 0600.
	fileCount := 0
	walkErr := filepath.WalkDir(cp.Dir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if perm := info.Mode().Perm(); perm != 0o700 {
				t.Errorf("checkpoint dir %s has mode %04o, want 0700", p, perm)
			}
			return nil
		}
		fileCount++
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("checkpoint file %s has mode %04o, want 0600", p, perm)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk checkpoints dir: %v", walkErr)
	}
	if fileCount < 2 {
		t.Fatalf("expected manifest + blob files in checkpoints dir, found %d files", fileCount)
	}

	// Model tools (read_file, grep, glob) must refuse reading checkpoints directly and via workspace symlink.
	inWorkspaceLink := filepath.Join(env.ws.WorktreeRoot, "leak_cp")
	if err := os.Symlink(cp.Dir(), inWorkspaceLink); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(inWorkspaceLink) })

	for _, attempt := range []struct {
		tool string
		args map[string]any
	}{
		{"read_file", map[string]any{"path": filepath.Join(cp.Dir(), sessID, "1", "manifest.json")}},
		{"read_file", map[string]any{"path": "leak_cp/" + sessID + "/1/manifest.json"}},
		{"grep", map[string]any{"pattern": "top-secret-preimage", "path": cp.Dir()}},
		{"glob", map[string]any{"pattern": "*", "path": cp.Dir()}},
	} {
		out, err := reg.Execute(context.Background(), attempt.tool, mustJSON(t, attempt.args))
		if err != nil {
			t.Fatalf("%s error: %v", attempt.tool, err)
		}
		if !out.IsError || strings.Contains(out.Content, "top-secret-preimage-token-999") {
			t.Fatalf("%s(%v) was not blocked: IsError=%v Content=%q", attempt.tool, attempt.args, out.IsError, out.Content)
		}
	}

	// Remove planted symlink and verify restoring .env preserves 0600 mode in the workspace.
	_ = os.Remove(inWorkspaceLink)
	plan, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if _, err := reg.ExecuteRestore(context.Background(), plan, true); err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	restoredInfo, err := os.Lstat(secretPath)
	if err != nil || restoredInfo.Mode().Perm() != 0o600 {
		t.Fatalf("restored .env mode = %04o (err=%v), want 0600", restoredInfo.Mode().Perm(), err)
	}
	restoredBytes, _ := os.ReadFile(secretPath)
	if string(restoredBytes) != secretPre {
		t.Fatalf("restored .env = %q, want %q", string(restoredBytes), secretPre)
	}
}

func TestCheckpointSessionSizeCapEvictsOldestTurnsWithWarning(t *testing.T) {
	t.Parallel()

	var warnMu sync.Mutex
	var warnings []string
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{
		MaxSessionBytes: 1000,
		MaxFileBytes:    600,
		OnWarning: func(msg string) {
			warnMu.Lock()
			warnings = append(warnings, msg)
			warnMu.Unlock()
		},
	})

	const sessID = "01950000-0000-7000-8000-000000000004"
	files := []struct {
		name string
		size int
	}{
		{"f1.txt", 400},
		{"f2.txt", 400},
		{"f3.txt", 400},   // pushes session blobs to 1200 > 1000 -> must evict turn 1!
		{"huge.txt", 700}, // > MaxFileBytes (600) -> must skip without evicting turn 2 or 3!
	}
	for _, f := range files {
		p := filepath.Join(env.ws.WorktreeRoot, f.name)
		if err := os.WriteFile(p, []byte(strings.Repeat("A", f.size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for i, f := range files {
		reg.BeginTurn(sessID, i+1)
		execToolOK(t, reg, "read_file", map[string]any{"path": f.name})
		execToolOK(t, reg, "write_file", map[string]any{"path": f.name, "content": "updated\n"})
		reg.EndTurn()
	}

	// Sum all blob bytes on disk under checkpoints/<sessID>/: must not exceed MaxSessionBytes (1000).
	var blobBytes int64
	_ = filepath.WalkDir(filepath.Join(cp.Dir(), sessID), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".blob") {
			if info, sErr := d.Info(); sErr == nil {
				blobBytes += info.Size()
			}
		}
		return nil
	})
	if blobBytes <= 0 || blobBytes > 1000 {
		t.Fatalf("total session blob bytes on disk = %d, want in (0, 1000]", blobBytes)
	}

	warnMu.Lock()
	gotWarnings := len(warnings)
	warnMu.Unlock()
	if gotWarnings < 2 {
		t.Fatalf("expected warnings for eviction and oversized file, got %v", warnings)
	}

	// Turn 2..3 remain restorable, while Turn 4 (huge.txt) and Turn 1 (evicted f1.txt) are reported not restorable.
	planAll, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore(1): %v", err)
	}
	byPath := make(map[string]tools.RestoreFilePlan, len(planAll.Files))
	for _, fp := range planAll.Files {
		byPath[fp.RelPath] = fp
	}
	if byPath["f1.txt"].Restorable {
		t.Errorf("expected evicted f1.txt to be reported not restorable, got %+v", byPath["f1.txt"])
	}
	if !byPath["f2.txt"].Restorable || !byPath["f3.txt"].Restorable {
		t.Errorf("expected f2.txt and f3.txt to remain restorable, got f2=%+v f3=%+v", byPath["f2.txt"], byPath["f3.txt"])
	}
	if byPath["huge.txt"].Restorable {
		t.Errorf("expected oversized huge.txt to be reported not restorable, got %+v", byPath["huge.txt"])
	}

	// Single-turn disk cap: writing three 400-byte pre-images in a single turn must stay <= 1000 bytes.
	const singleTurnSess = "01950000-0000-7000-8000-00000000004b"
	for _, name := range []string{"s1.txt", "s2.txt", "s3.txt"} {
		if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, name), []byte(strings.Repeat("B", 400)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg.BeginTurn(singleTurnSess, 1)
	for _, name := range []string{"s1.txt", "s2.txt", "s3.txt"} {
		execToolOK(t, reg, "read_file", map[string]any{"path": name})
		execToolOK(t, reg, "write_file", map[string]any{"path": name, "content": "short\n"})
	}
	reg.EndTurn()
	var singleTurnBlobs int64
	_ = filepath.WalkDir(filepath.Join(cp.Dir(), singleTurnSess), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".blob") {
			if info, sErr := d.Info(); sErr == nil {
				singleTurnBlobs += info.Size()
			}
		}
		return nil
	})
	if singleTurnBlobs <= 0 || singleTurnBlobs > 1000 {
		t.Fatalf("single-turn blob bytes = %d, want in (0, 1000]", singleTurnBlobs)
	}
}

func TestCheckpointRewindDetectsShellModifiedFileAsNotRestorable(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})

	shellEditedPath := filepath.Join(env.ws.WorktreeRoot, "shell_edited.go")
	cleanPath := filepath.Join(env.ws.WorktreeRoot, "clean.go")
	if err := os.WriteFile(shellEditedPath, []byte("package main\n// v0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanPath, []byte("package main\n// clean v0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const sessID = "01950000-0000-7000-8000-000000000005"
	reg.BeginTurn(sessID, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "shell_edited.go"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "shell_edited.go", "content": "package main\n// v1 from kode\n"})
	execToolOK(t, reg, "read_file", map[string]any{"path": "clean.go"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "clean.go", "content": "package main\n// clean v1 from kode\n"})
	reg.EndTurn()

	// Simulate a subsequent shell command modifying shell_edited.go outside write_file/edit_file.
	const shellBytes = "package main\n// v1 from kode\n// modified by bash command\n"
	if err := os.WriteFile(shellEditedPath, []byte(shellBytes), 0o644); err != nil {
		t.Fatal(err)
	}

	plan, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if plan.RestorableCount() != 1 || plan.UnrestorableCount() != 1 {
		t.Fatalf("plan restorable=%d unrestorable=%d, want 1 and 1: %+v", plan.RestorableCount(), plan.UnrestorableCount(), plan.Files)
	}
	for _, f := range plan.Files {
		if f.RelPath == "shell_edited.go" && (f.Restorable || f.Reason == "") {
			t.Fatalf("expected shell_edited.go flagged not restorable with reason, got %+v", f)
		}
	}

	out, err := reg.ExecuteRestore(context.Background(), plan, false)
	if err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if len(out.Restored) != 1 || out.Restored[0] != "clean.go" || len(out.Skipped) != 1 {
		t.Fatalf("unexpected RestoreOutcome: %+v", out)
	}
	// Shell-modified file MUST NOT be silently clobbered.
	gotShell, _ := os.ReadFile(shellEditedPath)
	if string(gotShell) != shellBytes {
		t.Fatalf("shell_edited.go was clobbered: got %q, want %q", string(gotShell), shellBytes)
	}
	gotClean, _ := os.ReadFile(cleanPath)
	if string(gotClean) != "package main\n// clean v0\n" {
		t.Fatalf("clean.go was not restored: got %q", string(gotClean))
	}
}

func TestCheckpointStorageRefusesSymlinkAndTOCTOU(t *testing.T) {
	t.Parallel()

	t.Run("checkpoints base directory replaced with symlink outside kode home", func(t *testing.T) {
		t.Parallel()
		outside := t.TempDir()
		env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
		if err := os.MkdirAll(filepath.Dir(cp.Dir()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, cp.Dir()); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(env.ws.WorktreeRoot, "a.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reg.BeginTurn("01950000-0000-7000-8000-000000000006", 1)
		execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
		execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "after\n"})
		reg.EndTurn()

		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("checkpoint store followed symlinked base dir and wrote outside: %v", entries)
		}
	})

	t.Run("turn directory or blob replaced with symlink outside checkpoints", func(t *testing.T) {
		t.Parallel()
		outside := t.TempDir()
		outsideSecret := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("OUTSIDE SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
		target := filepath.Join(env.ws.WorktreeRoot, "a.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		const sessID = "01950000-0000-7000-8000-000000000007"
		reg.BeginTurn(sessID, 1)
		execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
		execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "after\n"})
		reg.EndTurn()

		// Replace 0.blob inside checkpoints/<sessID>/1/ with a symlink to outsideSecret.
		blobPath := filepath.Join(cp.Dir(), sessID, "1", "0.blob")
		_ = os.Remove(blobPath)
		if err := os.Symlink(outsideSecret, blobPath); err != nil {
			t.Fatal(err)
		}

		plan, err := reg.PlanRestore(sessID, 1)
		if err == nil && plan.RestorableCount() > 0 {
			t.Fatalf("expected symlinked blob to be refused, got restorable plan: %+v", plan)
		}
		gotTarget, _ := os.ReadFile(target)
		if strings.Contains(string(gotTarget), "OUTSIDE SECRET") {
			t.Fatalf("symlinked blob leaked outside secret into workspace!")
		}

		// Replace turn 2 directory with a symlink to outside and verify Turn 2 write refuses it.
		if err := os.Symlink(outside, filepath.Join(cp.Dir(), sessID, "2")); err != nil {
			t.Fatal(err)
		}
		reg.BeginTurn(sessID, 2)
		execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
		execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "turn2\n"})
		reg.EndTurn()
		if _, err := os.Stat(filepath.Join(outside, "manifest.json")); err == nil {
			t.Fatal("manifest.json was written through symlinked turn directory")
		}
	})
}

func TestCheckpointPostEditFormatterHookStaysRestorable(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	env.cfg.Hooks.PostEdit = []config.PostEditHook{
		{Name: "gofmt", Glob: "*.go", Command: []string{"gofmt", "-w", "{file}"}},
	}
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{
		Dir: filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
	})
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        env.cfg,
		Workspace:     env.ws,
		WorkspaceRoot: env.wsRoot,
		Authorizer:    env.authorizer,
		ReadTracker:   env.tracker,
		Checkpoints:   cp,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			return runFakeFmtFile(spec.Args[len(spec.Args)-1]), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	orig := "package main\nfunc f() int {\n\treturn 1\n}\n"
	fp := filepath.Join(env.ws.WorktreeRoot, "fmt.go")
	if err := os.WriteFile(fp, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	const sessID = "01950000-0000-7000-8000-000000000008"
	reg.BeginTurn(sessID, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "fmt.go"})
	// Write with double space "int  {" so the post-edit hook rewrites fmt.go on disk to "int {".
	execToolOK(t, reg, "write_file", map[string]any{"path": "fmt.go", "content": "package main\nfunc f() int  {\n\treturn 2\n}\n"})
	reg.EndTurn()

	plan, err := reg.PlanRestore(sessID, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if plan.RestorableCount() != 1 || plan.UnrestorableCount() != 0 {
		t.Fatalf("post-edit reformatted file must be restorable, got %+v", plan.Files)
	}
	if _, err := reg.ExecuteRestore(context.Background(), plan, true); err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	got, _ := os.ReadFile(fp)
	if string(got) != orig {
		t.Fatalf("restored fmt.go = %q, want %q", string(got), orig)
	}
}

func TestCheckpointProjectRetentionPrunesOldManyAndOversizedSessions(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	// makeSession creates checkpoints/<id>/1/0.blob of the given logical size
	// (sparse, so no real disk is used) touched at the given time.
	makeSession := func(t *testing.T, base, id string, size int64, touched time.Time) {
		t.Helper()
		turnDir := filepath.Join(base, id, "1")
		if err := os.MkdirAll(turnDir, 0o700); err != nil {
			t.Fatal(err)
		}
		blob := filepath.Join(turnDir, "0.blob")
		f, err := os.OpenFile(blob, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		for _, p := range []string{blob, turnDir, filepath.Join(base, id)} {
			if err := os.Chtimes(p, touched, touched); err != nil {
				t.Fatal(err)
			}
		}
	}
	listSessions := func(t *testing.T, base string) []string {
		t.Helper()
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, e := range entries {
			ids = append(ids, e.Name())
		}
		slices.Sort(ids)
		return ids
	}

	t.Run("keeps the 20 most recent sessions and drops stale ones", func(t *testing.T) {
		t.Parallel()
		base := filepath.Join(t.TempDir(), "checkpoints")
		for i := range 25 {
			makeSession(t, base, "s"+strconv.Itoa(100+i), 10, now.Add(-time.Duration(i)*time.Hour))
		}
		makeSession(t, base, "stale", 10, now.Add(-31*24*time.Hour))
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
		removed, err := cp.PruneSessions(now)
		if err != nil {
			t.Fatalf("PruneSessions: %v", err)
		}
		got := listSessions(t, base)
		if len(got) != 20 || slices.Contains(got, "stale") || !slices.Contains(got, "s100") || slices.Contains(got, "s120") {
			t.Fatalf("kept sessions = %v (removed %v), want s100..s119", got, removed)
		}
	})

	t.Run("a session untouched for 30 days goes even when few exist", func(t *testing.T) {
		t.Parallel()
		base := filepath.Join(t.TempDir(), "checkpoints")
		makeSession(t, base, "fresh", 10, now.Add(-time.Hour))
		makeSession(t, base, "stale", 10, now.Add(-31*24*time.Hour))
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
		if _, err := cp.PruneSessions(now); err != nil {
			t.Fatal(err)
		}
		if got := listSessions(t, base); !slices.Equal(got, []string{"fresh"}) {
			t.Fatalf("kept sessions = %v, want [fresh]", got)
		}
	})

	t.Run("project byte cap removes the oldest sessions first", func(t *testing.T) {
		t.Parallel()
		base := filepath.Join(t.TempDir(), "checkpoints")
		makeSession(t, base, "oldest", 400<<20, now.Add(-3*time.Hour))
		makeSession(t, base, "older", 400<<20, now.Add(-2*time.Hour))
		makeSession(t, base, "newest", 400<<20, now.Add(-time.Hour))
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
		if _, err := cp.PruneSessions(now); err != nil {
			t.Fatal(err)
		}
		if got := listSessions(t, base); !slices.Equal(got, []string{"newest", "older"}) {
			t.Fatalf("kept sessions = %v, want [newest older] within 1 GiB", got)
		}
	})

	t.Run("active session is never pruned and symlinks are not followed", func(t *testing.T) {
		t.Parallel()
		base := filepath.Join(t.TempDir(), "checkpoints")
		makeSession(t, base, "active", 10, now.Add(-60*24*time.Hour))
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(base, "linked")); err != nil {
			t.Fatal(err)
		}
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
		cp.BeginTurn("active", 2)
		if _, err := cp.PruneSessions(now); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(base, "active", "1", "0.blob")); err != nil {
			t.Fatalf("active session pruned: %v", err)
		}
		if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
			t.Fatalf("pruning followed a symlink out of the checkpoint dir: %v", err)
		}
	})

	t.Run("deleting a session removes its checkpoints", func(t *testing.T) {
		t.Parallel()
		base := filepath.Join(t.TempDir(), "checkpoints")
		makeSession(t, base, "gone", 10, now)
		makeSession(t, base, "other", 10, now)
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
		if err := cp.DeleteSession("gone"); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		if got := listSessions(t, base); !slices.Equal(got, []string{"other"}) {
			t.Fatalf("sessions after delete = %v, want [other]", got)
		}
	})
}

// A restore goes back to the bytes from before the turn, so whatever someone
// else saved between two of kode's writes of that turn would be lost.
func TestCheckpointRewindRefusesFileChangedBetweenTwoWritesOfOneTurn(t *testing.T) {
	t.Parallel()
	const sessID = "01950000-0000-7000-8000-000000000009"
	for _, tc := range []struct {
		name       string
		before     string // content before the turn; empty when kode creates the file
		saved      string // content on disk between the two writes; empty when deleted
		restorable bool
		after      string // content once the restore has run
	}{
		{"user edit", "v0\n", "v1\nUSER\n", false, "v2\nUSER\n"},
		{"user edit of a file the turn created", "", "v1\nUSER\n", false, "v2\nUSER\n"},
		{"user delete", "v0\n", "", false, "v2\n"},
		{"nothing in between", "v0\n", "v1\n", true, "v0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			path := filepath.Join(env.ws.WorktreeRoot, "a.go")
			reg.BeginTurn(sessID, 1)
			if tc.before != "" {
				writeWorktreeFile(t, env.ws.WorktreeRoot, "a.go", tc.before)
				execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
			}
			execToolOK(t, reg, "write_file", map[string]any{"path": "a.go", "content": "v1\n"})
			if tc.saved == "" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				execToolOK(t, reg, "write_file", map[string]any{"path": "a.go", "content": "v2\n"})
			} else {
				writeWorktreeFile(t, env.ws.WorktreeRoot, "a.go", tc.saved)
				execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
				execToolOK(t, reg, "edit_file", map[string]any{"path": "a.go", "old_text": "v1", "new_text": "v2"})
			}
			reg.EndTurn()

			plan, err := reg.PlanRestore(sessID, 1)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if len(plan.Files) != 1 || plan.Files[0].Restorable != tc.restorable {
				t.Errorf("plan = %+v, want one file with restorable=%v", plan.Files, tc.restorable)
			}
			if _, err := reg.ExecuteRestore(context.Background(), plan, false); err != nil {
				t.Fatalf("ExecuteRestore: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.after {
				t.Errorf("a.go after restore = %q (err %v), want %q", got, err, tc.after)
			}
		})
	}
}

// Ctrl+C during a hook leaves kode's write, as the formatter rewrote it, on
// disk: that is exactly what the user now wants to rewind. The agent never got
// the result, so it still has to read the file again.
func TestCheckpointRewindAfterInterruptedHookKeepsFileRestorable(t *testing.T) {
	t.Parallel()
	const sessID = "01950000-0000-7000-8000-00000000000b"
	const formatted = "v1 formatted\n"
	for _, tc := range []struct {
		name  string
		hooks config.HooksConfig
	}{
		{"post_edit", config.HooksConfig{PostEdit: []config.PostEditHook{
			{Name: "fmt", Glob: "*.go", Command: []string{"fmt-hook"}},
			{Name: "lint", Glob: "*.go", Command: []string{"slow-hook"}},
		}}},
		{"PostToolUse", config.HooksConfig{PostToolUse: []config.LifecycleHook{
			{Name: "fmt-and-lint", Matcher: "write_file", Command: []string{"slow-hook"}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			env.cfg.Hooks = tc.hooks
			path := filepath.Join(env.ws.WorktreeRoot, "a.go")
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.go", "v0\n")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(env.ws.ProjectStateDir, "checkpoints")})
				o.Runner = func(hookCtx context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
					writeWorktreeFile(t, env.ws.WorktreeRoot, "a.go", formatted)
					if spec.Path != "slow-hook" {
						return procgroup.Result{}, nil
					}
					cancel() // the user presses Ctrl+C
					<-hookCtx.Done()
					return procgroup.Result{}, hookCtx.Err()
				}
			})
			reg.BeginTurn(sessID, 1)
			execToolOK(t, reg, "read_file", map[string]any{"path": "a.go"})
			if _, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": "a.go", "content": "v1   formatted\n"})); err == nil {
				t.Fatal("the interrupted call returned no error")
			}
			reg.EndTurn()

			out, err := reg.Execute(context.Background(), "edit_file", mustJSON(t, map[string]any{"path": "a.go", "old_text": "v1", "new_text": "v2"}))
			if err != nil || !out.IsError {
				t.Errorf("edit_file without a re-read: out=%+v err=%v, want a refusal", out, err)
			}
			plan, err := reg.PlanRestore(sessID, 1)
			if err != nil || len(plan.Files) != 1 || !plan.Files[0].Restorable {
				t.Fatalf("plan = %+v (err %v), want a.go restorable", plan.Files, err)
			}
			if _, err := reg.ExecuteRestore(context.Background(), plan, false); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "v0\n" {
				t.Errorf("a.go after restore = %q (err %v), want v0", got, err)
			}
		})
	}
}

// endsAfter is a context that ends once it was asked so often whether it has.
type endsAfter struct {
	context.Context
	left *int
}

func (c endsAfter) Err() error {
	if *c.left--; *c.left < 0 {
		return context.Canceled
	}
	return nil
}

// What a restore has put back before it was stopped is not the work of somebody else, and the
// next one goes on with the rest.
func TestARestoreThatWasStoppedGoesOn(t *testing.T) {
	t.Parallel()
	stopped := 0
	for looks := 1; looks <= 4; looks++ {
		for _, clearTurns := range []bool{true, false} {
			stopped += restoreStopped(t, looks, clearTurns)
		}
	}
	if stopped < 4 {
		t.Errorf("only %d were stopped, so this shows little", stopped)
	}
}

// restoreStopped restores three files, stopped after looks at whether to go on, then again,
// and returns how many of the two did not come to their end.
func restoreStopped(t *testing.T, looks int, clearTurns bool) (stopped int) {
	t.Helper()
	const session = "01950000-0000-7000-8000-000000000001"
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	names := []string{"f0.txt", "f1.txt", "f2.txt"}
	for _, name := range names {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, "before\n")
	}
	reg.BeginTurn(session, 1)
	for _, name := range names {
		execToolOK(t, reg, "read_file", map[string]any{"path": name})
		execToolOK(t, reg, "edit_file", map[string]any{"path": name, "old_text": "before", "new_text": "after"})
	}
	reg.EndTurn()
	for try, left := range []int{looks, 1000} {
		plan, err := reg.PlanRestore(session, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range plan.Files {
			if !f.Restorable {
				t.Errorf("after %d looks, try %d: %s cannot be put back: %s", looks, try, f.RelPath, f.Reason)
			}
		}
		if _, err := reg.ExecuteRestore(endsAfter{t.Context(), &left}, plan, clearTurns); err != nil {
			stopped++
		}
	}
	for _, name := range names {
		if raw, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, name)); err != nil || string(raw) != "before\n" {
			t.Errorf("after %d looks: %s holds %q, %v", looks, name, raw, err)
		}
	}
	return stopped
}
