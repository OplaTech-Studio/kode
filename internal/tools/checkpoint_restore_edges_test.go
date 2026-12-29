package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

func removeSubA(t *testing.T, root string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, "sub", "a.txt")); err != nil {
		t.Fatal(err)
	}
}

func replaceSubAWithDir(t *testing.T, root string) {
	t.Helper()
	removeSubA(t, root)
	mkdirAll(t, filepath.Join(root, "sub", "a.txt"))
}

func linkSubAInside(t *testing.T, root string) {
	t.Helper()
	removeSubA(t, root)
	writeWorktreeFile(t, root, "other.txt", "elsewhere\n")
	if err := os.Symlink("../other.txt", filepath.Join(root, "sub", "a.txt")); err != nil {
		t.Fatal(err)
	}
}

func linkSubDirInside(t *testing.T, root string) {
	t.Helper()
	if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}
}

func closeSubA(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "sub", "a.txt")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
}

func removeStoreDir(t *testing.T, cp *tools.CheckpointStore, _ string) {
	t.Helper()
	if err := os.RemoveAll(cp.Dir()); err != nil {
		t.Fatal(err)
	}
}

func storeDirAsFile(t *testing.T, cp *tools.CheckpointStore, _ string) {
	t.Helper()
	removeStoreDir(t, cp, "")
	if err := os.WriteFile(cp.Dir(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func removeSessionDir(t *testing.T, cp *tools.CheckpointStore, sess string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(cp.Dir(), sess)); err != nil {
		t.Fatal(err)
	}
}

func sessionDirAsFile(t *testing.T, cp *tools.CheckpointStore, sess string) {
	t.Helper()
	removeSessionDir(t, cp, sess)
	if err := os.WriteFile(filepath.Join(cp.Dir(), sess), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func breakTurnOneAndTwo(t *testing.T, cp *tools.CheckpointStore, sess string) {
	t.Helper()
	writeWorktreeFile(t, filepath.Join(cp.Dir(), sess, "1"), "manifest.json", "{not json")
	turn := filepath.Join(cp.Dir(), sess, "2")
	mkdirAll(t, turn)
	chmodDir(t, turn, 0o000)
}

// A rewind must say why it will not put a file back: the reason the user sees
// in the plan is the only explanation they get.
func TestRewindReportsWhyAFileCannotBeRestored(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// written is what the turn puts in sub/a.txt; the file started as v0.
		written string
		// after breaks the workspace once the turn has been recorded.
		after      func(t *testing.T, root string)
		wantReason string
	}{
		{"deleted by hand", "v1\n", removeSubA, "deleted outside kode's file tools"},
		{"replaced by a directory", "v1\n", replaceSubAWithDir, "path is not a regular file"},
		{"replaced by a link inside the workspace", "v1\n", linkSubAInside, "path is a symbolic link"},
		{"its directory was replaced by a link", "v1\n", linkSubDirInside, "parent directory sub is a symbolic link"},
		{"it cannot be read", "v1\n", closeSubA, "open sub/a.txt:"},
		// Writing back the bytes that were already there leaves nothing to
		// undo, so the file is not offered at all.
		{"it holds nothing new", "v0\n", func(*testing.T, string) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			root := env.ws.WorktreeRoot
			writeWorktreeFile(t, root, "sub/a.txt", "v0\n")
			const sess = "explain-session"
			writeInTurn(t, reg, sess, 1, "sub/a.txt", tc.written)
			tc.after(t, root)

			plan, err := reg.PlanRestore(sess, 1)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if tc.wantReason == "" {
				if len(plan.Files) != 0 {
					t.Errorf("plan = %+v, want nothing offered to restore", plan.Files)
				}
				return
			}
			if len(plan.Files) != 1 {
				t.Fatalf("plan = %+v, want one file to report on", plan.Files)
			}
			fp := plan.Files[0]
			if fp.Restorable {
				t.Fatalf("plan offers %s for restore, want it refused", fp.RelPath)
			}
			if !strings.Contains(fp.Reason, tc.wantReason) {
				t.Errorf("reason = %q, want it to contain %q", fp.Reason, tc.wantReason)
			}
		})
	}
}

// Snapshots the store can no longer vouch for are not restored: the file on
// disk stays as the user has it.
func TestRewindRefusesASnapshotItCannotTrust(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, blob string)
		want   string
	}{
		{
			name: "the snapshot was overwritten",
			damage: func(t *testing.T, blob string) {
				if err := os.WriteFile(blob, []byte("not what kode wrote\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "checkpoint snapshot digest mismatch",
		},
		{
			name:   "the snapshot is gone",
			damage: func(t *testing.T, blob string) { _ = os.Remove(blob) },
			want:   "checkpoint snapshot unreadable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			root := env.ws.WorktreeRoot
			writeWorktreeFile(t, root, "a.txt", "v0\n")
			const sess = "trust-session"
			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
			tc.damage(t, filepath.Join(cp.Dir(), sess, "1", "0.blob"))

			plan, err := reg.PlanRestore(sess, 1)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if len(plan.Files) != 1 || plan.Files[0].Restorable || !strings.Contains(plan.Files[0].Reason, tc.want) {
				t.Fatalf("plan = %+v, want one file refused with %q", plan.Files, tc.want)
			}
			out, err := reg.ExecuteRestore(t.Context(), plan, false)
			if err != nil {
				t.Fatalf("ExecuteRestore: %v", err)
			}
			if len(out.Skipped) != 1 || len(out.Restored) != 0 || len(out.Deleted) != 0 {
				t.Errorf("outcome = %+v, want the file skipped", out)
			}
			if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "v1\n" {
				t.Errorf("a.txt = %q, %v, want the file left alone", got, err)
			}
		})
	}
}

// A turn of the store that cannot be read stops the rewind with an error: an
// empty plan would tell the user there is nothing to restore.
func TestRewindRefusesATurnItCannotRead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		damage  func(t *testing.T, cp *tools.CheckpointStore, sess string)
		wantErr string
	}{
		{
			name: "the store path is a file",
			damage: func(t *testing.T, cp *tools.CheckpointStore, _ string) {
				if err := os.RemoveAll(cp.Dir()); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cp.Dir(), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "not a regular directory",
		},
		{
			name: "the session path is a file",
			damage: func(t *testing.T, cp *tools.CheckpointStore, sess string) {
				dir := filepath.Join(cp.Dir(), sess)
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "not a regular directory",
		},
		{
			name: "the turn directory has no permissions",
			damage: func(t *testing.T, cp *tools.CheckpointStore, sess string) {
				dir := filepath.Join(cp.Dir(), sess, "1")
				if err := os.Chmod(dir, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			},
			wantErr: "open turn 1 checkpoint",
		},
		{
			name: "the manifest is not a record",
			damage: func(t *testing.T, cp *tools.CheckpointStore, sess string) {
				writeWorktreeFile(t, filepath.Join(cp.Dir(), sess, "1"), "manifest.json", "{not json")
			},
			wantErr: "read turn 1 manifest",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
			const sess = "error-session"
			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
			tc.damage(t, cp, sess)

			plan, err := reg.PlanRestore(sess, 1)
			if err == nil {
				t.Fatalf("PlanRestore = %+v, want an error", plan)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("PlanRestore error = %v, want it to contain %q", err, tc.wantErr)
			}
			if got := plan.RestorableCount(); got != 0 {
				t.Errorf("a failed plan offers %d files", got)
			}
		})
	}
}

// A rewind reads what is on disk, not only what kode wrote there: a manifest
// without a turn number, an entry for a path that is not a file of the
// workspace, and a pre-image without a recorded mode are handled without
// trusting any of them.
func TestRewindAcceptsAManifestItDidNotWrite(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "c.txt", "v0\n")
	if err := os.Chmod(filepath.Join(root, "c.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFile(t, root, "d.txt", "v0\n")
	const sess = "odd-manifest"
	writeInTurn(t, reg, sess, 1, "c.txt", "v1\n")

	// The name kode writes for a workspace file is relative to the worktree.
	absInside := filepath.Join(root, "d.txt")
	manifestPath := filepath.Join(cp.Dir(), sess, "1", "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	delete(manifest, "turn")
	delete(manifest, "next_seq")
	entries := manifest["entries"].([]any)
	delete(entries[0].(map[string]any), "pre_mode")
	manifest["entries"] = append(entries,
		map[string]any{"rel_path": "", "pre_state": "present"},
		map[string]any{"rel_path": "../escape.txt", "pre_state": "present"},
		map[string]any{"rel_path": "/etc/passwd", "pre_state": "present"},
		map[string]any{"rel_path": absInside, "pre_state": "present"},
		map[string]any{"rel_path": "ghost.txt", "pre_state": "weird"},
		map[string]any{"rel_path": "noblob.txt", "pre_state": "present", "blob_file": "notes.txt"},
		// A name with a NUL byte is not a file of the workspace.
		map[string]any{"rel_path": "bad\x00name.txt", "pre_state": "absent"},
	)
	edited, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, edited, 0o600); err != nil {
		t.Fatal(err)
	}

	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	byPath := make(map[string]tools.RestoreFilePlan, len(plan.Files))
	var paths []string
	for _, fp := range plan.Files {
		byPath[fp.RelPath] = fp
		paths = append(paths, fp.RelPath)
	}
	wantPaths := []string{"/etc/passwd", absInside, "c.txt", "ghost.txt", "noblob.txt"}
	slices.Sort(wantPaths)
	slices.Sort(paths)
	if len(byPath) != len(wantPaths) || !slices.Equal(paths, wantPaths) {
		t.Fatalf("plan covers %v, want %v", paths, wantPaths)
	}
	if fp := byPath["c.txt"]; !fp.Restorable || fp.Action != tools.RestoreActionUpdate || fp.ModeChange != "0600 -> 0644" {
		t.Errorf("c.txt = %+v, want a restore that puts the mode back to 0644", fp)
	}
	wantReasons := map[string]string{
		"/etc/passwd": "its directory is not added to this session (--add-dir)",
		absInside:     "path escapes workspace root",
		"ghost.txt":   "unknown checkpoint state",
		"noblob.txt":  "checkpoint snapshot missing",
	}
	for path, want := range wantReasons {
		if got := byPath[path].Reason; got != want {
			t.Errorf("%s reason = %q, want %q", path, got, want)
		}
	}

	out, err := reg.ExecuteRestore(t.Context(), plan, false)
	if err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if !slices.Equal(out.Restored, []string{"c.txt"}) || len(out.Skipped) != len(wantReasons) || len(out.Deleted) != 0 {
		t.Fatalf("outcome = %+v, want only c.txt restored", out)
	}
	got, err := os.ReadFile(filepath.Join(root, "c.txt"))
	if err != nil || string(got) != "v0\n" {
		t.Errorf("c.txt = %q, %v, want the bytes from before the turn", got, err)
	}
	info, err := os.Lstat(filepath.Join(root, "c.txt"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("c.txt mode = %04o, %v, want 0644", info.Mode().Perm(), err)
	}
}

// The workspace can refuse a write after the plan was made: the rest of the
// rewind still runs, and the file that could not be put back is reported.
func TestRewindSkipsFilesItCannotWrite(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// record makes the change the turn will undo.
		record func(t *testing.T, reg *tools.Registry, sess string)
		// block stops the restore after the plan was computed.
		block func(t *testing.T, root string)
		want  string
	}{
		{
			name: "a file it may not delete",
			record: func(t *testing.T, reg *tools.Registry, sess string) {
				// The turn creates the file, so a rewind deletes it.
				reg.BeginTurn(sess, 1)
				execToolOK(t, reg, "write_file", map[string]any{"path": "rodel/a.txt", "content": "v1\n"})
				reg.EndTurn()
			},
			block: func(t *testing.T, root string) { chmodDir(t, filepath.Join(root, "rodel"), 0o555) },
			want:  "remove rodel/a.txt:",
		},
		{
			name: "a file it may not write",
			record: func(t *testing.T, reg *tools.Registry, sess string) {
				writeInTurn(t, reg, sess, 1, "roupd/a.txt", "v1\n")
			},
			block: func(t *testing.T, root string) { chmodDir(t, filepath.Join(root, "roupd"), 0o555) },
			want:  "restore roupd/a.txt:",
		},
		{
			name: "a directory it may not create",
			record: func(t *testing.T, reg *tools.Registry, sess string) {
				writeInTurn(t, reg, sess, 1, "ro/deep/a.txt", "v1\n")
				reg.BeginTurn(sess, 2)
				execToolOK(t, reg, "delete_file", map[string]any{"path": "ro/deep/a.txt"})
				reg.EndTurn()
			},
			block: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, "ro", "deep")); err != nil {
					t.Fatal(err)
				}
				chmodDir(t, filepath.Join(root, "ro"), 0o555)
			},
			want: "open parent directory:",
		},
		{
			name: "a file that became unreadable",
			record: func(t *testing.T, reg *tools.Registry, sess string) {
				writeInTurn(t, reg, sess, 1, "unread.txt", "v1\n")
			},
			block: func(t *testing.T, root string) {
				path := filepath.Join(root, "unread.txt")
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			},
			want: "open unread.txt:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			root := env.ws.WorktreeRoot
			for _, rel := range []string{"roupd/a.txt", "ro/deep/a.txt", "unread.txt"} {
				writeWorktreeFile(t, root, rel, "v0\n")
			}
			const sess = "blocked-session"
			tc.record(t, reg, sess)

			plan, err := reg.PlanRestore(sess, 1)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if len(plan.Files) != 1 || !plan.Files[0].Restorable {
				t.Fatalf("plan = %+v, want one restorable file", plan.Files)
			}
			tc.block(t, root)

			out, err := reg.ExecuteRestore(t.Context(), plan, false)
			if err != nil {
				t.Fatalf("ExecuteRestore: %v", err)
			}
			if len(out.Restored) != 0 || len(out.Deleted) != 0 || len(out.Skipped) != 1 {
				t.Fatalf("outcome = %+v, want the file skipped", out)
			}
			if got := out.Skipped[0].Reason; !strings.Contains(got, tc.want) {
				t.Errorf("skip reason = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// The write lock of the workspace is what keeps kode from writing under another
// kode: when it cannot be taken, the rewind says so instead of writing anyway.
func TestRewindStopsWhenTheWorkspaceCannotBeLocked(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	const sess = "lock-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if err := os.Remove(env.ws.WriteLockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(env.ws.WriteLockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(env.ws.WriteLockPath) })

	out, err := reg.ExecuteRestore(t.Context(), plan, false)
	if err == nil {
		t.Fatalf("ExecuteRestore without its write lock = %+v, want an error", out)
	}
	if !strings.Contains(err.Error(), "write.lock") {
		t.Errorf("error = %v, want it to name the lock", err)
	}
	if got, rErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); rErr != nil || string(got) != "v1\n" {
		t.Errorf("a.txt = %q, %v, want it left as the turn left it", got, rErr)
	}
}

// Ctrl+C while a rewind runs leaves the files it has not reached alone.
func TestRewindStopsOnACancelledContext(t *testing.T) {
	t.Parallel()
	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	const sess = "cancel-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out, err := reg.ExecuteRestore(ctx, plan, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteRestore on a cancelled context = %+v, %v, want context.Canceled", out, err)
	}
	if len(out.Restored) != 0 || len(out.Deleted) != 0 || len(out.Skipped) != 0 {
		t.Errorf("outcome = %+v, want nothing reported", out)
	}
	if got, rErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); rErr != nil || string(got) != "v1\n" {
		t.Errorf("a.txt = %q, %v, want it left as the turn left it", got, rErr)
	}
}

// The snapshots the rewind was planned from can be gone or damaged by the time
// it runs. The workspace is still put back, and the store is left alone.
func TestRewindStillRestoresWhenTheStoreIsGoneOrDamaged(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, cp *tools.CheckpointStore, sess string)
	}{
		{"the store directory is gone", removeStoreDir},
		{"the store directory is a file", storeDirAsFile},
		{"the session directory is gone", removeSessionDir},
		{"the session directory is a file", sessionDirAsFile},
		{"a later turn cannot be read", breakTurnOneAndTwo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
			const sess = "damaged-session"
			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
			plan, err := reg.PlanRestore(sess, 1)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if plan.RestorableCount() != 1 {
				t.Fatalf("plan = %+v, want one restorable file", plan.Files)
			}
			tc.damage(t, cp, sess)

			out, err := reg.ExecuteRestore(t.Context(), plan, false)
			if err != nil {
				t.Fatalf("ExecuteRestore: %v", err)
			}
			if !slices.Equal(out.Restored, []string{"a.txt"}) || len(out.Skipped) != 0 {
				t.Errorf("outcome = %+v, want a.txt restored", out)
			}
			if got, rErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); rErr != nil || string(got) != "v0\n" {
				t.Errorf("a.txt = %q, %v, want the bytes from before the turn", got, rErr)
			}
		})
	}
}

// A rewind whose plan does not name a turn or session the store can address
// still puts the workspace back, and clears no checkpoint it did not plan for.
func TestRewindWithAnUnusablePlanKeepsTheCheckpoints(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(plan *tools.RestorePlan)
	}{
		{"the plan names no turn", func(plan *tools.RestorePlan) { plan.FromTurn = 0 }},
		{"the plan names a session the store cannot address", func(plan *tools.RestorePlan) { plan.SessionID = "bad name" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
			const sess = "odd-plan"
			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
			plan, err := reg.PlanRestore(sess, 1)
			if err != nil || plan.RestorableCount() != 1 {
				t.Fatalf("PlanRestore = %+v, %v, want one restorable file", plan.Files, err)
			}
			tc.change(&plan)

			out, err := reg.ExecuteRestore(t.Context(), plan, false)
			if err != nil {
				t.Fatalf("ExecuteRestore: %v", err)
			}
			if !slices.Equal(out.Restored, []string{"a.txt"}) || len(out.Skipped) != 0 {
				t.Errorf("outcome = %+v, want a.txt restored", out)
			}
			if got, rErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); rErr != nil || string(got) != "v0\n" {
				t.Errorf("a.txt = %q, %v, want the bytes from before the turn", got, rErr)
			}
			if got, want := cp.TurnCounts(sess), map[int]int{1: 1}; !equalCounts(got, want) {
				t.Errorf("TurnCounts after the restore = %v, want %v: the plan cleared checkpoints it does not address", got, want)
			}
		})
	}
}

// Forgetting a read is how a rewind makes the agent look again: the bytes it
// was shown are no longer the ones it may edit.
func TestForgetReadMakesTheAgentReadAgain(t *testing.T) {
	t.Parallel()

	var nilRegistry *tools.Registry
	nilRegistry.ForgetRead("a.txt")

	env, reg, _ := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
	reg.ForgetRead("a.txt")

	out, err := reg.Execute(t.Context(), "edit_file", mustJSON(t, map[string]any{
		"path": "a.txt", "old_text": "v0", "new_text": "v1",
	}))
	if err != nil || !out.IsError {
		t.Fatalf("edit_file after ForgetRead = %+v, %v, want a refusal", out, err)
	}
	if !strings.Contains(out.Content, "has to be read first") {
		t.Errorf("refusal = %q, want it to ask for a read", out.Content)
	}
}
