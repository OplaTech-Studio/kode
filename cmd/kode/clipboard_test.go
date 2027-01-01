package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// writeFakeTool puts a shell helper named name into dir.
func writeFakeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// toolBin is a PATH directory holding the named clipboard helpers.
func toolBin(t *testing.T, tools map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range tools {
		writeFakeTool(t, dir, name, body)
	}
	return dir
}

// osascriptWrites is the shell body of an osascript that writes path's bytes
// into the file its last argument names, the way the real one does.
func osascriptWrites(path string) string {
	return `for a in "$@"; do f="$a"; done; /bin/cat '` + path + `' > "$f"`
}

func TestClipboardImageReadsThePNGFromTheSystemClipboard(t *testing.T) {
	base := t.TempDir()
	pngPath := filepath.Join(base, "clip.png")
	if err := os.WriteFile(pngPath, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	cat := "/bin/cat '" + pngPath + "'"
	t.Setenv("PATH", toolBin(t, map[string]string{
		"osascript": osascriptWrites(pngPath),
		"wl-paste":  cat,
		"xclip":     cat,
	}))
	tmp := filepath.Join(t.TempDir(), "clip-tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	img, err := readClipboardImage(context.Background(), "")
	if err != nil || img.MediaType != pngMediaType || !bytes.Equal(img.Data, pngHeader) {
		t.Fatalf("readClipboardImage = (%q, %d bytes, %v), want the clipboard png", img.MediaType, len(img.Data), err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the clipboard image was left behind in %s: %v %v", tmp, left, err)
	}
}

func TestClipboardImageReportsAMissingImage(t *testing.T) {
	t.Run("no image on the clipboard", func(t *testing.T) {
		t.Setenv("PATH", toolBin(t, map[string]string{"osascript": "exit 1", "wl-paste": "exit 1", "xclip": "exit 1"}))
		_, err := readClipboardImage(context.Background(), "")
		switch runtime.GOOS {
		case "darwin":
			if !errors.Is(err, errNoClipboardImage) {
				t.Fatalf("readClipboardImage = %v, want errNoClipboardImage", err)
			}
		case "linux":
			if err == nil || !strings.Contains(err.Error(), "no image on the clipboard (image paste uses wl-paste on Wayland or xclip on X11)") {
				t.Fatalf("readClipboardImage = %v, want the wl-paste/xclip hint", err)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), "image paste is not supported") {
				t.Fatalf("readClipboardImage = %v, want the unsupported-platform error", err)
			}
		}
	})

	t.Run("no clipboard helper on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := readClipboardImage(context.Background(), "")
		if err == nil {
			t.Fatal("readClipboardImage with no helper succeeded")
		}
		if runtime.GOOS == "darwin" && !strings.Contains(err.Error(), "read the clipboard:") {
			t.Errorf("readClipboardImage = %v, want the osascript launch failure", err)
		}
	})
}

func TestClipboardImageOnLinuxUsesWlPasteThenXclip(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	base := t.TempDir()
	pngPath := filepath.Join(base, "clip.png")
	if err := os.WriteFile(pngPath, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	cat := "/bin/cat '" + pngPath + "'"

	t.Run("wl-paste is used first", func(t *testing.T) {
		t.Setenv("PATH", toolBin(t, map[string]string{"wl-paste": cat, "xclip": "exit 1"}))
		img, err := readClipboardImage(context.Background(), "")
		if err != nil || !bytes.Equal(img.Data, pngHeader) {
			t.Fatalf("readClipboardImage = (%d bytes, %v), want wl-paste's png", len(img.Data), err)
		}
	})

	t.Run("xclip is the fallback outside Wayland", func(t *testing.T) {
		t.Setenv("PATH", toolBin(t, map[string]string{"wl-paste": "exit 1", "xclip": cat}))
		img, err := readClipboardImage(context.Background(), "")
		if err != nil || !bytes.Equal(img.Data, pngHeader) {
			t.Fatalf("readClipboardImage = (%d bytes, %v), want xclip's png", len(img.Data), err)
		}
	})

	t.Run("wl-paste output that is no PNG is refused without trying xclip", func(t *testing.T) {
		t.Setenv("PATH", toolBin(t, map[string]string{"wl-paste": "printf 'GIF89a'", "xclip": cat}))
		if _, err := readClipboardImage(context.Background(), ""); !errors.Is(err, errNoClipboardImage) {
			t.Fatalf("readClipboardImage = %v, want errNoClipboardImage", err)
		}
	})

	t.Run("a clipboard past procgroup's output cap is too big", func(t *testing.T) {
		big := filepath.Join(t.TempDir(), "big")
		if err := os.WriteFile(big, bytes.Repeat([]byte{'x'}, 10<<20+1), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", toolBin(t, map[string]string{"wl-paste": "/bin/cat '" + big + "'", "xclip": "exit 1"}))
		if _, err := readClipboardImage(context.Background(), ""); !errors.Is(err, errClipboardTooBig) {
			t.Fatalf("readClipboardImage = %v, want errClipboardTooBig", err)
		}
	})
}

func TestReadMacClipboardImageWritesToAPrivateFileAndReportsWhatItFinds(t *testing.T) {
	base := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(base, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pngPath := write("clip.png", pngHeader)
	gifPath := write("clip.gif", []byte("GIF89a\x01\x00\x01\x00"))
	bigPath := write("big.png", append(bytes.Clone(pngHeader), make([]byte, llm.MaxImageBytes)...))

	for _, tc := range []struct {
		name        string
		body        string
		wantImage   bool
		wantErr     error
		wantContain string
	}{
		{"png written", osascriptWrites(pngPath), true, nil, ""},
		{"osascript fails without an image", "exit 1", false, errNoClipboardImage, ""},
		{"osascript writes nothing", "exit 0", false, errNoClipboardImage, ""},
		{"the file is gone", `for a in "$@"; do f="$a"; done; /bin/rm -f "$f"`, false, nil, "read the clipboard:"},
		{"not an image", osascriptWrites(gifPath), false, errNoClipboardImage, ""},
		{"larger than an attachment", osascriptWrites(bigPath), false, errClipboardTooBig, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", toolBin(t, map[string]string{"osascript": tc.body}))
			tmp := filepath.Join(t.TempDir(), "clip-tmp")
			if err := os.MkdirAll(tmp, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", tmp)
			img, err := readMacClipboardImage(context.Background())
			switch {
			case tc.wantImage:
				if err != nil || img.MediaType != pngMediaType || !bytes.Equal(img.Data, pngHeader) {
					t.Fatalf("readMacClipboardImage = (%q, %d bytes, %v), want the png", img.MediaType, len(img.Data), err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("readMacClipboardImage = %v, want %v", err, tc.wantErr)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tc.wantContain) {
					t.Fatalf("readMacClipboardImage = %v, want an error containing %q", err, tc.wantContain)
				}
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("the clipboard copy was left behind in %s: %v %v", tmp, left, err)
			}
		})
	}

	t.Run("osascript not on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := readMacClipboardImage(context.Background()); err == nil || !strings.Contains(err.Error(), "read the clipboard:") {
			t.Fatalf("readMacClipboardImage = %v, want the launch failure", err)
		}
	})
}

func TestClipboardTempFileReportsAnUnusableTempDir(t *testing.T) {
	base := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(base, "missing"))
	path, cleanup, err := clipboardTempFile()
	if err == nil || path != "" || cleanup != nil {
		t.Fatalf("clipboardTempFile = (%q, %v, %v), want an error and no file", path, cleanup != nil, err)
	}
	if _, err := readMacClipboardImage(context.Background()); err == nil || !strings.Contains(err.Error(), "read the clipboard:") {
		t.Fatalf("readMacClipboardImage with no temp dir = %v", err)
	}
}

func TestReadImageFileNeedsAHomeForATildePath(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "shot.png"), pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := readImageFile("~/shot.png", ""); ok {
		t.Error("a ~/ path with no home directory was attached")
	}
	if _, ok := readImageFile("~/shot.png", home); !ok {
		t.Error("the same path with a home directory was not attached")
	}
}

func TestWriteClipboardText(t *testing.T) {
	for _, name := range []string{"TMUX", "SSH_CONNECTION", "SSH_TTY"} { // those that the tests run in
		t.Setenv(name, "")
	}
	if runtime.GOOS != "darwin" {
		if err := writeClipboardText(context.Background(), "kode clipboard test"); !errors.Is(err, errNoTextClipboard) {
			t.Fatalf("writeClipboardText = %v, want errNoTextClipboard", err)
		}
		return
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := writeClipboardText(canceled, "kode clipboard test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeClipboardText with a canceled context = %v, want context.Canceled", err)
	}
	// pbcopy needs the desktop pasteboard service, which a sandboxed test run
	// does not always have; either answer is this function's own.
	if err := writeClipboardText(context.Background(), "kode clipboard test"); err != nil && !strings.Contains(err.Error(), "pbcopy exited with ") {
		t.Fatalf("writeClipboardText = %v, want nil or pbcopy's exit status", err)
	}
}

// Who works on a Mac over ssh pastes on the computer in front of them. kode put the text on the clipboard of
// the Mac, and said that it was copied.
func TestTheClipboardAtTheFarEndOfSSHIsNotUsed(t *testing.T) {
	for name, tc := range map[string]struct {
		goos, connection, tty string
		own                   bool
	}{
		"a Mac":                 {"darwin", "", "", true},
		"a Mac over ssh":        {"darwin", "192.0.2.7 50412 192.0.2.1 22", "", false},
		"its terminal over ssh": {"darwin", "", "/dev/ttys001", false},
		"Linux":                 {"linux", "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SSH_CONNECTION", tc.connection)
			t.Setenv("SSH_TTY", tc.tty)
			if got := hasOwnClipboard(tc.goos); got != tc.own {
				t.Errorf("its own clipboard is used: %v", got)
			}
		})
	}
}

// tmux does not take what a program in it sends to the terminal, unless it was told to.
func TestTmuxTakesACopy(t *testing.T) {
	dir := t.TempDir()
	got := filepath.Join(dir, "got")
	for name, tc := range map[string]struct {
		exit  string
		works bool
	}{"it takes the text": {"0", true}, "an old one that does not know how": {"1", false}} {
		t.Run(name, func(t *testing.T) {
			script := "#!/bin/sh\n/bin/echo \"$@\" > " + got + "\n/bin/cat >> " + got + "\nexit " + tc.exit + "\n"
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			t.Setenv("TMUX", "/run/tmux-1/default,12,0")
			if err := writeTmuxClipboard(t.Context(), "đã sửa\n"); (err == nil) != tc.works {
				t.Errorf("writeTmuxClipboard = %v", err)
			}
			if raw, err := os.ReadFile(got); err != nil || string(raw) != "-S /run/tmux-1/default load-buffer -w -\nđã sửa\n" {
				t.Errorf("tmux got %q, %v", raw, err)
			}
		})
	}
}
