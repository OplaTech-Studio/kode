package browser

// The command line, environment and startup diagnostics of the headless Chrome
// process.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// chromeLaunchArgs routes all traffic, loopback included, through the egress
// proxy; QUIC and non-proxied WebRTC UDP are off so nothing leaves around it,
// and Chrome's own resolver answers nothing, so a path that skipped the proxy
// could not resolve a host either. Chrome ignores a WebRTC switch it does not
// know, and builds differ in its name, so both names are passed.
func chromeLaunchArgs(profileDir, proxyAddr string) []string {
	return []string{
		"--headless=new",
		"--user-data-dir=" + profileDir,
		"--remote-debugging-pipe",
		"--proxy-server=http://" + proxyAddr,
		"--proxy-bypass-list=<-loopback>",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--disable-quic",
		"--webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-sync",
		"--disable-background-networking",
		"--disable-popup-blocking",
		// With either of the first two on, a dialog raised while a page is being left
		// cannot be answered ("Not attached to an active page") and the page
		// stops for good: the old page's pagehide runs after it stopped being
		// the active one, and an ongoing navigation moves the DevTools session
		// to the next document while the old one can still raise a dialog.
		// On macOS the third copies all of Chrome into a temporary directory at each
		// start, over a thousand files, which stay there when Chrome is killed. The last
		// two ask Google about the fields of each form and the pages that are open.
		"--disable-features=BackForwardCache,RenderDocument,MacAppCodeSignClone,AutofillServerCommunication,OptimizationHints",
		// A frame from another origin can share the process the page is about
		// to move into, and a dialog it raises then cannot be answered either.
		// Such a frame gets no dialog at all, the same answer kode would give.
		"--enable-features=SuppressDifferentOriginSubframeJSDialogs",
		"--incognito",
		blankPage,
	}
}

// chromeTempBase is where Chrome's private TMPDIR is created. Chrome binds its
// singleton socket at $TMPDIR/com.google.Chrome.XXXXXX/SingletonSocket and a
// unix socket path must fit sun_path (104 bytes on macOS, 108 on Linux), which
// a TMPDIR under a deep project state dir does not; neither does a deep system
// temp dir, so that falls back to /tmp.
func chromeTempBase() string {
	base := os.TempDir()
	if len(base+"/kchrome-0000000000/com.google.Chrome.XXXXXX/SingletonSocket") >= 104 {
		return "/tmp"
	}
	return base
}

func browserChildEnv(tmpDir string) []string {
	base := config.MinimalChildEnv()
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "TMPDIR=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "TMPDIR="+tmpDir)
	return out
}

var errChromeExited = errors.New("headless chrome exited during startup")

// chromeExitDetail adds Chrome's last output to a startup failure caused by
// Chrome exiting (a closed pipe), so a bad binary or flag is diagnosable.
func chromeExitDetail(proc *procgroup.Background, cause error) error {
	select {
	case <-proc.Done():
	case <-time.After(250 * time.Millisecond):
		if errors.Is(cause, context.DeadlineExceeded) { // an agent took it for a browser that does not work
			return fmt.Errorf("the browser took too long to start, as on a busy machine; call browser_open again: %w", cause)
		}
		return cause
	}
	tail, _ := proc.Tail(512)
	if detail := ui.ClipOneLine(string(tail), 200); detail != "" {
		return fmt.Errorf("%w: %s: %w", errChromeExited, detail, cause)
	}
	return fmt.Errorf("%w: %w", errChromeExited, cause)
}
