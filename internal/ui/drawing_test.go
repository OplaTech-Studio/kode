package ui

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestStraighten(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"a border that steps out", `
┌──────┐
│ one   │
│ two │
└──────┘`, `
┌──────┐
│ one  │
│ two  │
└──────┘`},
		{"a text wider than its box", `
┌─────┐
│ one │
│ three words │
└─────┘`, `
┌─────────────┐
│ one         │
│ three words │
└─────────────┘`},
		{"a slip that moves the boxes behind it", `
┌────────────────────┐
│ ┌────┐    ┌────┐  │
│ │ a │ ──► │ b  │ │
│ └────┘    └────┘  │
└────────────────────┘`, `
┌────────────────────┐
│ ┌────┐     ┌────┐  │
│ │ a  │ ──► │ b  │  │
│ └────┘     └────┘  │
└────────────────────┘`},
		{"an arrow beside its line", `
┌─────┐
│ one │
└──┬──┘
  ▼
┌─────┐
│ two │
└─────┘`, `
┌─────┐
│ one │
└──┬──┘
   ▼
┌─────┐
│ two │
└─────┘`},
		{"the columns of a table", `
╔═════╤═════╗
║ a │ b    ║
╟─────┼─────╢
║ cc  │ d  ║
╚═════╧═════╝`, `
╔═════╤═════╗
║ a   │ b   ║
╟─────┼─────╢
║ cc  │ d   ║
╚═════╧═════╝`},
		{"a line that enters from above", `
     │
┌────┼────┐
│ ┌──┐    │
│ │ a │ │
│ └──┘    │
└─────────┘`, `
     │
┌────┼────┐
│ ┌───┐   │
│ │ a │   │
│ └───┘   │
└─────────┘`},
		{"ASCII", `
+------+
| one   |
| a + b|
+------+`, `
+------+
| one  |
| a + b|
+------+`},
		{"wide characters", `
┌──────┐
│ 設計  │
│ abcd │
└──────┘`, `
┌──────┐
│ 設計 │
│ abcd │
└──────┘`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(straighten(strings.Split(tt.in, "\n")), "\n")
			if got != tt.want {
				t.Errorf("got%s\nwant%s", got, tt.want)
			}
		})
	}
}

// Slips of a drawing that was right are taken back, and a right one stays as it is.
func TestStraightenTakesSlipsBack(t *testing.T) {
	right := strings.Split(strings.Trim(`
  ┌──────────────────────────────────────────────────┐
  │  Máy chủ                                         │
  │  ┌────────────┐       ┌─────────────┐            │
  │  │ cổng vào   │ ────► │ dịch vụ     │──┐         │
  │  │ 設計       │       │ (hai bản)   │  │         │
  │  └─────┬──────┘       └─────────────┘  │         │
  │        ▼                               ▼         │
  │  ┌────────────┐       ┌───────────┬───────────┐  │
  │  │ bộ nhớ đệm │       │ bảng      │ số dòng   │  │
  │  └────────────┘       ├───────────┼───────────┤  │
  │                       │ đơn hàng  │ 1.200     │  │
  │                       └───────────┴───────────┘  │
  └──────────────────────────────────────────────────┘`, "\n"), "\n")
	if got := straighten(right); !slices.Equal(got, right) {
		t.Fatalf("a right drawing was changed:\n%s", strings.Join(got, "\n"))
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		slipped := slices.Clone(right)
		for range 1 + rnd.IntN(3) {
			r := 1 + rnd.IntN(len(right)-2)
			// Only the blanks before a border slip: text and arrows are the model's own.
			var gaps []int
			for i := range len(slipped[r]) {
				if strings.HasPrefix(slipped[r][i:], "  │") {
					gaps = append(gaps, i)
				}
			}
			if len(gaps) == 0 || slipped[r] != right[r] {
				continue
			}
			at := gaps[rnd.IntN(len(gaps))]
			if rnd.IntN(2) == 0 {
				slipped[r] = slipped[r][:at] + slipped[r][at+1:]
			} else {
				slipped[r] = slipped[r][:at] + " " + slipped[r][at:]
			}
		}
		if got := straighten(slipped); !slices.Equal(got, right) {
			t.Fatalf("from\n%s\ngot\n%s", strings.Join(slipped, "\n"), strings.Join(got, "\n"))
		}
	}
}

// A drawing waits until its boxes are closed, and no longer: the rest of the block prints
// as it comes.
func TestADrawingIsHeldUntilItIsComplete(t *testing.T) {
	var b bytes.Buffer
	m := newMarkdownStream(&b, NewStyles(true), func() int { return 80 }, nil, nil)
	write := func(s string) string {
		b.Reset()
		if err := m.Write(s); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if got := write("```text\nfirst\n"); !strings.Contains(got, "first") {
		t.Errorf("a line before the drawing waits: %q", got)
	}
	if got := write("┌─────┐\n│ one  │\n"); got != "" {
		t.Errorf("printed half a drawing: %q", got)
	}
	if got := write("└─────┘\n"); !strings.Contains(got, "│ one │\n") {
		t.Errorf("the drawing: %q", got)
	}
	if got := write("last\n┌─────┐\n"); !strings.Contains(got, "last") || strings.Contains(got, "┌") {
		t.Errorf("after the drawing: %q", got)
	}
	b.Reset()
	if err := m.Flush(); err != nil || !strings.Contains(b.String(), "┌─────┐") {
		t.Errorf("an answer that ends in a drawing: %q %v", b.String(), err)
	}
}
