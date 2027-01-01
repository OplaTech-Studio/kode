package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// kindsByID has the apps that a rule is about, by the beginning of their identifier. An app
// that is missing here is asked about like any other, with its identifier in the question.
var kindsByID = map[Kind][]string{
	Terminal: {
		"com.apple.Terminal", "com.googlecode.iterm2", "com.mitchellh.ghostty", "net.kovidgoyal.kitty", "com.github.wez.wezterm", "org.alacritty", "io.alacritty",
		"dev.warp.", "co.zeit.hyper", "org.tabby", "com.raphaelamorim.rio", "com.electron.wave", "dev.commandline.wave", "com.termius", "com.docker.docker", "com.vandyke.", "org.xquartz", "org.macosforge.xquartz", "com.panic.Prompt", "dev.kdrag0n.MacVirt",
		// Another computer behind a window is as open as a terminal.
		"com.apple.ScreenSharing", "com.apple.RemoteDesktop", "com.microsoft.rdc", "com.teamviewer.", "com.philandro.anydesk", "com.realvnc.", "com.parallels.", "com.vmware.fusion", "com.utmapp.", "com.apple.ScreenContinuity",
	},
	Editor: {
		"com.microsoft.VSCode", "com.vscodium", "com.todesktop.", "com.exafunction.windsurf", "dev.zed.", "com.sublimetext.", "com.jetbrains.", "com.apple.dt.", "com.google.android.studio",
		"com.google.antigravity", "com.panic.Nova", "com.barebones.bbedit", "org.vim.", "org.gnu.Emacs", "com.neovide", "com.apple.playgrounds", "co.posit.positron", "org.jupyter.", "com.macromates.", "org.python.", "com.trae.", "com.qvacua.VimR",
	},
	Passwords: {
		"com.apple.keychainaccess", "com.apple.Passwords", "com.1password.", "com.agilebits.", "com.bitwarden.", "com.lastpass.", "com.dashlane.", "org.keepassxc.", "com.keepassium.", "in.sinew.Enpass", "me.proton.pass", "com.nordsec.nordpass",
		"com.callpod.", "com.strongbox", "com.markmcguill.strongbox", "org.gpgtools.", "com.yubico.",
	},
	Settings: {
		"com.apple.systempreferences", "com.apple.DiskUtility", "com.apple.ActivityMonitor", "com.apple.installer", "com.apple.MigrateAssistant", "com.apple.DirectoryUtility", "com.apple.SystemProfiler", "com.apple.Console",
		"com.apple.loginwindow", "com.apple.SecurityAgent", "com.apple.LocalAuthentication", "com.apple.UserNotificationCenter", "com.apple.controlcenter", "com.apple.bootcampassistant", "com.apple.wifi.", "com.apple.print", "com.apple.airport.", "com.apple.backup.", "com.apple.audio.AudioMIDISetup",
	},
	Automation: {
		"com.apple.ScriptEditor2", "com.apple.Automator", "com.apple.shortcuts", "com.apple.Spotlight", "com.runningwithcrayons.Alfred", "com.raycast.", "com.stairways.keyboardmaestro", "com.hegenberg.BetterTouchTool", "org.hammerspoon.", "com.openai.", "com.anthropic.",
		"org.pqrs.", "com.apple.launchpad", "com.apple.apps.launcher", "com.apple.exposelauncher",
	},
	Browser: {
		"com.apple.Safari", "com.google.Chrome", "org.chromium.", "com.brave.", "com.microsoft.edgemac", "org.mozilla.", "company.thebrowser.", "com.operasoftware.", "com.vivaldi.", "com.kagi.", "com.duckduckgo.", "org.torproject.", "ai.perplexity.", "app.zen-browser.", "net.imput.",
	},
	Files: {"com.apple.finder", "com.binarynights.ForkLift", "com.cocoatech.PathFinder", "com.apple.archiveutility", "com.apple.AppStore"},
}

// kind is what an app is for: one of the list, a browser when it opens web addresses, or a
// terminal when something below it has one. A list alone never knows all of them.
func (l *library) kind(ctx context.Context, b bundle, id string) (Kind, error) {
	if k := kindOf(id); k != Ordinary {
		return k, nil
	}
	if l.opensWeb(b) {
		return Browser, nil
	}
	if b.pid == 0 {
		return Ordinary, nil
	}
	return kindByProcesses(ctx, b.pid)
}

// opensWeb reports whether an app declares that it opens web addresses.
func (l *library) opensWeb(b bundle) bool {
	found := false
	l.inBundle(b, func(at ref) {
		for _, t := range l.array(l.valueIn(at, l.bundleValue, "CFBundleURLTypes")) {
			for _, scheme := range l.array(l.valueIn(t, l.dictionaryValue, "CFBundleURLSchemes")) {
				found = found || strings.EqualFold(l.string(scheme), "http") || strings.EqualFold(l.string(scheme), "https")
			}
		}
	})
	return found
}

func (l *library) valueIn(at ref, get func(at, key ref) ref, name string) ref {
	key := l.text(name)
	defer l.release(key)
	return get(at, key)
}

// kindByProcesses looks at what runs below the app at pid: kode itself, or something with a
// terminal.
func kindByProcesses(ctx context.Context, pid int) (Kind, error) {
	res, err := procgroup.Run(ctx, procgroup.Spec{Path: "/bin/ps", Args: []string{"-axo", "pid=,ppid=,tty="}, Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil || res.ExitCode != 0 {
		return Ordinary, errors.New("kode cannot see what runs in this app, so it leaves it alone")
	}
	above, tty := map[int]int{}, map[int]bool{}
	for l := range strings.Lines(string(res.Stdout)) {
		if f := strings.Fields(l); len(f) == 3 {
			p, _ := strconv.Atoi(f[0])
			above[p], _ = strconv.Atoi(f[1])
			tty[p] = f[2] != "??"
		}
	}
	kind := Ordinary
	for p := range above {
		for up, n := p, 0; up > 1 && n < 100; up, n = above[up], n+1 {
			if up != pid {
				continue
			}
			if p == os.Getpid() {
				return Itself, nil
			}
			if tty[p] {
				kind = Terminal
			}
		}
	}
	return kind, nil
}

func kindOf(id string) Kind {
	if slices.ContainsFunc([]string{"keychain", "password", "authenticator"}, func(w string) bool { return strings.Contains(strings.ToLower(id), w) }) {
		return Passwords
	}
	for kind, starts := range kindsByID {
		if slices.ContainsFunc(starts, func(s string) bool { return len(id) >= len(s) && strings.EqualFold(id[:len(s)], s) }) {
			return kind
		}
	}
	return Ordinary
}

// A command that works in other apps, as far as it can be read: a script for them, one of the
// user's own automations, or an address that an app acts on. What a program does by itself is
// not seen, nor is an app that is only opened.
var (
	scripted  = textutil.Lazily(`(?i)(^|\W)(osascript|automator|shortcuts\s+run)(\W|$)`)
	addressed = textutil.Lazily("(?i)(^|[\\s;&|(`/])open\\s[^;&|\\n]*?\\b([a-z][a-z0-9+.-]*):")
	onlySays  = textutil.Lazily(`^ *osascript +-e +'display notification "[^"'\\()\r\n]*"( with title "[^"'\\()\r\n]*")?' *$`)
)

// ByCommand reports whether a shell command works in the apps of the user past the tools of
// this package.
func ByCommand(command string) bool {
	if onlySays.Get().MatchString(command) {
		return false
	}
	command = strings.NewReplacer("'", "", `"`, "", `\`, "").Replace(command) // o"pen" is open to a shell
	if scripted.Get().MatchString(command) {
		return true
	}
	return slices.ContainsFunc(addressed.Get().FindAllStringSubmatch(command, -1), func(m []string) bool {
		return !slices.Contains([]string{"http", "https", "file"}, strings.ToLower(m[2]))
	})
}

// bundle is an app on the disk.
type bundle struct {
	dir string
	pid int // 0 when it does not run
}

// running are the apps that run now, by where they lie.
func (l *library) running() []bundle {
	pids := make([]int32, 4096)
	n := l.allPIDs(unsafe.Pointer(&pids[0]), int32(len(pids)*4))
	var out []bundle
	buf := make([]byte, 4096)
	for _, pid := range pids[:max(0, min(int(n), len(pids)))] {
		got := l.pidPath(pid, unsafe.Pointer(&buf[0]), uint32(len(buf)))
		if got <= 0 {
			continue
		}
		// Helpers lie deeper, inside the app or outside any.
		path, _, _ := bytes.Cut(buf[:got], []byte{0})
		if dir, program, ok := strings.Cut(string(path), ".app/Contents/MacOS/"); ok && !strings.Contains(program, "/") && !strings.Contains(dir, ".app/") {
			out = append(out, bundle{dir + ".app", int(pid)})
		}
	}
	return out
}

// installed are the apps in the places for them.
func installed() []bundle {
	home, _ := os.UserHomeDir()
	var out []bundle
	for _, place := range []string{"/Applications", "/Applications/Utilities", "/System/Applications", "/System/Applications/Utilities", filepath.Join(home, "Applications")} {
		entries, _ := os.ReadDir(place) // one that is not there has none
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".app") {
				out = append(out, bundle{dir: filepath.Join(place, e.Name())})
			}
		}
	}
	return out
}

// names are what the user may call an app: as it lies on the disk, and as the system shows
// it in their language.
func (l *library) names(b bundle) []string {
	names := []string{strings.TrimSuffix(filepath.Base(b.dir), ".app")}
	path := []byte(b.dir)
	url := l.newURL(0, unsafe.Pointer(&path[0]), len(path), true)
	if url == 0 {
		return names
	}
	defer l.release(url)
	var shown ref
	if l.displayName(url, &shown) == axOK && shown != 0 {
		defer l.release(shown)
		names = append(names, strings.TrimSuffix(l.string(shown), ".app"))
	}
	return names
}

// inBundle has do look into the description of an app.
func (l *library) inBundle(b bundle, do func(at ref)) {
	path := []byte(b.dir)
	url := l.newURL(0, unsafe.Pointer(&path[0]), len(path), true)
	if url == 0 {
		return
	}
	defer l.release(url)
	if at := l.newBundle(0, url); at != 0 {
		defer l.release(at)
		do(at)
	}
}

func (l *library) identifier(b bundle) (id string) {
	l.inBundle(b, func(at ref) { id = l.string(l.bundleID(at)) })
	return id
}

// App implements System.
func (mac) App(ctx context.Context, name string) (App, error) {
	lib, err := open()
	if err != nil {
		return App{}, err
	}
	want := ui.FoldName(strings.TrimSuffix(strings.TrimSpace(name), ".app"))
	var found []App
	var where []bundle
	for _, b := range append(lib.running(), installed()...) {
		names := lib.names(b)
		id := ""
		if !slices.ContainsFunc(names, func(n string) bool { return ui.FoldName(n) == want }) {
			if !strings.Contains(want, ".") {
				continue
			}
			if id = lib.identifier(b); !strings.EqualFold(id, strings.TrimSpace(name)) {
				continue
			}
		}
		if id == "" {
			id = lib.identifier(b)
		}
		if id == "" {
			return App{}, fmt.Errorf("%s does not say who it is, so kode leaves it alone", names[0])
		}
		if !slices.ContainsFunc(found, func(a App) bool { return a.ID == id }) {
			found, where = append(found, App{ID: id, Name: names[len(names)-1], PID: b.pid, Place: b.dir}), append(where, b)
		}
	}
	switch len(found) {
	case 0:
		return App{}, ErrNoApp
	case 1:
		found[0].Kind, err = lib.kind(ctx, where[0], found[0].ID)
		return found[0], err
	}
	var ids []string
	for _, a := range found {
		ids = append(ids, a.ID)
	}
	return App{}, fmt.Errorf("several apps have this name; give one of these in its place: %s", strings.Join(ids, ", "))
}

// opener is the program of the system that opens things; -g leaves them behind the others.
func opener(ctx context.Context, args ...string) error {
	res, err := procgroup.Run(ctx, procgroup.Spec{Path: "/usr/bin/open", Args: append([]string{"-g"}, args...), Env: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errors.New(strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}

// OpenApp implements System.
func (mac) OpenApp(ctx context.Context, a App) error { return opener(ctx, "-b", a.ID) }

// OpenFolder implements System. A folder can be a program to the system, and become one
// between a look at it and its opening, so it is never opened but shown where it lies.
func (mac) OpenFolder(ctx context.Context, dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(dir) || !info.IsDir() {
		return fmt.Errorf("%s is not the absolute path of a folder", dir)
	}
	return opener(ctx, "-R", dir)
}
