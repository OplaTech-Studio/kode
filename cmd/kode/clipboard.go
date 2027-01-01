package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

const clipboardTimeout = 3 * time.Second

// pngMediaType is the media type of a PNG image: what the clipboard tools are
// asked for, what the bytes read back have to be, and what llm.Image carries.
const pngMediaType = "image/png"

var (
	errNoClipboardImage = errors.New("no image on the clipboard")
	errClipboardTooBig  = fmt.Errorf("the clipboard image is larger than %d MiB", llm.MaxImageBytes>>20)
)

// readClipboardImage returns the PNG image on the system clipboard, read
// with osascript on macOS and wl-paste or xclip on Linux, each with a minimal
// environment. The second argument is unused: macOS writes the image into a
// private directory of its own (see clipboardTempFile).
func readClipboardImage(ctx context.Context, _ string) (llm.Image, error) {
	ctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return readMacClipboardImage(ctx)
	case "linux":
		for _, argv := range [][]string{
			{"wl-paste", "--type", pngMediaType},
			{"xclip", "-selection", "clipboard", "-t", pngMediaType, "-o"},
		} {
			res, err := procgroup.Run(ctx, procgroup.Spec{Path: argv[0], Args: argv[1:], Env: config.MinimalChildEnv()})
			if errors.Is(err, exec.ErrNotFound) {
				continue
			}
			if err != nil {
				return llm.Image{}, fmt.Errorf("read the clipboard with %s: %w", argv[0], err)
			}
			if res.ExitCode != 0 || len(res.Stdout) == 0 {
				// wl-paste fails outside Wayland; xclip may still work.
				continue
			}
			if res.Truncated {
				return llm.Image{}, errClipboardTooBig
			}
			return clipboardPNG(res.Stdout)
		}
		return llm.Image{}, errors.New("no image on the clipboard (image paste uses wl-paste on Wayland or xclip on X11)")
	default:
		return llm.Image{}, fmt.Errorf("image paste is not supported on %s", runtime.GOOS)
	}
}

// macClipboardScript writes the clipboard's PNG data to the file named by its
// argument, so the bytes go to disk as they are instead of through
// AppleScript's hex text form (twice the size, past procgroup's output cap).
var macClipboardScript = []string{
	"-e", "on run argv",
	"-e", "set fh to open for access (POSIX file (item 1 of argv)) with write permission",
	"-e", "try",
	"-e", "set eof fh to 0",
	"-e", "write (the clipboard as «class PNGf») to fh",
	"-e", "on error errMsg",
	"-e", "close access fh",
	"-e", "error errMsg",
	"-e", "end try",
	"-e", "close access fh",
	"-e", "end run",
}

// clipboardTempFile creates an empty file in a new 0700 directory under the
// user's temp dir. kode reads the image back from it outside the sandbox, so
// it must not be anywhere a sandboxed command can write (the project tmp dir
// is): there a planted symlink would aim osascript's write, or kode's read,
// at another file. cleanup removes the directory.
func clipboardTempFile() (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "kode-clipboard-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "clipboard.png")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	_ = f.Close()
	return path, cleanup, nil
}

func readMacClipboardImage(ctx context.Context) (llm.Image, error) {
	path, cleanup, err := clipboardTempFile()
	if err != nil {
		return llm.Image{}, fmt.Errorf("read the clipboard: %w", err)
	}
	defer cleanup()

	res, err := procgroup.Run(ctx, procgroup.Spec{
		Path: "osascript",
		Args: append(slices.Clone(macClipboardScript), path),
		Env:  config.MinimalChildEnv(),
	})
	if err != nil {
		return llm.Image{}, fmt.Errorf("read the clipboard: %w", err)
	}
	if res.ExitCode != 0 {
		return llm.Image{}, errNoClipboardImage
	}
	data, err := config.ReadRegularFileMax(path, llm.MaxImageBytes)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return llm.Image{}, fmt.Errorf("read the clipboard: %w", err)
		}
		return llm.Image{}, errClipboardTooBig
	}
	return clipboardPNG(data)
}

func clipboardPNG(data []byte) (llm.Image, error) {
	if len(data) > llm.MaxImageBytes {
		return llm.Image{}, errClipboardTooBig
	}
	if llm.ImageMediaType(data) != pngMediaType {
		return llm.Image{}, errNoClipboardImage
	}
	return llm.Image{MediaType: pngMediaType, Data: data}, nil
}

// readImageFile reads a pasted or dragged image path for attachment: only a
// regular file of at most llm.MaxImageBytes whose bytes are a PNG, JPEG, GIF
// or WebP image. The user chose the path, so it is not limited to the
// workspace. ok false makes the editor paste the path as text.
func readImageFile(path, userHome string) (llm.Image, bool) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if userHome == "" {
			return llm.Image{}, false
		}
		path = filepath.Join(userHome, rest)
	}
	data, err := config.ReadRegularFileMax(path, llm.MaxImageBytes)
	if err != nil {
		return llm.Image{}, false
	}
	mt := llm.ImageMediaType(data)
	if mt == "" {
		return llm.Image{}, false
	}
	return llm.Image{MediaType: mt, Data: data}, true
}

// errNoTextClipboard reports that kode writes no system clipboard here; the
// terminal's OSC 52 does the copy alone.
var errNoTextClipboard = errors.New("no system clipboard writer")

// writeClipboardText puts text on the clipboard of the computer that the person sits at. The tmux that
// kode runs in hands it to the terminal there: as it is set at first, tmux passes its own text on and not
// that of the programs in it. On macOS there is pbcopy, which Terminal.app needs (it has no OSC 52), unless
// this is the far end of ssh: that clipboard is out of their reach. Without either it returns
// errNoTextClipboard, and it is up to the terminal: wl-copy and xclip leave a process running that owns the
// clipboard, and procgroup ends a command's whole process group.
func writeClipboardText(ctx context.Context, text string) error {
	err := writeTmuxClipboard(ctx, text)
	if hasOwnClipboard(runtime.GOOS) { // that of tmux may be one further on, so it has both
		return writeMacClipboard(ctx, text)
	}
	return err
}

// hasOwnClipboard reports whether the clipboard of this computer is the one that the person pastes from.
func hasOwnClipboard(goos string) bool { return goos == "darwin" && !config.OverSSH() }

func writeMacClipboard(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()
	// UTF-8 whatever the locale, or pbcopy mangles anything past ASCII.
	env := append(config.MinimalChildEnv(), "LC_CTYPE=en_US.UTF-8")
	p, err := procgroup.Start(ctx, procgroup.Spec{Path: "/usr/bin/pbcopy", Env: env})
	if err != nil {
		return err
	}
	for _, out := range []io.Reader{p.Stdout(), p.Stderr()} {
		go func() {
			defer crash.Recover()
			_, _ = io.Copy(io.Discard, out)
		}()
	}
	_, werr := io.WriteString(p.Stdin(), text)
	_ = p.Stdin().Close()
	code, err := p.Wait()
	switch {
	case err != nil:
		return err
	case werr != nil:
		return werr
	case code != 0:
		return fmt.Errorf("pbcopy exited with %d", code)
	}
	return nil
}

// writeTmuxClipboard gives text to the tmux that kode runs in: for its own paste, prefix ],
// and for the clipboard of the terminal around it, which tmux knows to do since 3.2.
func writeTmuxClipboard(ctx context.Context, text string) error {
	socket := config.TmuxSocket()
	if socket == "" {
		return errNoTextClipboard
	}
	ctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()
	res, err := procgroup.Run(ctx, procgroup.Spec{
		Path: "tmux", Args: []string{"-S", socket, "load-buffer", "-w", "-"}, Stdin: []byte(text), Env: config.MinimalChildEnv(),
	})
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("tmux load-buffer exited with %d", res.ExitCode)
	}
	return err
}
