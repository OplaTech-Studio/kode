package main

import (
	"strings"
	"testing"
)

func readPatch(patch string, limit int) gitChanges {
	d := diffLayout{limit: limit}
	d.layOut(splitPatch(patch))
	return d.changes()
}

func TestReadPatch(t *testing.T) {
	t.Parallel()
	const patch = `diff --git a/dir/a b/file b/dir/a b/file
index 111..222 100644
--- a/dir/a b/file
+++ b/dir/a b/file
@@ -1,2 +1,2 @@
-diff --git a/fake b/fake
+--- not a header
 context
diff --git "a/tab\tname" "b/tab\tname"
new file mode 100755
index 000..222
--- /dev/null
+++ "b/tab\tname"
@@ -0,0 +1 @@
+x
diff --git a/was.txt b/now b/is.txt
similarity index 90%
rename from was.txt
rename to now b/is.txt
diff --git a/logo.png b/logo.png
new file mode 100644
index 000..333
GIT binary patch
literal 4
LcmZQzfPernNkIw!

literal 0
HcmV?d00001

diff --git a/run b/run
old mode 100644
new mode 100755
diff --git a/sub b/sub
new file mode 160000
index 000..444
--- /dev/null
+++ b/sub
@@ -0,0 +1 @@
+Subproject commit 444
`
	c := readPatch(patch, 1<<20)
	const want = `dir/a b/file · +1 -1
@@ -1,2 +1,2 @@
-diff --git a/fake b/fake
+--- not a header
 context

"tab\tname" · new executable file · +1 -0
@@ -0,0 +1 @@
+x

now b/is.txt · renamed from was.txt

logo.png · new file · binary

run · was file, now executable file

sub · new submodule · +1 -0
@@ -0,0 +1 @@
+Subproject commit 444
`
	if c.text != want {
		t.Errorf("shown:\n%s\nwant:\n%s", c.text, want)
	}
	if got := c.summary(); got != "6 files · +3 -1" {
		t.Errorf("summary = %q", got)
	}
	for line, path := range map[int]string{1: "dir/a b/file", 5: "dir/a b/file", 6: "dir/a b/file", 7: `"tab\tname"`, 9: `"tab\tname"`, 11: "now b/is.txt", 19: "sub"} {
		if got := c.fileAt(line); got != path {
			t.Errorf("line %d is in %q, want %q", line, got, path)
		}
	}
}

func TestReadPatchNamesFilesPastTheLimit(t *testing.T) {
	t.Parallel()
	file := func(name, line string) string {
		return "diff --git a/" + name + " b/" + name + "\n--- a/" + name + "\n+++ b/" + name + "\n@@ -1 +1 @@\n-" + line + "\n+" + line + "2\n"
	}
	c := readPatch(file("a", "x")+file("b", strings.Repeat("y", 200))+file("c", "z"), 100)
	const want = "a · +1 -1\n@@ -1 +1 @@\n-x\n+x2\n\nb · +1 -1\n (too long to show here)\n\nc · +1 -1\n@@ -1 +1 @@\n-z\n+z2\n"
	if c.text != want || c.unshown != 1 || c.summary() != "3 files · +3 -3 · 1 not shown" {
		t.Errorf("%d unshown, %s:\n%s", c.unshown, c.summary(), c.text)
	}
	if empty := readPatch("", 100); empty.text != "" || len(empty.files) != 0 {
		t.Errorf("no patch reads as %+v", empty)
	}
}
