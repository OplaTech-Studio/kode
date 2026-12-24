package textutil_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

func TestCutFrontmatter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, block, body string
		err                   error
	}{
		{"plain", "---\na: 1\n---\nbody\n", "\na: 1\n", "body\n", nil},
		{"blank lines and a mark above keep the line numbers", "\ufeff\n\n---\na: 1\n---\n", "\n\n\na: 1\n", "", nil},
		{"CR and spaces after a fence", "--- \r\na: 1\r\n---\t\r\nbody", "\na: 1\n", "body", nil},
		{"a rule in the body is not a fence", "---\na: 1\n---\nx\n---\ny", "\na: 1\n", "x\n---\ny", nil},
		{"none", "# title\n", "", "# title\n", textutil.ErrNoFrontmatter},
		{"empty", "", "", "", textutil.ErrNoFrontmatter},
		{"not ended", "---\na: 1\n", "", "", textutil.ErrFrontmatterNotEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			block, body, err := textutil.CutFrontmatter(tc.in)
			if block != tc.block || body != tc.body || !errors.Is(err, tc.err) {
				t.Errorf("got (%q, %q, %v), want (%q, %q, %v)", block, body, err, tc.block, tc.body, tc.err)
			}
		})
	}
}

func TestTheLinesOfTheFrontmatterAreThoseThatAreCut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		doc  string
		want int
	}{
		{"---\na: 1\n---\nrest", 3}, {"\n---  \na: 1\n--- \nrest", 4}, {"\ufeff---\na: 1\n---", 3}, {"---\na: 1", 0}, {"rest\n---\n---", 0}, {"", 0},
	} {
		if got := textutil.FrontmatterLines(strings.Split(tc.doc, "\n")); got != tc.want {
			t.Errorf("%q has %d lines, want %d", tc.doc, got, tc.want)
		}
		if _, body, err := textutil.CutFrontmatter(tc.doc); err == nil && body != strings.Join(strings.Split(tc.doc, "\n")[tc.want:], "\n") {
			t.Errorf("%q leaves %q", tc.doc, body)
		}
	}
}
