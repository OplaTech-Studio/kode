package ui

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImageCellsKeepAspectRatioWithinBounds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		w, h, maxCols, maxRw int
		cols, rows           int
	}{
		{"wide", 1200, 300, 60, 20, 60, 8},
		{"tall", 300, 1200, 60, 20, 10, 20},
		{"square", 800, 800, 60, 20, 40, 20},
		{"small is not enlarged", 16, 16, 60, 20, 2, 1},
		{"narrow terminal", 1200, 300, 16, 20, 16, 2},
		{"very wide keeps one row", 10000, 10, 60, 20, 60, 1},
	}
	for _, tc := range tests {
		cols, rows := imageCells(tc.w, tc.h, tc.maxCols, tc.maxRw)
		if cols != tc.cols || rows != tc.rows {
			t.Errorf("%s: got %dx%d cells, want %dx%d", tc.name, cols, rows, tc.cols, tc.rows)
		}
	}
}

func TestKittyImageChunksPayload(t *testing.T) {
	t.Parallel()

	data := bytes.Repeat([]byte{0xab, 0x01, 0x7f}, 2000) // 8000 base64 bytes
	seq := kittyImage(data, "", 12, 5)
	parts := strings.SplitAfter(seq, "\x1b\\")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) != 2 {
		t.Fatalf("got %d chunks, want 2: %.80q", len(parts), seq)
	}
	var payload strings.Builder
	for i, p := range parts {
		head := "\x1b_Gm=0;"
		switch i {
		case 0:
			head = "\x1b_Ga=T,f=100,c=12,r=5,q=2,m=1;"
		}
		if !strings.HasPrefix(p, head) {
			t.Fatalf("chunk %d starts %.40q, want %q", i, p, head)
		}
		chunk := strings.TrimSuffix(strings.TrimPrefix(p, head), "\x1b\\")
		if len(chunk) > kittyChunkSize || (i < len(parts)-1 && len(chunk)%4 != 0) {
			t.Errorf("chunk %d has %d bytes", i, len(chunk))
		}
		payload.WriteString(chunk)
	}
	if got, err := base64.StdEncoding.DecodeString(payload.String()); err != nil || !bytes.Equal(got, data) {
		t.Errorf("payload does not decode to the image: %v", err)
	}

	if one := kittyImage([]byte("x"), "", 1, 1); one != "\x1b_Ga=T,f=100,c=1,r=1,q=2,m=0;eA==\x1b\\" {
		t.Errorf("single chunk: %q", one)
	}
}

func TestITerm2ImageSequence(t *testing.T) {
	t.Parallel()

	got := iterm2Image([]byte("abc"), 7, 3)
	if want := "\x1b]1337;File=inline=1;size=3;width=7;height=3;preserveAspectRatio=1:YWJj\a"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSafeLinkURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in, want string
		ok       bool
	}{
		{"https://a.example/x?q=1#f", "https://a.example/x?q=1#f", true},
		{"HTTP://A.example", "HTTP://A.example", true},
		{"FILE:///tmp/a.go", "FILE:///tmp/a.go", true},
		{"https://a.example/caf\u00e9", "https://a.example/caf%C3%A9", true},
		{"https://a.example/a{b}", "https://a.example/a%7Bb%7D", true},
		{"javascript:alert(1)", "", false},
		{"data:text/html,hi", "", false},
		{"mailto:a@b.example", "", false},
		{"https://a.example/\x1b]8;;x", "", false},
		{"https://a.example/\x07", "", false},
		{"https://a.example/\u0085", "", false},
		{"https://a.example/\u202e", "", false},
		{"https://a.example/a b", "", false},
		{"https://a.example/a\nb", "", false},
		{`https://a.example\@b.example`, "", false},
		{"https://bü.example/", "", false},
		{"https:///path", "", false},
		{"file://evil.example/share/a", "", false},
		{"file://localhost/tmp/a", "file://localhost/tmp/a", true},
		{"https://a.example/" + strings.Repeat("a", maxLinkURLBytes), "", false},
	}
	for _, tc := range tests {
		got, ok := safeLinkURL(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("safeLinkURL(%.40q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// imageWorkspace is a temporary workspace with a resolver confined to it.
func imageWorkspace(t *testing.T) (string, func(string) (string, bool)) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "img"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, func(ref string) (string, bool) {
		p := filepath.Join(dir, filepath.FromSlash(ref))
		if !strings.HasPrefix(p, dir+string(filepath.Separator)) {
			return "", false
		}
		if _, err := os.Stat(p); err != nil {
			return "", false
		}
		return p, true
	}
}

func writeImage(t *testing.T, path string, w, h int, enc func(*bytes.Buffer, image.Image) error) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := enc(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func pngEnc(b *bytes.Buffer, img image.Image) error  { return png.Encode(b, img) }
func jpegEnc(b *bytes.Buffer, img image.Image) error { return jpeg.Encode(b, img, nil) }

func renderImages(src string, width, chunk int, opts LinkOptions) string {
	var buf bytes.Buffer
	r := NewRenderer(&buf, NewStyles(true))
	r.SetInteractive(func() int { return width })
	r.SetLinks(opts)
	streamImages(r, src, chunk)
	return buf.String()
}

func streamImages(r *Renderer, src string, chunk int) {
	s := r.BeginStream()
	if chunk <= 0 {
		chunk = len(src)
	}
	for i := 0; i < len(src); i += chunk {
		_ = s.WriteText(src[i:min(len(src), i+chunk)])
	}
	_ = s.Finish()
}

func TestLocalImageDrawsWithKittyAndITerm2(t *testing.T) {
	t.Parallel()

	dir, resolve := imageWorkspace(t)
	data := writeImage(t, filepath.Join(dir, "img", "d.png"), 160, 80, pngEnc)
	fileURL := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "img", "d.png")}).String()
	src := "![a diagram](img/d.png)\n"

	got := renderImages(src, 80, 0, LinkOptions{Enabled: true, ResolvePath: resolve, Images: ImageKitty})
	want := "⏺ " + kittyImage(data, "", 20, 5) + "\n  " + osc8Open(fileURL) + "a diagram" + osc8Close + "\n"
	if got != want {
		t.Errorf("kitty:\ngot  %.200q\nwant %.200q", got, want)
	}

	got = renderImages(src, 80, 0, LinkOptions{ResolvePath: resolve, Images: ImageITerm2})
	want = "⏺ " + fmt.Sprintf("\x1b]1337;File=inline=1;size=%d;width=20;height=5;preserveAspectRatio=1:%s\a",
		len(data), base64.StdEncoding.EncodeToString(data)) + "\n  a diagram\n"
	if got != want {
		t.Errorf("iterm2:\ngot  %.200q\nwant %.200q", got, want)
	}
}

func TestKittyReceivesJPEGAsPNG(t *testing.T) {
	t.Parallel()

	dir, resolve := imageWorkspace(t)
	writeImage(t, filepath.Join(dir, "img", "p.jpg"), 32, 32, jpegEnc)
	got := renderImages("![photo](img/p.jpg)\n", 80, 0, LinkOptions{ResolvePath: resolve, Images: ImageKitty})
	head := "\x1b_Ga=T,f=100,c=4,r=2,q=2,m=0;"
	i := strings.Index(got, head)
	if i < 0 {
		t.Fatalf("no kitty image: %.120q", got)
	}
	payload, _, _ := strings.Cut(got[i+len(head):], "\x1b\\")
	if raw, err := base64.StdEncoding.DecodeString(payload); err != nil || !bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) {
		t.Errorf("payload is not a PNG: %v", err)
	}
}

func TestImagesThatCannotBeDrawnFallBackToTheirLabel(t *testing.T) {
	t.Parallel()

	dir, resolve := imageWorkspace(t)
	big := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, maxImageFileBytes)...)
	if err := os.WriteFile(filepath.Join(dir, "img", "big.png"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "img", "fake.png"), []byte("not an image at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeImage(t, filepath.Join(dir, "img", "ok.png"), 8, 8, pngEnc)
	if err := os.WriteFile(filepath.Join(dir, "img", "anim.webp"), []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct{ name, src, want string }{
		{"remote", "![a](https://x.example/ok.png)", "[image: a]"},
		{"data url", "![a](data:image/png;base64,AAAA)", "[image: a] (data:image/png;base64,AAAA)"},
		{"missing", "![a](img/missing.png)", "[image: a] (img/missing.png)"},
		{"too large", "![a](img/big.png)", "[image: a]"},
		{"not an image", "![a](img/fake.png)", "[image: a]"},
		{"webp", "![a](img/anim.webp)", "[image: a]"},
	}
	for _, tc := range tests {
		got := renderImages(tc.src+"\n", 80, 0, LinkOptions{Enabled: true, ResolvePath: resolve, Images: ImageKitty})
		if strings.Contains(got, "\x1b_G") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %.160q, want the label %q", tc.name, got, tc.want)
		}
	}

	// Without an image protocol, output is what links alone give.
	src := "See ![a](img/ok.png) here.\n"
	none := renderImages(src, 80, 0, LinkOptions{ResolvePath: resolve})
	if want := "⏺ See [image: a] (img/ok.png) here.\n"; none != want {
		t.Errorf("protocol none: got %q, want %q", none, want)
	}

	// Once the stream's image budget is spent, an image prints its label.
	var buf bytes.Buffer
	budget := 10
	md := newMarkdownStream(&buf, NewStyles(true), nil, newLinker(LinkOptions{ResolvePath: resolve, Images: ImageKitty}), &budget)
	_ = md.Write("![a](img/ok.png)\n")
	if got := buf.String(); got != "⏺ [image: a]\n" {
		t.Errorf("over budget: got %q", got)
	}
}

func TestImageStreamSplitMatchesWholeRenderAndReadsOnce(t *testing.T) {
	t.Parallel()

	dir, resolve := imageWorkspace(t)
	writeImage(t, filepath.Join(dir, "img", "d.png"), 64, 64, pngEnc)
	src := "Look at this:\n![d](img/d.png)\nA long paragraph that mentions ![inline](img/d.png) in the middle of its words so it wraps over rows while streaming.\nEnd.\n"
	opts := LinkOptions{Enabled: true, ResolvePath: resolve, Images: ImageKitty}
	want := renderImages(src, 40, 0, opts)
	if n := strings.Count(want, "\x1b_G"); n != 2 {
		t.Fatalf("drew %d images, want 2: %.300q", n, want)
	}
	for chunk := 1; chunk <= 17; chunk++ {
		if got := renderImages(src, 40, chunk, opts); got != want {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Errorf("chunk %d differs at byte %d:\n%q\nwant:\n%q", chunk, i, got[max(0, i-200):], want[max(0, i-200):])
		}
	}

	var buf bytes.Buffer
	r := NewRenderer(&buf, NewStyles(true))
	r.SetInteractive(func() int { return 80 })
	r.SetLinks(opts)
	streamImages(r, "![d](img/d.png)\n", 0)
	if err := os.Remove(filepath.Join(dir, "img", "d.png")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	streamImages(r, "![d](img/d.png)\n", 0)
	if !strings.Contains(buf.String(), "\x1b_G") {
		t.Errorf("second render read the file again: %q", buf.String())
	}
}
