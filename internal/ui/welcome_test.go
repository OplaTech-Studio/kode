package ui

import (
	"strings"
	"testing"
)

// In any window the welcome box is whole above the input box: a frame that is closed, and
// in it which kode runs, where, and how to get help.
func TestTheWelcomeBoxFitsTheWindow(t *testing.T) {
	t.Parallel()
	styles := NewStyles(false)
	for _, cols := range []int{30, 40, 60, 80, 100} {
		for _, rows := range []int{10, 12, 15, 20, 30} {
			g := newRelayRig(t, 120, 50)
			g.r.styles = styles
			g.r.AttachPet(NewAxolotlPet(styles))
			g.r.Banner(BannerInfo{
				Version: "v1.2.3", CWD: "/work/some/where/far/down/a-project", Width: 120, Height: 50,
				Art: AxolotlWelcome(styles), ArtWidth: AxolotlWidth(),
			})
			g.tty.resize(cols, rows)
			box := strings.Split(strings.TrimSpace(strings.Join(g.rows(), "\n")), "\n")
			room := rows - inputBoxRows - 1
			if cols >= petMinCols && rows >= petMinRows && !strings.Contains(box[len(box)/2], "▀") {
				room -= len(g.r.pet.Rows())
			}
			text := strings.Join(box, "\n")
			if len(box) > room {
				t.Errorf("%dx%d: the box has %d rows for %d:\n%s", cols, rows, len(box), room, text)
			}
			if !strings.HasPrefix(box[0], "╭") || !strings.HasSuffix(box[0], "╮") || !strings.HasPrefix(box[len(box)-1], "╰") || !strings.HasSuffix(box[len(box)-1], "╯") {
				t.Errorf("%dx%d: the frame is open:\n%s", cols, rows, text)
			}
			for _, want := range []string{"kode v1.2.3", "a-project", "/help for commands"} {
				if !strings.Contains(text, want) {
					t.Errorf("%dx%d: no %q in\n%s", cols, rows, want, text)
				}
			}
			for _, row := range box {
				if visibleWidth(row) >= cols {
					t.Errorf("%dx%d: %q is wider than the window", cols, rows, row)
				}
			}
		}
	}
}
