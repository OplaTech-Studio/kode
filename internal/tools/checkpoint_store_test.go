package tools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// warningLog collects what the checkpoint store reports while one test runs.
type warningLog struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warningLog) add(msg string) {
	w.mu.Lock()
	w.msgs = append(w.msgs, msg)
	w.mu.Unlock()
}

func (w *warningLog) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.msgs, "\n")
}

// writeInTurn changes rel during turn the way the model does: read it, then
// write over it.
func writeInTurn(t *testing.T, reg *tools.Registry, sess string, turn int, rel, content string) {
	t.Helper()
	reg.BeginTurn(sess, turn)
	execToolOK(t, reg, "read_file", map[string]any{"path": rel})
	execToolOK(t, reg, "write_file", map[string]any{"path": rel, "content": content})
	reg.EndTurn()
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func chmodDir(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func turnNumbers(counts map[int]int) []int {
	keys := make([]int, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func equalCounts(a, b map[int]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// unreachableReasons is what a plan says about each file it will not restore.
func unreachableReasons(files []tools.RestoreFilePlan) map[string]string {
	out := make(map[string]string, len(files))
	for _, f := range files {
		if f.Restorable {
			continue
		}
		out[f.RelPath] = f.Reason
	}
	return out
}

// A nil store answers every call the way a disabled one does: nothing is
// recorded, reported or removed.
func TestNilCheckpointStoreAnswersEveryCall(t *testing.T) {
	t.Parallel()
	var cp *tools.CheckpointStore
	cp.BeginTurn("sess", 1)
	cp.EndTurn()
	if got := cp.Dir(); got != "" {
		t.Errorf("nil store Dir() = %q, want empty", got)
	}
	if got := cp.TurnFileCount("sess", 1); got != 0 {
		t.Errorf("nil store TurnFileCount = %d, want 0", got)
	}
	if got := cp.TurnCounts("sess"); got != nil {
		t.Errorf("nil store TurnCounts = %v, want nil", got)
	}
	if got := cp.MaxTurn("sess"); got != 0 {
		t.Errorf("nil store MaxTurn = %d, want 0", got)
	}
	if err := cp.DiscardTurnsFrom("sess", 1); err != nil {
		t.Errorf("nil store DiscardTurnsFrom: %v", err)
	}
	if err := cp.DeleteSession("sess"); err != nil {
		t.Errorf("nil store DeleteSession: %v", err)
	}
	if removed, err := cp.PruneSessions(time.Now()); err != nil || len(removed) != 0 {
		t.Errorf("nil store PruneSessions = %v, %v, want nothing removed", removed, err)
	}
}

// A store whose directory is blank is disabled: the model's change is written
// and nothing is snapshotted anywhere.
func TestCheckpointStoreWithoutADirectoryRecordsNothing(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: "   "})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")

	writeInTurn(t, reg, "nosuchdir", 1, "a.txt", "v1\n")

	if got := cp.Dir(); got != "" {
		t.Errorf("Dir() = %q, want empty", got)
	}
	if got := cp.TurnCounts("nosuchdir"); got != nil {
		t.Errorf("TurnCounts = %v, want nil", got)
	}
	if plan, err := reg.PlanRestore("nosuchdir", 1); err != nil || len(plan.Files) != 0 {
		t.Errorf("PlanRestore = %+v, %v, want an empty plan", plan, err)
	}
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); err != nil || string(got) != "v1\n" {
		t.Errorf("a.txt = %q, %v, want the change written", got, err)
	}
}

// A nil registry is what a caller holding no session has: every call is a
// no-op that reports nothing to do.
func TestNilRegistryAnswersEveryCall(t *testing.T) {
	t.Parallel()
	var reg *tools.Registry
	if got := reg.Checkpoints(); got != nil {
		t.Errorf("nil registry Checkpoints() = %v, want nil", got)
	}
	reg.BeginTurn("sess", 1)
	reg.EndTurn()
	plan, err := reg.PlanRestore("sess", 1)
	if err != nil || len(plan.Files) != 0 {
		t.Errorf("nil registry PlanRestore = %+v, %v, want an empty plan", plan, err)
	}
	out, err := reg.ExecuteRestore(t.Context(), plan, true)
	if err != nil || len(out.Restored)+len(out.Deleted)+len(out.Skipped) != 0 {
		t.Errorf("nil registry ExecuteRestore = %+v, %v, want nothing done", out, err)
	}
}

// A registry built without a checkpoint store still writes the model's changes
// and offers nothing to rewind.
func TestRegistryWithoutACheckpointStore(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = nil })
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")

	if reg.Checkpoints() != nil {
		t.Error("Checkpoints() returned a store for a registry without one")
	}
	writeInTurn(t, reg, "sess", 1, "a.txt", "v1\n")

	plan, err := reg.PlanRestore("sess", 1)
	if err != nil || len(plan.Files) != 0 {
		t.Errorf("PlanRestore = %+v, %v, want an empty plan", plan, err)
	}
	out, err := reg.ExecuteRestore(t.Context(), plan, true)
	if err != nil || len(out.Restored)+len(out.Deleted)+len(out.Skipped) != 0 {
		t.Errorf("ExecuteRestore = %+v, %v, want nothing done", out, err)
	}
	if got, rErr := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); rErr != nil || string(got) != "v1\n" {
		t.Errorf("a.txt = %q, %v, want the change written", got, rErr)
	}
}

// Between two turns no change belongs to one: the same store records once a
// turn is open again.
func TestAChangeOutsideATurnIsNotRecorded(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")

	execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "v1\n"})
	if got := cp.TurnCounts("sess"); got != nil {
		t.Fatalf("a change outside a turn was recorded: %v", got)
	}

	writeInTurn(t, reg, "sess", 1, "a.txt", "v2\n")
	if got := turnNumbers(cp.TurnCounts("sess")); !slices.Equal(got, []int{1}) {
		t.Fatalf("turns = %v, want turn 1 only", got)
	}
}

// A session name the store cannot use as a directory name is refused by every
// call, and the sessions that exist are untouched.
func TestCheckpointStoreRefusesSessionNamesItCannotAddress(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	const keep = "kept-session"
	writeInTurn(t, reg, keep, 1, "a.txt", "v1\n")

	for _, id := range []string{"", strings.Repeat("s", 129), "has space", "path/name", "dotted.name"} {
		checkRefusedSessionName(t, reg, cp, id, keep)
	}
	if got := cp.MaxTurn(keep); got != 1 {
		t.Errorf("MaxTurn(%q) after the refused calls = %d, want 1", keep, got)
	}
}

func checkRefusedSessionName(t *testing.T, reg *tools.Registry, cp *tools.CheckpointStore, id, keep string) {
	t.Helper()
	if got := cp.TurnFileCount(id, 1); got != 0 {
		t.Errorf("TurnFileCount(%q, 1) = %d, want 0", id, got)
	}
	if got := cp.TurnCounts(id); got != nil {
		t.Errorf("TurnCounts(%q) = %v, want nil", id, got)
	}
	if got := cp.MaxTurn(id); got != 0 {
		t.Errorf("MaxTurn(%q) = %d, want 0", id, got)
	}
	if err := cp.DiscardTurnsFrom(id, 1); err != nil {
		t.Errorf("DiscardTurnsFrom(%q, 1): %v", id, err)
	}
	if err := cp.DeleteSession(id); err != nil {
		t.Errorf("DeleteSession(%q): %v", id, err)
	}
	if plan, err := reg.PlanRestore(id, 1); err == nil {
		t.Errorf("PlanRestore(%q, 1) accepted a name it cannot address: %+v", id, plan)
	}
	if got := cp.MaxTurn(keep); got != 1 {
		t.Errorf("MaxTurn(%q) after the refused call = %d, want 1", keep, got)
	}
}

// A turn number below one is refused the same way.
func TestCheckpointStoreRefusesTurnNumbersItCannotAddress(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	const sess = "kept-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

	for _, turn := range []int{0, -1} {
		if got := cp.TurnFileCount(sess, turn); got != 0 {
			t.Errorf("TurnFileCount(%d) = %d, want 0", turn, got)
		}
		if err := cp.DiscardTurnsFrom(sess, turn); err != nil {
			t.Errorf("DiscardTurnsFrom(%d): %v", turn, err)
		}
		if _, err := reg.PlanRestore(sess, turn); err == nil {
			t.Errorf("PlanRestore from turn %d accepted the turn", turn)
		}
	}
	if got := cp.MaxTurn(sess); got != 1 {
		t.Errorf("MaxTurn after the refused calls = %d, want the stored turn kept", got)
	}
}

// A refused BeginTurn closes the turn that was open, so the next write is not
// recorded under it.
func TestBeginTurnWithABadNameEndsTheOpenTurn(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "b.txt", "v0\n")
	const sess = "open-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

	reg.BeginTurn("bad name", 3)
	execToolOK(t, reg, "read_file", map[string]any{"path": "b.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "b.txt", "content": "v2\n"})
	reg.EndTurn()

	if got := cp.TurnFileCount(sess, 1); got != 1 {
		t.Errorf("turn 1 count = %d, want the one file it had", got)
	}
	if got := cp.MaxTurn(sess); got != 1 {
		t.Errorf("MaxTurn = %d, want 1: the write after the refused BeginTurn is not a turn", got)
	}
}

// What the store reports about a session is what a rewind list shows: its
// highest turn, and how many files each turn changed.
func TestCheckpointStoreReportsTheTurnsOfASession(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		writeWorktreeFile(t, root, name, "v0\n")
	}
	const sess = "turns-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
	reg.BeginTurn(sess, 2)
	execToolOK(t, reg, "read_file", map[string]any{"path": "b.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "b.txt", "content": "v2\n"})
	execToolOK(t, reg, "read_file", map[string]any{"path": "c.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "c.txt", "content": "v2\n"})
	reg.EndTurn()
	writeInTurn(t, reg, sess, 10, "d.txt", "v1\n")

	if got := cp.MaxTurn(sess); got != 10 {
		t.Errorf("MaxTurn = %d, want 10", got)
	}
	if got, want := cp.TurnCounts(sess), map[int]int{1: 1, 2: 2, 10: 1}; !equalCounts(got, want) {
		t.Errorf("TurnCounts = %v, want %v", got, want)
	}
	for turn, want := range map[int]int{1: 1, 2: 2, 5: 0, 10: 1} {
		if got := cp.TurnFileCount(sess, turn); got != want {
			t.Errorf("TurnFileCount(%d) = %d, want %d", turn, got, want)
		}
	}

	// Names in the session directory that are not a turn the store wrote, and
	// a turn it cannot open, do not become turns of the session.
	sessDir := filepath.Join(cp.Dir(), sess)
	writeWorktreeFile(t, sessDir, "11", "x")
	writeWorktreeFile(t, sessDir, "notes.txt", "x")
	if err := os.Symlink(t.TempDir(), filepath.Join(sessDir, "12")); err != nil {
		t.Fatal(err)
	}
	if got := cp.MaxTurn(sess); got != 10 {
		t.Errorf("MaxTurn with stray entries = %d, want 10", got)
	}
	if got, want := cp.TurnCounts(sess), map[int]int{1: 1, 2: 2, 10: 1}; !equalCounts(got, want) {
		t.Errorf("TurnCounts with stray entries = %v, want %v", got, want)
	}
	turn2 := filepath.Join(sessDir, "2")
	chmodDir(t, turn2, 0o000)
	if got, want := cp.TurnCounts(sess), map[int]int{1: 1, 10: 1}; !equalCounts(got, want) {
		t.Errorf("TurnCounts with an unreadable turn = %v, want %v", got, want)
	}
	if got := cp.MaxTurn(sess); got != 10 {
		t.Errorf("MaxTurn with an unreadable turn = %d, want 10", got)
	}
	checkEmptySessionReadings(t, reg, cp, sess)
}

// A session that is not there, one with no turns, and a store directory that is
// missing or not a directory all read as empty.
func checkEmptySessionReadings(t *testing.T, reg *tools.Registry, cp *tools.CheckpointStore, sess string) {
	t.Helper()
	if got := cp.MaxTurn("nosuch"); got != 0 {
		t.Errorf("MaxTurn of an unknown session = %d, want 0", got)
	}
	if got := cp.TurnCounts("nosuch"); got != nil {
		t.Errorf("TurnCounts of an unknown session = %v, want nil", got)
	}
	if plan, err := reg.PlanRestore("nosuch", 1); err != nil || len(plan.Files) != 0 {
		t.Errorf("PlanRestore of an unknown session = %+v, %v, want an empty plan", plan, err)
	}
	mkdirAll(t, filepath.Join(cp.Dir(), "empty-session"))
	if got := cp.MaxTurn("empty-session"); got != 0 {
		t.Errorf("MaxTurn of a session with no turns = %d, want 0", got)
	}
	if got := cp.TurnCounts("empty-session"); got != nil {
		t.Errorf("TurnCounts of a session with no turns = %v, want nil", got)
	}
	missing := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(t.TempDir(), "absent")})
	if got := missing.MaxTurn(sess); got != 0 {
		t.Errorf("MaxTurn with no store directory = %d, want 0", got)
	}
	if got := missing.TurnCounts(sess); got != nil {
		t.Errorf("TurnCounts with no store directory = %v, want nil", got)
	}
	baseFile := storeOverFile(t)
	if got := baseFile.MaxTurn(sess); got != 0 {
		t.Errorf("MaxTurn over a store path that is a file = %d, want 0", got)
	}
	if got := baseFile.TurnCounts(sess); got != nil {
		t.Errorf("TurnCounts over a store path that is a file = %v, want nil", got)
	}
}

// A turn that changed no file still takes its number: after a compaction the
// history no longer says how many turns came before, so the turns after it
// would otherwise be numbered over the files of earlier ones.
func TestKeepTurnNumbersATurnThatChangedNothing(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	for _, name := range []string{"a.txt", "b.txt"} {
		writeWorktreeFile(t, root, name, "v0\n")
	}
	const sess = "kept-session"
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

	if err := cp.KeepTurn(sess, 4); err != nil {
		t.Fatalf("KeepTurn(4): %v", err)
	}
	if got := cp.MaxTurn(sess); got != 4 {
		t.Fatalf("MaxTurn = %d, want 4: the turn that changed nothing counts", got)
	}
	if got := cp.TurnFileCount(sess, 4); got != 0 {
		t.Errorf("the kept turn has %d files, want none", got)
	}
	if got, want := cp.TurnCounts(sess), map[int]int{1: 1, 4: 0}; !equalCounts(got, want) {
		t.Errorf("TurnCounts = %v, want %v", got, want)
	}
	if err := cp.KeepTurn("quiet-session", 3); err != nil {
		t.Fatalf("KeepTurn on a session with no turn yet: %v", err)
	}
	if got := cp.MaxTurn("quiet-session"); got != 3 {
		t.Errorf("MaxTurn of the session kept before it changed a file = %d, want 3", got)
	}

	// The turn that follows is numbered after the kept one, and rewinding it
	// leaves the kept number in place.
	writeInTurn(t, reg, sess, 5, "b.txt", "v1\n")
	if got := cp.MaxTurn(sess); got != 5 {
		t.Fatalf("MaxTurn after turn 5 = %d, want 5", got)
	}
	plan, err := reg.PlanRestore(sess, 5)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if _, err := reg.ExecuteRestore(t.Context(), plan, true); err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if got := cp.MaxTurn(sess); got != 4 {
		t.Errorf("MaxTurn after rewinding turn 5 = %d, want the kept 4", got)
	}
	if got, rErr := os.ReadFile(filepath.Join(root, "b.txt")); rErr != nil || string(got) != "v0\n" {
		t.Errorf("b.txt = %q, %v, want the bytes from before turn 5", got, rErr)
	}
}

// Keeping a turn the store cannot address changes nothing, and a store path the
// store cannot use answers with an error instead of a turn number.
func TestKeepTurnRefusesWhatItCannotStore(t *testing.T) {
	t.Parallel()

	t.Run("names and turn numbers the store cannot address", func(t *testing.T) {
		t.Parallel()
		env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
		writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
		const sess = "kept-session"
		writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

		var nilStore *tools.CheckpointStore
		if err := nilStore.KeepTurn(sess, 2); err != nil {
			t.Errorf("nil store KeepTurn: %v", err)
		}
		disabled := tools.NewCheckpointStore(tools.CheckpointOptions{})
		if err := disabled.KeepTurn(sess, 2); err != nil {
			t.Errorf("store without a directory KeepTurn: %v", err)
		}
		for _, tc := range []struct {
			id   string
			turn int
		}{
			{"bad name", 2},
			{"", 2},
			{strings.Repeat("s", 129), 2},
			{sess, 0},
			{sess, -1},
		} {
			if err := cp.KeepTurn(tc.id, tc.turn); err != nil {
				t.Errorf("KeepTurn(%q, %d) = %v, want nothing stored", tc.id, tc.turn, err)
			}
		}
		if got := cp.MaxTurn(sess); got != 1 {
			t.Errorf("MaxTurn after the refused calls = %d, want 1", got)
		}
		if got, want := cp.TurnCounts(sess), map[int]int{1: 1}; !equalCounts(got, want) {
			t.Errorf("TurnCounts after the refused calls = %v, want %v", got, want)
		}
	})

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, base string)
	}{
		{"the store path is a regular file", func(t *testing.T, base string) {
			writeWorktreeFile(t, filepath.Dir(base), filepath.Base(base), "x")
		}},
		{"the session path is a regular file", func(t *testing.T, base string) {
			writeWorktreeFile(t, base, "kept-session", "x")
		}},
		{"the turn path is a regular file", func(t *testing.T, base string) {
			writeWorktreeFile(t, filepath.Join(base, "kept-session"), "2", "x")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := filepath.Join(t.TempDir(), "checkpoints")
			tc.prepare(t, base)
			store := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})

			if err := store.KeepTurn("kept-session", 2); err == nil {
				t.Error("KeepTurn reported success where it could not store the turn")
			}
			if got := store.MaxTurn("kept-session"); got != 0 {
				t.Errorf("MaxTurn after the refused KeepTurn = %d, want 0", got)
			}
		})
	}
}

// storeOverFile returns a store whose directory is a regular file.
func storeOverFile(t *testing.T) *tools.CheckpointStore {
	t.Helper()
	base := filepath.Join(t.TempDir(), "as-file")
	if err := os.WriteFile(base, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
}

// A rewind that starts at a turn gives up every turn from there on.
func TestCheckpointStoreDiscardsTurnsFrom(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	const sess = "discard-session"
	for turn := 1; turn <= 3; turn++ {
		writeInTurn(t, reg, sess, turn, "a.txt", "v"+strconv.Itoa(turn)+"\n")
	}

	if err := cp.DiscardTurnsFrom(sess, 2); err != nil {
		t.Fatalf("DiscardTurnsFrom: %v", err)
	}
	if got := turnNumbers(cp.TurnCounts(sess)); !slices.Equal(got, []int{1}) {
		t.Errorf("turns after discarding from 2 = %v, want turn 1 only", got)
	}
	if err := cp.DiscardTurnsFrom(sess, 1); err != nil {
		t.Fatalf("DiscardTurnsFrom: %v", err)
	}
	if got := cp.MaxTurn(sess); got != 0 {
		t.Errorf("MaxTurn after discarding from 1 = %d, want 0", got)
	}
}

// What later turns changed is from now on the work of the turn before them, with the content
// that the first of all these turns found.
func TestTurnsAreJoinedToTheOneBefore(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	const sess = "join-session"
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, "v0\n")
	}
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
	writeInTurn(t, reg, sess, 2, "a.txt", "v2\n")
	writeInTurn(t, reg, sess, 2, "c.txt", "v2\n")
	writeInTurn(t, reg, sess, 4, "b.txt", "v4\n")
	writeWorktreeFile(t, env.ws.WorktreeRoot, "c.txt", "of the user\n")
	writeInTurn(t, reg, sess, 5, "c.txt", "v5\n")

	if err := cp.JoinTurnsFrom(sess, 4); err != nil {
		t.Fatal(err)
	}
	if got, want := cp.TurnCounts(sess), map[int]int{1: 1, 2: 2, 3: 2}; !equalCounts(got, want) {
		t.Errorf("turns = %v, want %v", got, want)
	}
	if err := cp.JoinTurnsFrom(sess, 2); err != nil {
		t.Fatal(err)
	}
	if got, want := cp.TurnCounts(sess), map[int]int{1: 3}; !equalCounts(got, want) {
		t.Errorf("turns = %v, want %v", got, want)
	}

	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := unreachableReasons(plan.Files); len(got) != 1 || got["c.txt"] == "" {
		t.Errorf("files that do not go back = %v, want c.txt, which the user changed between", got)
	}
	if _, err := reg.ExecuteRestore(t.Context(), plan, false); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.txt": "v0\n", "b.txt": "v0\n", "c.txt": "v5\n"} {
		if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, name)); string(got) != want {
			t.Errorf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
	if err := cp.JoinTurnsFrom(sess, 1); err != nil || cp.MaxTurn(sess) != 0 {
		t.Errorf("the first turn has none before it, and %d are left (%v)", cp.MaxTurn(sess), err)
	}
}

// Deleting a session removes every turn of it and leaves the other sessions
// alone.
func TestCheckpointStoreDeletesASession(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	writeInTurn(t, reg, "gone", 1, "a.txt", "v1\n")
	writeInTurn(t, reg, "gone", 2, "a.txt", "v2\n")
	writeInTurn(t, reg, "other", 1, "a.txt", "v3\n")

	if err := cp.DeleteSession("gone"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(cp.Dir(), "gone")); !os.IsNotExist(err) {
		t.Errorf("session directory still there after DeleteSession: %v", err)
	}
	if got, want := cp.TurnCounts("other"), map[int]int{1: 1}; !equalCounts(got, want) {
		t.Errorf("another session's turns = %v, want %v", got, want)
	}
}

// Discarding and deleting ask nothing of a store they cannot reach: nothing to
// remove is not an error, and a store path that is not a directory is.
func TestCheckpointStoreDiscardAndDeleteWithoutAStore(t *testing.T) {
	t.Parallel()
	missing := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(t.TempDir(), "absent")})
	if err := missing.DiscardTurnsFrom("sess", 1); err != nil {
		t.Errorf("DiscardTurnsFrom with no store directory: %v", err)
	}
	if err := missing.DeleteSession("sess"); err != nil {
		t.Errorf("DeleteSession with no store directory: %v", err)
	}
	empty := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: t.TempDir()})
	if err := empty.DiscardTurnsFrom("nosuchsession", 1); err != nil {
		t.Errorf("DiscardTurnsFrom of an unknown session: %v", err)
	}
	if err := empty.DeleteSession("nosuchsession"); err != nil {
		t.Errorf("DeleteSession of an unknown session: %v", err)
	}
	broken := storeOverFile(t)
	if err := broken.DiscardTurnsFrom("sess", 1); err == nil {
		t.Error("DiscardTurnsFrom over a store path that is a file returned no error")
	}
	if err := broken.DeleteSession("sess"); err == nil {
		t.Error("DeleteSession over a store path that is a file returned no error")
	}
}

// A session entry that is not a directory cannot be read as one, but deleting
// the session still takes the entry away, and a link is removed without
// following it.
func TestCheckpointStoreDeletesEntriesThatAreNotDirectories(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "checkpoints")
	mkdirAll(t, filepath.Join(base, "other", "1"))
	writeWorktreeFile(t, base, "held", "x")
	outside := t.TempDir()
	writeWorktreeFile(t, outside, "keep.txt", "keep")
	if err := os.Symlink(outside, filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	store := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})

	if err := store.DiscardTurnsFrom("held", 1); err == nil {
		t.Error("DiscardTurnsFrom over a session path that is a file returned no error")
	}
	for _, name := range []string{"held", "linked"} {
		if err := store.DeleteSession(name); err != nil {
			t.Fatalf("DeleteSession(%s): %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(base, name)); !os.IsNotExist(err) {
			t.Errorf("the entry %s is still there: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Errorf("DeleteSession followed the link out of the store: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "other", "1")); err != nil {
		t.Errorf("another session was touched: %v", err)
	}
}

// A turn directory the process cannot empty is reported, not counted as gone.
func TestCheckpointStoreReportsATurnItCannotRemove(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "checkpoints")
	turnDir := filepath.Join(base, "sess", "1")
	mkdirAll(t, turnDir)
	writeWorktreeFile(t, turnDir, "manifest.json", `{"turn":1}`)
	chmodDir(t, turnDir, 0o500)
	store := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
	if err := store.DiscardTurnsFrom("sess", 1); err == nil {
		t.Error("DiscardTurnsFrom reported success for a turn directory it could not empty")
	}
	if _, err := os.Lstat(turnDir); err != nil {
		t.Errorf("the turn directory went away without its files: %v", err)
	}
}

// Retention asks nothing of a store it cannot open, and reports one it cannot
// read.
func TestCheckpointStorePruneSessionsWithoutAStore(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	empty := tools.NewCheckpointStore(tools.CheckpointOptions{})
	if removed, err := empty.PruneSessions(now); err != nil || len(removed) != 0 {
		t.Errorf("store without a directory PruneSessions = %v, %v", removed, err)
	}
	missing := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: filepath.Join(t.TempDir(), "absent")})
	if removed, err := missing.PruneSessions(now); err != nil || len(removed) != 0 {
		t.Errorf("store with no directory yet PruneSessions = %v, %v", removed, err)
	}
	if _, err := storeOverFile(t).PruneSessions(now); err == nil {
		t.Error("PruneSessions over a store path that is a file returned no error")
	}
}

// A session counts as touched when anything inside it was: the snapshot a turn
// wrote keeps it, even when the directories around it are older.
func TestCheckpointStorePruneKeepsASessionWithARecentSnapshot(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	base := filepath.Join(t.TempDir(), "checkpoints")
	for i := range 20 {
		// s100 is the newest of the plain sessions, s119 the oldest.
		age := 3*time.Hour + time.Duration(i)*time.Minute
		makeSession(t, base, "s"+strconv.Itoa(100+i), age, age, now)
	}
	makeSession(t, base, "fresh", 4*time.Hour, time.Minute, now)

	cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: base})
	removed, err := cp.PruneSessions(now)
	if err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}
	kept := sessionNames(t, base)
	if !slices.Contains(kept, "fresh") {
		t.Errorf("the session with a freshly written snapshot was pruned: %v (removed %v)", kept, removed)
	}
	if slices.Contains(kept, "s119") {
		t.Errorf("the oldest session survived: %v", kept)
	}
	if len(kept) != 20 {
		t.Errorf("kept %d sessions, want 20: %v", len(kept), kept)
	}
}

// makeSession writes a session with one sparse snapshot, older than now by the
// two ages given.
func makeSession(t *testing.T, base, id string, dirAge, blobAge time.Duration, now time.Time) {
	t.Helper()
	turnDir := filepath.Join(base, id, "1")
	mkdirAll(t, turnDir)
	blob := filepath.Join(turnDir, "0.blob")
	if err := os.WriteFile(blob, []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, age := range map[string]time.Duration{
		blob:                    blobAge,
		turnDir:                 dirAge,
		filepath.Join(base, id): dirAge,
	} {
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
}

func sessionNames(t *testing.T, base string) []string {
	t.Helper()
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// A store the process cannot write to must not fail the change the model asked
// for: the file is written, and the user is told the snapshots are missing.
func TestCheckpointStoreWarnsWhenItsDirectoryCannotBeUsed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, defaultDir, sess string) string
	}{
		{"the session directory is a regular file", breakSessionAsFile},
		{"the session directory has no permissions", breakSessionPermissions},
		{"the store directory has no permissions", breakStorePermissions},
		{"the store cannot be reached through its parent", breakReachedParent},
		{"the store cannot be created in a read-only parent", breakReadOnlyParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			const sess = "warned-session"
			dir := tc.prepare(t, filepath.Join(env.ws.ProjectStateDir, "checkpoints"), sess)
			var warns warningLog
			cp := tools.NewCheckpointStore(tools.CheckpointOptions{Dir: dir, OnWarning: warns.add})
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")

			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

			if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); err != nil || string(got) != "v1\n" {
				t.Fatalf("the change was not written: %q, %v", got, err)
			}
			if !strings.Contains(warns.text(), "checkpoint: ") {
				t.Errorf("no checkpoint warning was reported: %q", warns.text())
			}
			if got := cp.TurnFileCount(sess, 1); got != 0 {
				t.Errorf("TurnFileCount = %d, want 0", got)
			}
			if plan, err := reg.PlanRestore(sess, 1); err == nil && plan.RestorableCount() != 0 {
				t.Errorf("PlanRestore offered %d files from an unusable store", plan.RestorableCount())
			}
		})
	}
}

func breakSessionAsFile(t *testing.T, defaultDir, sess string) string {
	t.Helper()
	writeWorktreeFile(t, defaultDir, sess, "not a directory")
	return defaultDir
}

func breakSessionPermissions(t *testing.T, defaultDir, sess string) string {
	t.Helper()
	dir := filepath.Join(defaultDir, sess)
	mkdirAll(t, dir)
	chmodDir(t, dir, 0o000)
	return defaultDir
}

func breakStorePermissions(t *testing.T, defaultDir, _ string) string {
	t.Helper()
	mkdirAll(t, defaultDir)
	chmodDir(t, defaultDir, 0o000)
	return defaultDir
}

func breakReachedParent(t *testing.T, _, _ string) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "locked")
	mkdirAll(t, parent)
	chmodDir(t, parent, 0o000)
	return filepath.Join(parent, "checkpoints")
}

func breakReadOnlyParent(t *testing.T, _, _ string) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "readonly")
	mkdirAll(t, parent)
	chmodDir(t, parent, 0o500)
	return filepath.Join(parent, "checkpoints")
}

// Manifest files that are not what the store wrote are reported and left
// alone: the change is still made, and a rewind refuses rather than guess.
func TestCheckpointStoreWarnsWhenTheManifestIsDamaged(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, turnDir string)
		want   string
	}{
		{"the manifest is a directory", damageManifestDir, "manifest.json is not a regular file"},
		{"the manifest is not a record", damageManifestGarbage, "manifest unreadable"},
		{"the manifest belongs to another turn", damageManifestOtherTurn, "manifest turn 7 does not match directory 1"},
		{"the manifest is over the size limit", damageManifestTooBig, "manifest.json exceeds"},
		{"the manifest cannot be opened", damageManifestUnreadable, "manifest unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, reg, cp, warns := damagedStore(t, tc.damage)
			const sess = "damaged-session"

			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

			checkDamagedWrite(t, env, cp, sess, warns.text(), "manifest unreadable")
			if !strings.Contains(warns.text(), tc.want) {
				t.Errorf("warnings = %q, want one saying %q", warns.text(), tc.want)
			}
			plan, err := reg.PlanRestore(sess, 1)
			if err == nil {
				t.Fatalf("PlanRestore = %+v, want an error for an unreadable turn", plan)
			}
			if !strings.Contains(err.Error(), "turn 1 manifest") {
				t.Errorf("PlanRestore error = %v, want it to name turn 1", err)
			}
		})
	}
}

// A snapshot name that is taken by a directory is reported the same way, and
// the turn stays empty rather than holding an entry it could not fill.
func TestCheckpointStoreWarnsWhenABlobNameIsTaken(t *testing.T) {
	t.Parallel()
	env, reg, cp, warns := damagedStore(t, func(t *testing.T, turnDir string) {
		mkdirAll(t, filepath.Join(turnDir, "0.blob"))
	})
	const sess = "damaged-session"

	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")

	checkDamagedWrite(t, env, cp, sess, warns.text(), "write snapshot failed: refusing to overwrite non-regular checkpoint file 0.blob")
	if plan, err := reg.PlanRestore(sess, 1); err != nil || len(plan.Files) != 0 {
		t.Errorf("PlanRestore = %+v, %v, want nothing to restore", plan, err)
	}
}

// damagedStore returns a registry whose turn 1 directory has been damaged.
func damagedStore(t *testing.T, damage func(t *testing.T, turnDir string)) (*testSuiteEnv, *tools.Registry, *tools.CheckpointStore, *warningLog) {
	t.Helper()
	env := setupTestSuiteEnv(t, "acceptEdits")
	warns := &warningLog{}
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{
		Dir:       filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
		OnWarning: warns.add,
	})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
	turnDir := filepath.Join(cp.Dir(), "damaged-session", "1")
	mkdirAll(t, turnDir)
	damage(t, turnDir)
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", "v0\n")
	return env, reg, cp, warns
}

// checkDamagedWrite says the change was written, the warning names the store
// and the turn kept nothing.
func checkDamagedWrite(t *testing.T, env *testSuiteEnv, cp *tools.CheckpointStore, sess, warnings, want string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(env.ws.WorktreeRoot, "a.txt")); err != nil || string(got) != "v1\n" {
		t.Fatalf("the change was not written: %q, %v", got, err)
	}
	if !strings.Contains(warnings, "checkpoint: "+want) {
		t.Errorf("warnings = %q, want one saying %q", warnings, want)
	}
	if got := cp.TurnFileCount(sess, 1); got != 0 {
		t.Errorf("TurnFileCount = %d, want 0", got)
	}
}

func damageManifestDir(t *testing.T, turnDir string) {
	t.Helper()
	mkdirAll(t, filepath.Join(turnDir, "manifest.json"))
}

func damageManifestGarbage(t *testing.T, turnDir string) {
	t.Helper()
	writeWorktreeFile(t, turnDir, "manifest.json", "{not json")
}

func damageManifestOtherTurn(t *testing.T, turnDir string) {
	t.Helper()
	writeWorktreeFile(t, turnDir, "manifest.json", `{"turn":7,"next_seq":0,"entries":[]}`)
}

func damageManifestTooBig(t *testing.T, turnDir string) {
	t.Helper()
	writeWorktreeFile(t, turnDir, "manifest.json", strings.Repeat(" ", 2<<20+1))
}

func damageManifestUnreadable(t *testing.T, turnDir string) {
	t.Helper()
	writeWorktreeFile(t, turnDir, "manifest.json", `{"entries":[]}`)
	chmodDir(t, filepath.Join(turnDir, "manifest.json"), 0o000)
}

// A file larger than the session limit cannot be snapshotted at all, and the
// rewind says it has no copy of it.
func TestCheckpointSessionLimitSkipsAFileLargerThanIt(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	var warns warningLog
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{
		Dir:             filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
		MaxSessionBytes: 100,
		MaxFileBytes:    4096,
		OnWarning:       warns.add,
	})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", strings.Repeat("A", 400))

	writeInTurn(t, reg, "cap-session", 1, "a.txt", "v1\n")

	if got := warns.text(); !strings.Contains(got, "400 bytes exceeds 100-byte session limit") {
		t.Errorf("warnings = %q, want the session limit named", got)
	}
	plan, err := reg.PlanRestore("cap-session", 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Files) != 1 || plan.Files[0].Restorable || plan.Files[0].Reason != "file exceeded checkpoint size limit" {
		t.Errorf("plan = %+v, want one file refused for its size", plan.Files)
	}
}

// The oldest turns are given up first when a new snapshot does not fit, and the
// warning names the turns it took, in MiB when the limit is whole MiB.
func TestCheckpointSessionBudgetEvictsTheOldestTurns(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	cpDir := filepath.Join(env.ws.ProjectStateDir, "checkpoints")
	big := strings.Repeat("A", 600<<10)
	const sess = "mib-session"
	first := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{Dir: cpDir})
	})
	for i, name := range []string{"f1.txt", "f2.txt"} {
		writeWorktreeFile(t, env.ws.WorktreeRoot, name, big)
		writeInTurn(t, first, sess, i+1, name, "v1\n")
	}

	// The same session with a 1 MiB cap: the third turn pushes both older turns
	// out.
	var warns warningLog
	second := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Checkpoints = tools.NewCheckpointStore(tools.CheckpointOptions{
			Dir:             cpDir,
			MaxSessionBytes: 1 << 20,
			OnWarning:       warns.add,
		})
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "f3.txt", big)
	writeInTurn(t, second, sess, 3, "f3.txt", "v1\n")

	if got := warns.text(); !strings.Contains(got, "evicted turns 1-2 snapshots to stay within 1 MiB session limit") {
		t.Errorf("warnings = %q, want turns 1-2 evicted under a 1 MiB limit", got)
	}
	plan, err := second.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	reasons := unreachableReasons(plan.Files)
	for _, name := range []string{"f1.txt", "f2.txt"} {
		if reasons[name] != "checkpoint evicted (session size limit)" {
			t.Errorf("%s = %v, want it reported as evicted", name, reasons[name])
		}
	}
	if reasons["f3.txt"] != "" {
		t.Errorf("the newest turn is not restorable: %v", reasons)
	}
}

// Evicting a turn gives up the snapshots it holds, not the entries of the files
// it created: a rewind can still delete those while it reports the changed ones
// as gone.
func TestCheckpointEvictionKeepsTheCreatedFilesOfTheTurn(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	var warns warningLog
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{
		Dir:             filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
		MaxSessionBytes: 1000,
		OnWarning:       warns.add,
	})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
	root := env.ws.WorktreeRoot
	const sess = "evict-session"
	writeWorktreeFile(t, root, "a.txt", strings.Repeat("A", 600))

	reg.BeginTurn(sess, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "a.txt"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "v1\n"})
	execToolOK(t, reg, "write_file", map[string]any{"path": "b.txt", "content": "created\n"})
	reg.EndTurn()

	writeWorktreeFile(t, root, "c.txt", strings.Repeat("C", 600))
	writeInTurn(t, reg, sess, 2, "c.txt", "v2\n")

	if got := warns.text(); !strings.Contains(got, "evicted turn 1 snapshot to stay within 1000 bytes session limit") {
		t.Errorf("warnings = %q, want turn 1's snapshot evicted under a 1000-byte limit", got)
	}
	if got := cp.TurnFileCount(sess, 1); got != 2 {
		t.Errorf("turn 1 has %d entries, want 2: eviction drops the snapshot, not the entry", got)
	}
	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	reasons := unreachableReasons(plan.Files)
	if reasons["a.txt"] != "checkpoint evicted (session size limit)" {
		t.Errorf("a.txt = %q, want it reported as evicted", reasons["a.txt"])
	}
	if reasons["b.txt"] != "" {
		t.Errorf("b.txt = %q, want the file turn 1 created still restorable", reasons["b.txt"])
	}
	out, err := reg.ExecuteRestore(t.Context(), plan, true)
	if err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if !slices.Equal(out.Deleted, []string{"b.txt"}) || len(out.Skipped) != 1 {
		t.Errorf("outcome = %+v, want b.txt deleted and a.txt skipped", out)
	}
	if _, err := os.Lstat(filepath.Join(root, "b.txt")); !os.IsNotExist(err) {
		t.Errorf("the file turn 1 created is still there: %v", err)
	}
	if got, rErr := os.ReadFile(filepath.Join(root, "a.txt")); rErr != nil || string(got) != "v1\n" {
		t.Errorf("a.txt = %q, %v, want the turn's bytes left alone", got, rErr)
	}
}

// A snapshot file the user removed from the store still counts at the size the
// manifest recorded, so the budget stays honest.
func TestCheckpointMissingSnapshotCountsAtItsRecordedSize(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	var warns warningLog
	cp := tools.NewCheckpointStore(tools.CheckpointOptions{
		Dir:             filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
		MaxSessionBytes: 1000,
		OnWarning:       warns.add,
	})
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
	const sess = "gone-session"
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", strings.Repeat("A", 600))
	writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
	if err := os.RemoveAll(filepath.Join(cp.Dir(), sess, "1", "0.blob")); err != nil {
		t.Fatal(err)
	}

	writeWorktreeFile(t, env.ws.WorktreeRoot, "b.txt", strings.Repeat("B", 600))
	writeInTurn(t, reg, sess, 2, "b.txt", "v2\n")

	if got := warns.text(); !strings.Contains(got, "evicted turn 1 snapshot to stay within 1000 bytes session limit") {
		t.Errorf("warnings = %q, want turn 1 evicted under a 1000-byte limit", got)
	}
	plan, err := reg.PlanRestore(sess, 1)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	reasons := unreachableReasons(plan.Files)
	if reasons["a.txt"] != "checkpoint evicted (session size limit)" {
		t.Errorf("a.txt = %v, want it evicted", reasons)
	}
	if reasons["b.txt"] != "" {
		t.Errorf("b.txt = %v, want it restorable once the older turn was given up", reasons)
	}
}

// An older turn kode cannot read is left out of the accounting instead of
// blocking the new snapshot.
func TestCheckpointUnreadableOlderTurnDoesNotBlockANewSnapshot(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, turnDir string)
	}{
		{"the turn directory cannot be opened", func(t *testing.T, turnDir string) {
			chmodDir(t, turnDir, 0o000)
		}},
		{"the manifest is not a record", func(t *testing.T, turnDir string) {
			writeWorktreeFile(t, turnDir, "manifest.json", "{not json")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			var warns warningLog
			cp := tools.NewCheckpointStore(tools.CheckpointOptions{
				Dir:             filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
				MaxSessionBytes: 1000,
				OnWarning:       warns.add,
			})
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
			const sess = "closed-session"
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.txt", strings.Repeat("A", 400))
			writeInTurn(t, reg, sess, 1, "a.txt", "v1\n")
			tc.damage(t, filepath.Join(cp.Dir(), sess, "1"))

			writeWorktreeFile(t, env.ws.WorktreeRoot, "b.txt", strings.Repeat("B", 400))
			writeInTurn(t, reg, sess, 2, "b.txt", "v2\n")

			if got := cp.TurnFileCount(sess, 2); got != 1 {
				t.Errorf("turn 2 file count = %d, want 1", got)
			}
			if got := warns.text(); strings.Contains(got, "evicted") || strings.Contains(got, "skipped snapshotting b.txt") {
				t.Errorf("warnings = %q, want the new snapshot stored without eviction", got)
			}
			plan, err := reg.PlanRestore(sess, 2)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			if reason := unreachableReasons(plan.Files)["b.txt"]; reason != "" {
				t.Errorf("b.txt = %q, want the new snapshot still restorable", reason)
			}
		})
	}
}

// How much a session keeps: at most 4096 files per turn and 1000 turns.
func TestCheckpointTurnLimitsTrimTheOldest(t *testing.T) {
	t.Parallel()

	t.Run("a turn stops at 4096 files", func(t *testing.T) {
		t.Parallel()
		env := setupTestSuiteEnv(t, "acceptEdits")
		var warns warningLog
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{
			Dir:       filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
			OnWarning: warns.add,
		})
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
		const sess = "wide-session"
		writeWideManifest(t, filepath.Join(cp.Dir(), sess, "1"), 4096)
		writeWorktreeFile(t, env.ws.WorktreeRoot, "new.txt", "v0\n")

		writeInTurn(t, reg, sess, 1, "new.txt", "v1\n")

		if got := warns.text(); !strings.Contains(got, "checkpoint: turn 1 reached 4096-file snapshot cap") {
			t.Errorf("warnings = %q, want the per-turn cap reported", got)
		}
		if got := cp.TurnFileCount(sess, 1); got != 4096 {
			t.Errorf("turn 1 file count = %d, want 4096", got)
		}
	})

	t.Run("the turn being written is never given up", func(t *testing.T) {
		t.Parallel()
		env := setupTestSuiteEnv(t, "acceptEdits")
		var warns warningLog
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{
			Dir:       filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
			OnWarning: warns.add,
		})
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
		const sess = "rewound-session"
		for turn := 1; turn <= 1002; turn++ {
			mkdirAll(t, filepath.Join(cp.Dir(), sess, strconv.Itoa(turn)))
		}
		writeWorktreeFile(t, env.ws.WorktreeRoot, "again.txt", "v0\n")

		writeInTurn(t, reg, sess, 1, "again.txt", "v1\n")

		if got := warns.text(); !strings.Contains(got, "checkpoint: evicted 2 oldest turn checkpoints (turn count limit)") {
			t.Errorf("warnings = %q, want two turns given up under the turn count limit", got)
		}
		if got := cp.TurnFileCount(sess, 1); got != 1 {
			t.Errorf("the turn being written has %d files, want 1", got)
		}
		for _, gone := range []string{"2", "3"} {
			if _, err := os.Lstat(filepath.Join(cp.Dir(), sess, gone)); !os.IsNotExist(err) {
				t.Errorf("turn %s is still there: %v", gone, err)
			}
		}
	})

	t.Run("a session keeps 1000 turns", func(t *testing.T) {
		t.Parallel()
		env := setupTestSuiteEnv(t, "acceptEdits")
		var warns warningLog
		cp := tools.NewCheckpointStore(tools.CheckpointOptions{
			Dir:       filepath.Join(env.ws.ProjectStateDir, "checkpoints"),
			OnWarning: warns.add,
		})
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) { o.Checkpoints = cp })
		const sess = "long-session"
		for turn := 1; turn <= 1000; turn++ {
			mkdirAll(t, filepath.Join(cp.Dir(), sess, strconv.Itoa(turn)))
		}
		writeWorktreeFile(t, env.ws.WorktreeRoot, "many.txt", "v0\n")

		writeInTurn(t, reg, sess, 1001, "many.txt", "v1\n")

		if got := warns.text(); !strings.Contains(got, "checkpoint: evicted 1 oldest turn checkpoints (turn count limit)") {
			t.Errorf("warnings = %q, want the turn count limit reported", got)
		}
		if _, err := os.Lstat(filepath.Join(cp.Dir(), sess, "1")); !os.IsNotExist(err) {
			t.Errorf("the oldest turn directory is still there: %v", err)
		}
		counts := cp.TurnCounts(sess)
		if len(counts) != 1000 {
			t.Errorf("session keeps %d turns, want 1000", len(counts))
		}
		if counts[1001] != 1 {
			t.Errorf("the new turn has %d files, want 1", counts[1001])
		}
	})
}

// writeWideManifest writes a turn manifest that already holds count absent
// files.
func writeWideManifest(t *testing.T, turnDir string, count int) {
	t.Helper()
	entries := make([]map[string]any, 0, count)
	for i := range count {
		entries = append(entries, map[string]any{
			"rel_path":  "f" + strconv.Itoa(i) + ".txt",
			"pre_state": "absent",
		})
	}
	raw, err := json.Marshal(map[string]any{"turn": 1, "next_seq": count, "entries": entries})
	if err != nil {
		t.Fatal(err)
	}
	writeWorktreeFile(t, turnDir, "manifest.json", string(raw))
}

// A change kode could not write is not a change: no snapshot of it is left
// behind, and a rewind does not offer it.
func TestCheckpointKeepsNoSnapshotOfAChangeThatFailed(t *testing.T) {
	t.Parallel()
	env, reg, cp := newCheckpointTestRegistry(t, tools.CheckpointOptions{})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "rodir/a.txt", "v0\n")
	chmodDir(t, filepath.Join(root, "rodir"), 0o555)
	const sess = "failed-write"
	reg.BeginTurn(sess, 1)
	execToolOK(t, reg, "read_file", map[string]any{"path": "rodir/a.txt"})
	out, err := reg.Execute(t.Context(), "write_file", mustJSON(t, map[string]any{
		"path": "rodir/a.txt", "content": "v1\n",
	}))
	reg.EndTurn()
	if err != nil || !out.IsError {
		t.Fatalf("write_file into a read-only directory = %+v, %v, want a refusal", out, err)
	}
	if got, rErr := os.ReadFile(filepath.Join(root, "rodir", "a.txt")); rErr != nil || string(got) != "v0\n" {
		t.Fatalf("a.txt = %q, %v, want the bytes from before the attempt", got, rErr)
	}
	if got := cp.TurnFileCount(sess, 1); got != 0 {
		t.Errorf("the turn has %d snapshot entries, want none", got)
	}
	if plan, err := reg.PlanRestore(sess, 1); err != nil || len(plan.Files) != 0 {
		t.Errorf("PlanRestore = %+v, %v, want nothing to restore", plan, err)
	}
}
