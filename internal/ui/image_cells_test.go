package ui

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

// In fullscreen an image is text in the conversation: the terminal gets it once, each cell
// names its part, and it scrolls and comes back with the rows around it.
func TestImagesInFullscreenAreCellsOfTheConversation(t *testing.T) {
	t.Parallel()
	dir, resolve := imageWorkspace(t)
	writeImage(t, filepath.Join(dir, "img", "d.png"), 160, 96, pngEnc) // 20 x 6 cells
	r := newFullscreenRig(t, 60, 24)
	out := NewRenderer(r.scr, NewStyles(true))
	out.SetInteractive(func() int { return 60 })
	out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: true})
	out.SetFullscreen(true)
	show := func() { streamImages(out, "Before.\n\n![a plan](img/d.png)\n\nAfter.\n", 0) }
	show()
	rows := r.waitScreen(t, "the text around the image", shows("After."))

	sent := regexp.MustCompile(`\x1b_Ga=T,U=1,i=(\d+),f=100,c=20,r=6,q=2,m=[01];`)
	if got := sent.FindAllString(r.buf.String(), -1); len(got) != 1 {
		t.Fatalf("the image was sent %d times: %q", len(got), got)
	}
	var cells []string
	for _, row := range rows {
		if strings.Contains(row, imageCell) {
			cells = append(cells, strings.TrimSpace(row))
		}
	}
	if len(cells) != 6 {
		t.Fatalf("the image has %d rows, want 6:\n%s", len(cells), strings.Join(rows, "\n"))
	}
	for i, row := range cells {
		if first := imageCell + string(cellMarks[i]) + string(cellMarks[0]); !strings.HasPrefix(row, first) || strings.Count(row, imageCell) != 20 || uniseg.StringWidth(row) != 20 {
			t.Errorf("row %d is %d wide and begins with %q", i, uniseg.StringWidth(row), row[:min(len(row), 12)])
		}
	}

	// The same image again, as /rewind and a page that grows print it, is not sent again.
	show()
	r.waitScreen(t, "both", func(rows []string) bool { return strings.Count(strings.Join(rows, "\n"), "After.") == 2 })
	if n := len(sent.FindAllString(r.buf.String(), -1)); n != 1 {
		t.Errorf("sent %d times", n)
	}
	// A terminal that was used by another program has forgotten it.
	r.scr.pause()()
	if n := len(sent.FindAllString(r.buf.String(), -1)); n != 2 {
		t.Errorf("sent %d times once the terminal is back", n)
	}

	r.scr.mu.Lock()
	r.scr.sel = selection{shown: true, anchor: selPoint{0, 0}, head: selPoint{len(r.scr.vt.lines) - 1, 0}}
	text := r.scr.selectedTextLocked()
	r.scr.mu.Unlock()
	if strings.Contains(text, imageCell) || !strings.Contains(text, "a plan") || !strings.Contains(text, "After.") {
		t.Errorf("copied %q", text)
	}
}

// Where the terminal has only the other way to show an image, fullscreen keeps the label.
func TestFullscreenNamesAnImageThatItCannotShow(t *testing.T) {
	t.Parallel()
	dir, resolve := imageWorkspace(t)
	writeImage(t, filepath.Join(dir, "img", "d.png"), 16, 16, pngEnc)
	r := newFullscreenRig(t, 60, 12)
	out := NewRenderer(r.scr, NewStyles(true))
	out.SetInteractive(func() int { return 60 })
	out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty})
	out.SetFullscreen(true)
	streamImages(out, "![a plan](img/d.png)\n", 0)
	r.waitScreen(t, "the label", shows("[image: a plan]"))
	if strings.Contains(r.buf.String(), "\x1b_G") {
		t.Error("an image was sent")
	}
}
