package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/llm"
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

// A picture that a tool gives the model, such as a page in the browser, stands under its call.
func TestTheUserSeesThePictureOfATool(t *testing.T) {
	t.Parallel()
	dir, resolve := imageWorkspace(t)
	file := filepath.Join(dir, "page.png")
	writeImage(t, file, 1280, 800, pngEnc)
	page, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	show := func(cells bool) []string {
		r := newFullscreenRig(t, 90, 40)
		out := NewRenderer(r.scr, NewStyles(true))
		out.SetInteractive(func() int { return 90 })
		out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: cells})
		out.SetFullscreen(true)
		a := NewActivity(out, false, func() int { return 90 })
		c := ToolCall{Label: "Screenshot", Count: 1}
		a.Start(c)
		c.Images = [][]byte{page, []byte("no picture")}
		a.Done(c, "1280 x 800", false)
		return r.waitScreen(t, "the call", shows("1280 x 800"))
	}
	rows := 0
	for _, row := range show(true) {
		if n := strings.Count(row, imageCell); n > 0 {
			rows++
			if n > maxToolImageCols || strings.Index(row, imageCell) != toolResultCols {
				t.Errorf("%d cells from column %d", n, strings.Index(row, imageCell))
			}
		}
	}
	if rows == 0 || rows > maxToolImageRows {
		t.Errorf("the picture has %d rows", rows)
	}
	if all := strings.Join(show(false), "\n"); strings.Contains(all, imageCell) {
		t.Error("cells on a terminal that has none")
	}
}

// A picture that the user attaches stands under the message, as wide as the window has
// room for, and is there again when the session goes on later.
func TestTheUserSeesTheAttachedPicture(t *testing.T) {
	t.Parallel()
	dir, resolve := imageWorkspace(t)
	file := filepath.Join(dir, "shot.png")
	writeImage(t, file, 1400, 600, pngEnc)
	shot, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	images := []llm.Image{{MediaType: "image/png", Data: shot}}
	for name, show := range map[string]func(r *Renderer){
		"sent": func(r *Renderer) { r.Attached(images); r.Info("after") },
		"resumed": func(r *Renderer) {
			r.Transcript([]llm.Message{{Role: llm.RoleUser, Content: "[Image #1] what is it", Images: images}}, nil)
			r.Info("after")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 160, 60)
			out := NewRenderer(r.scr, NewStyles(true))
			out.SetInteractive(func() int { return 160 })
			out.SetLinks(LinkOptions{ResolvePath: resolve, Images: ImageKitty, ImagesInCells: true})
			out.SetFullscreen(true)
			show(out)
			rows, wide := 0, 0
			for _, row := range r.waitScreen(t, "what comes after", shows("after")) {
				if n := strings.Count(row, imageCell); n > 0 {
					rows, wide = rows+1, n
				}
			}
			if wide != 156 || rows != 33 {
				t.Errorf("%d x %d cells", wide, rows)
			}
		})
	}
}
