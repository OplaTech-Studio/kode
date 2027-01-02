package ui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

const sampleDiff = "main.go · +2 -1\n@@ -1,3 +1,4 @@ package main\n func main() {\n-\told()\n+\tnew()\n+# not a heading, **not bold**\n }\n\\ No newline at end of file\n\nz.txt · deleted\n"

// A diff is shown as it is, a unit for each line, so that a comment names the
// line it is on; Markdown in it stays text.
func TestLayoutDiffKeepsEveryLine(t *testing.T) {
	t.Parallel()
	rows, rowUnit, units := layoutDiff(NewStyles(true), sampleDiff, 60)
	lines := strings.Split(strings.TrimSuffix(sampleDiff, "\n"), "\n")
	if len(units) != len(lines) || len(rows) != len(lines) || len(rowUnit) != len(rows) {
		t.Fatalf("%d units and %d rows for %d lines", len(units), len(rows), len(lines))
	}
	for i, u := range units {
		if want := strings.ReplaceAll(lines[i], "\t", "    "); u.start != i+1 || u.end != i+1 || rows[u.row0] != want || u.blank != (want == "") {
			t.Errorf("unit %d = %+v %q, want %q", i, u, rows[u.row0], want)
		}
	}
}

func TestLayoutDiffColoursLines(t *testing.T) {
	t.Parallel()
	st := NewStyles(false)
	rows, _, _ := layoutDiff(st, sampleDiff, 60)
	for i, want := range []string{
		st.Bold("main.go · +2 -1"), st.Dim("@@ -1,3 +1,4 @@ package main"), " func main() {",
		st.DiffDel("-    old()"), st.DiffAdd("+    new()"), st.DiffAdd("+# not a heading, **not bold**"), " }",
		`\ No newline at end of file`, "", st.Bold("z.txt · deleted"),
	} {
		if rows[i] != want {
			t.Errorf("row %d = %q, want %q", i, rows[i], want)
		}
	}
}

func TestLayoutDiffWrapsAndCutsLongLines(t *testing.T) {
	t.Parallel()
	rows, _, units := layoutDiff(NewStyles(true), "+"+strings.Repeat("x", 50)+"\n+"+strings.Repeat("y", 5000)+"\n+\x1b]0;evil\a\n", 40)
	if u := units[0]; u.row1-u.row0 != 2 || rows[0]+strings.TrimPrefix(rows[1], lineGoesOn) != "+"+strings.Repeat("x", 50) {
		t.Errorf("a long line takes %d rows: %q", units[0].row1, rows[:2])
	}
	if last := rows[units[1].row1-1]; !strings.HasSuffix(strings.ReplaceAll(strings.Join(rows[units[1].row0:units[1].row1], ""), lineGoesOn, ""), "… 3001 more characters") {
		t.Errorf("a very long line ends with %q", last)
	}
	if got := rows[units[2].row0]; strings.ContainsAny(got, "\x1b\a") {
		t.Errorf("control characters reach the terminal: %q", got)
	}
}

func TestDiffInTheArtifactViewer(t *testing.T) {
	t.Parallel()
	src := NewDiffSource("worktree a", "2 files · +2 -1", sampleDiff)
	src.Applies, src.Closing = true, ", then more to choose"
	v, err := newArtifactView(NewStyles(true), src, false)
	if err != nil {
		t.Fatal(err)
	}
	v.resize(100, 20)
	screen := strings.Join(v.render(), "\n")
	if !strings.Contains(screen, "Diff · worktree a · 2 files · +2 -1") || strings.Contains(screen, "revision") {
		t.Errorf("screen:\n%s", screen)
	}
	// v has no revisions to open; the cursor goes to the added lines, over two
	// of them, and leaves a comment.
	if _, err := keys(v, text("v"), key(keyDown), key(keyDown), key(keyDown), key(keyDown), text("J"), text("c"), text("why"), key(keyEnter)); err != nil {
		t.Fatal(err)
	}
	got, err := src.Comments()
	if err != nil || len(got) != 1 {
		t.Fatalf("comments = %+v, %v", got, err)
	}
	if c := got[0]; c.LineStart != 5 || c.LineEnd != 6 || c.Quote != "+\tnew()\n+# not a heading, **not bold**" || c.Body != "why" {
		t.Errorf("comment = %+v", c)
	}
	v.resize(60, 15)
	if rows := strings.Split(rendered(v), "\n"); !strings.Contains(rows[len(rows)-1], "a apply · s send 1 comment · q close, then more to choose") {
		t.Errorf("the last row is %q", rows[len(rows)-1])
	}
	if done, _ := keys(v, text("q")); !done || v.decision.Action != ArtifactClosed {
		t.Errorf("q does not close the viewer: %+v", v.decision)
	}
	if done, _ := keys(v, text("a")); !done || v.decision.Action != ArtifactApply {
		t.Errorf("a does not apply the diff: %+v", v.decision)
	}
	// One that is in the files already has nothing to apply.
	src.Applies = false
	if v, err = newArtifactView(NewStyles(true), src, false); err != nil {
		t.Fatal(err)
	}
	v.resize(100, 20)
	if done, _ := keys(v, text("a")); done || strings.Contains(rendered(v), "a apply") {
		t.Error("a applies what nobody offers to")
	}
}

func TestDiffSourceComments(t *testing.T) {
	t.Parallel()
	d := NewDiffSource("n", "s", "one\ntwo\n")
	for _, bad := range []ArtifactComment{{LineStart: 0, LineEnd: 1}, {LineStart: 2, LineEnd: 9}, {LineStart: 2, LineEnd: 1}} {
		if d.AddComment(bad) == nil {
			t.Errorf("a comment on lines %d-%d was taken", bad.LineStart, bad.LineEnd)
		}
	}
	for _, body := range []string{"a", "b"} {
		if err := d.AddComment(ArtifactComment{LineStart: 1, LineEnd: 1, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	first := func() ArtifactComment { c, _ := d.Comments(); return c[0] }
	if err := d.EditComment(first().ID, "a2"); err != nil || first().Body != "a2" {
		t.Errorf("edit: %v, %+v", err, first())
	}
	if err := d.ResolveComment(first().ID, true); err != nil || !first().Resolved {
		t.Errorf("resolve: %v, %+v", err, first())
	}
	if err := d.DeleteComment(first().ID); err != nil || first().Body != "b" {
		t.Errorf("delete: %v, %+v", err, first())
	}
	if d.EditComment("1", "x") == nil {
		t.Error("a deleted comment was edited")
	}
}

// Resizing lays the diff out again, so the largest one shown must not make
// the terminal wait. That it takes no more for a line of a long diff than for one
// of a short diff says so on a busy machine too.
func TestLayoutDiffOfTheLargestDiffIsQuick(t *testing.T) {
	// Not in parallel, as it takes the time.
	const line = "+\tsome code of a usual width { return x }\n"
	perLine := func(lines int) time.Duration {
		text := strings.Repeat(line, lines)
		best := time.Hour
		for range 3 {
			start := time.Now()
			layoutDiff(NewStyles(false), text, 120)
			best = min(best, time.Since(start)/time.Duration(lines))
		}
		return best
	}
	short, long := perLine(1<<10), perLine(1<<20/len(line))
	if long > 8*short+20*time.Microsecond {
		t.Errorf("a line takes %s in the largest diff and %s in a short one", long, short)
	}
	t.Logf("%s and %s for a line", long, short)
}

func TestDiffTextHasHunksWithoutFileNames(t *testing.T) {
	t.Parallel()
	hunks, added, deleted := DiffText("a\nb\n--- c\n", "a\nB\nnew\n--- c\n")
	if want := "@@ -1,3 +1,4 @@\n a\n-b\n+B\n+new\n --- c\n"; hunks != want || added != 2 || deleted != 1 {
		t.Errorf("DiffText = %q, +%d -%d, want %q", hunks, added, deleted, want)
	}
	if hunks, added, deleted = DiffText("", "x\n"); hunks != "@@ -0,0 +1,1 @@\n+x\n" || added != 1 || deleted != 0 {
		t.Errorf("a new file: %q, +%d -%d", hunks, added, deleted)
	}
}

// A line of the file that the view breaks does not look like two lines of it.
func TestALongLineOfADiffBreaksBetweenWords(t *testing.T) {
	t.Parallel()
	line := "This is a small stub holding a plan and these notes, nothing more."
	for name, rows := range map[string][]string{
		"1 + ": changedRows(changedLines("", line), 44, NewStyles(true)),
		"+":    first(layoutDiff(NewStyles(true), "+"+line, 40)),
	} {
		if want := []string{name + "This is a small stub holding a plan ", strings.Repeat(" ", len(name)-len("+")+len(name)/4) + "↳ and these notes, nothing more."}; !slices.Equal(rows[:2], want) {
			t.Errorf("%s: %q, want %q", name, rows, want)
		}
	}
	for _, row := range wrapDiffLine("+"+strings.Repeat("ê", 100), 20) {
		if uniseg.StringWidth(row) > 20 {
			t.Errorf("a word without a break is %d columns wide", uniseg.StringWidth(row))
		}
	}
}

func first(rows []string, _ []int, _ []artifactUnit) []string { return rows }
