package memory_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMemoryUpsertPinInAutoModeWritesWithoutAskingAndShowsTheLine(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		approver *fakeApprover
	}{
		{"interactive", &fakeApprover{canAnswer: true, approve: false}},
		// -p with --permission-mode auto: no one can answer, auto rules apply.
		{"headless", &fakeApprover{canAnswer: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newMemoryToolsFixture(t, tc.approver, nil)
			ctx := modeContext(t, f.ws, "auto")

			out, err := f.upsert.Execute(ctx, pinArgs("OrderService"))
			if err != nil || out.IsError {
				t.Fatalf("memory_upsert = (%+v, %v)", out, err)
			}
			if len(tc.approver.prompts) != 0 {
				t.Fatalf("auto mode asked to pin: %+v", tc.approver.prompts)
			}
			wantLine := "- OrderService uses_db PostgreSQL 17: partitioned by tenant_id"
			if text, lines, err := f.pinned.Load(); err != nil || lines != 1 || text != wantLine {
				t.Fatalf("MEMORY.md = (%q, %d, %v)", text, lines, err)
			}
			if len(f.autoPins) != 1 || f.autoPins[0] != wantLine {
				t.Fatalf("auto pin notices = %q, want the pinned line", f.autoPins)
			}
			if !strings.Contains(out.Summary, "pinned to MEMORY.md") {
				t.Fatalf("status %q must say pinned", out.Summary)
			}
		})
	}
}

func TestMemoryUpsertPinOutsideAutoModeStillAsks(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"default", "acceptEdits"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			approver := &fakeApprover{canAnswer: true, approve: true}
			f := newMemoryToolsFixture(t, approver, nil)
			if _, err := f.upsert.Execute(modeContext(t, f.ws, mode), pinArgs("OrderService")); err != nil {
				t.Fatal(err)
			}
			if len(approver.prompts) != 1 || len(f.autoPins) != 0 {
				t.Fatalf("prompts %d, auto pins %q: want the pin asked", len(approver.prompts), f.autoPins)
			}
		})
	}
}

func TestAutoModePinIsScrubbedAndCapped(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, &fakeApprover{}, nil)
	ctx := modeContext(t, f.ws, "auto")

	secret := "sk-" + strings.Repeat("a1", 12)
	raw, _ := json.Marshal(map[string]any{
		"subject": "Deploy", "relation": "uses_key", "object": secret, "pin_to_memory_md": true,
	})
	if _, err := f.upsert.Execute(ctx, raw); err != nil {
		t.Fatal(err)
	}
	text, _, err := f.pinned.Load()
	if err != nil || strings.Contains(text, secret) || len(f.autoPins) != 1 || strings.Contains(f.autoPins[0], secret) {
		t.Fatalf("MEMORY.md %q, notices %q: the credential must be redacted", text, f.autoPins)
	}

	full := strings.TrimSuffix(strings.Repeat("- filler\n", 150), "\n")
	if _, err := f.pinned.Save(full); err != nil {
		t.Fatal(err)
	}
	out, err := f.upsert.Execute(ctx, pinArgs("OverCap"))
	if err != nil || !strings.Contains(out.Summary, "not pinned") {
		t.Fatalf("pin past 150 lines = (%+v, %v), want refused", out, err)
	}
	if _, lines, _ := f.pinned.Load(); lines != 150 {
		t.Fatalf("MEMORY.md has %d lines, want the cap kept", lines)
	}
}

func TestMemoryToolsSayTheyAreTheOnlyPersistentMemory(t *testing.T) {
	t.Parallel()
	f := newMemoryToolsFixture(t, &fakeApprover{}, nil)
	upsert := f.upsert.Spec().Description
	for _, want := range []string{"only persistent memory across sessions", "never write memory files", "~/.claude"} {
		if !strings.Contains(upsert, want) {
			t.Errorf("memory_upsert description %q is missing %q", upsert, want)
		}
	}
	if search := f.search.Spec().Description; !strings.Contains(search, "persistent memory") {
		t.Errorf("memory_search description %q must name it kode's persistent memory", search)
	}
	// Both descriptions are in every session's cached prefix: the guidance
	// may add about 120 bytes to the 372 they had, no more.
	if n := len(upsert) + len(f.search.Spec().Description); n > 500 {
		t.Errorf("memory tool descriptions are %d bytes, want at most 500", n)
	}
}
