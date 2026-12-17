package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func TestClipboardPNGAcceptsOnlyPNGData(t *testing.T) {
	t.Parallel()

	if img, err := clipboardPNG(pngHeader); err != nil || img.MediaType != "image/png" {
		t.Fatalf("clipboardPNG(PNG) = (%+v, %v)", img, err)
	}
	if _, err := clipboardPNG([]byte("GIF89a")); !errors.Is(err, errNoClipboardImage) {
		t.Errorf("clipboardPNG(GIF) = %v, want errNoClipboardImage", err)
	}
	if _, err := clipboardPNG(append(bytes.Clone(pngHeader), make([]byte, llm.MaxImageBytes)...)); !errors.Is(err, errClipboardTooBig) {
		t.Errorf("clipboardPNG(oversized) = %v, want errClipboardTooBig", err)
	}
}

func TestReadImageFileAcceptsOnlySmallRegularImageFiles(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	png := write("shot one.png", pngHeader)
	jpegAsPNG := write("photo.png", []byte{0xff, 0xd8, 0xff, 0xe0})
	text := write("fake.png", []byte("not an image"))
	big := write("big.png", append(bytes.Clone(pngHeader), make([]byte, llm.MaxImageBytes)...))
	fifo := filepath.Join(home, "pipe.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	if img, ok := readImageFile(png, ""); !ok || img.MediaType != "image/png" || !bytes.Equal(img.Data, pngHeader) {
		t.Errorf("png = %+v, %v; want the file attached", img.MediaType, ok)
	}
	if img, ok := readImageFile("~/shot one.png", home); !ok || img.MediaType != "image/png" {
		t.Errorf("~/ path = %v; want it resolved against the home directory", ok)
	}
	// The media type comes from the bytes, not the extension.
	if img, ok := readImageFile(jpegAsPNG, ""); !ok || img.MediaType != "image/jpeg" {
		t.Errorf("jpeg named .png = %q, %v; want image/jpeg", img.MediaType, ok)
	}
	for name, p := range map[string]string{"text": text, "oversized": big, "fifo": fifo, "missing": filepath.Join(home, "none.png"), "dir": home + "/"} {
		if _, ok := readImageFile(p, ""); ok {
			t.Errorf("%s: attached, want it pasted as text", name)
		}
	}
}

// The project tmp dir is writable from the sandbox, where a planted symlink
// could redirect osascript's write or kode's read of the clipboard image.
func TestClipboardTempFileIsPrivateAndOutsideTheProjectTmpDir(t *testing.T) {
	t.Parallel()

	path, cleanup, err := clipboardTempFile()
	if err != nil {
		t.Fatalf("clipboardTempFile: %v", err)
	}
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("clipboard dir %s is not a private 0700 dir: %v %v", dir, info, err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("clipboard file %s is not a fresh regular file: %v %v", path, info, err)
	}
	other, cleanupOther, err := clipboardTempFile()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupOther()
	if filepath.Dir(other) == dir {
		t.Errorf("two reads share the directory %s", dir)
	}
	cleanup()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cleanup left %s behind: %v", dir, err)
	}
}
