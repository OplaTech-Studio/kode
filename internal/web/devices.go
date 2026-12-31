package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// CodeLife is how long a sign-in code works.
const CodeLife = 5 * time.Minute

const (
	// codeLetters leaves out what looks alike: I and 1, O and 0, L.
	codeLetters = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	codeLength  = 8
	codeTries   = 5

	maxDevices    = 32
	maxDeviceName = 40
	seenEvery     = time.Minute // how often the last use of a device is written
	maxStateBytes = 1 << 20
)

// ErrCodeEnded is returned when no code is open: it was used, tried too often, or is too old.
var ErrCodeEnded = errors.New("this code has ended")

// WrongCodeError is returned for a code that is not the open one.
type WrongCodeError struct{ Left int }

func (e WrongCodeError) Error() string {
	return fmt.Sprintf("that is not the code, %d %s left", e.Left, textutil.Plural(e.Left, "try", "tries"))
}

// Device is a browser that has signed in.
type Device struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Hash    string    `json:"hash"` // of its cookie, which only the device has
	Page    string    `json:"page"` // hash of what its page keeps
	Created time.Time `json:"created"`
	Seen    time.Time `json:"seen"`
	// Push is where the device takes notifications, nil when it wants none.
	Push *Subscription `json:"push,omitempty"`
}

// openCode is the code that a new device may sign in with. Only its hash is on the disk.
type openCode struct {
	Salt    string    `json:"salt"`
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
	Tries   int       `json:"tries"` // that are left
}

// Door says who may come in. It keeps the devices and the open code in files that only the
// user reads, so that every kode of theirs can make a code or sign a device out, also while
// another one serves the page.
type Door struct {
	dir string
	now func() time.Time

	mu    sync.Mutex
	known []Device // what the file held when it was as stamp says
	stamp string
}

// NewDoor returns the door of the kode home directory. Nothing is made before a code is.
func NewDoor(home string) *Door { return &Door{dir: filepath.Join(home, "web"), now: time.Now} }

func (d *Door) devicesPath() string { return filepath.Join(d.dir, "devices.json") }
func (d *Door) codePath() string    { return filepath.Join(d.dir, "code.json") }

// NewCode opens the door for one device and returns the code, as in "K4TQ-9XWM". The one
// before has ended.
func (d *Door) NewCode() (code string, err error) {
	unlock, err := config.LockFile(d.codePath())
	if err != nil {
		return "", err
	}
	defer unlock()
	letters := make([]byte, 0, codeLength)
	for len(letters) < codeLength {
		var b [1]byte
		_, _ = rand.Read(b[:]) // it never fails
		if n := int(b[0]); n < 256-256%len(codeLetters) {
			letters = append(letters, codeLetters[n%len(codeLetters)])
		}
	}
	salt := randomText()
	open := openCode{Salt: salt, Hash: hashOf(salt + string(letters)), Expires: d.now().Add(CodeLife), Tries: codeTries}
	if err := writeState(d.codePath(), open); err != nil {
		return "", err
	}
	return string(letters[:4]) + "-" + string(letters[4:]), nil
}

// CodeOpen reports whether a code waits for a device.
func (d *Door) CodeOpen() bool {
	var open openCode
	return readState(d.codePath(), &open) == nil && d.now().Before(open.Expires)
}

// Proof is what a device shows with each request.
type Proof struct {
	Cookie string
	// Page is kept by the page itself. A browser sends a cookie to every port of a computer,
	// also to a program there that would like to answer for the user. What a page keeps
	// stays with its port.
	Page string
}

// SignIn takes the code from a new device and returns what it is known by from then on.
func (d *Door) SignIn(code, name string) (proof Proof, dev Device, err error) {
	unlock, err := config.LockFile(d.codePath())
	if err != nil {
		return proof, dev, err
	}
	defer unlock()
	var open openCode
	switch err := readState(d.codePath(), &open); {
	case errors.Is(err, fs.ErrNotExist):
		return proof, dev, ErrCodeEnded
	case err != nil:
		return proof, dev, err
	case !d.now().Before(open.Expires) || open.Tries < 1:
		_ = os.Remove(d.codePath())
		return proof, dev, ErrCodeEnded
	}
	if !sameText(hashOf(open.Salt+plainCode(code)), open.Hash) {
		// Written before it is answered: many that try at once share the tries.
		if open.Tries--; open.Tries < 1 {
			return proof, dev, errors.Join(ErrCodeEnded, os.Remove(d.codePath()))
		}
		if err := writeState(d.codePath(), open); err != nil {
			return proof, dev, err
		}
		return proof, dev, WrongCodeError{Left: open.Tries}
	}
	if err := os.Remove(d.codePath()); err != nil { // it works once, or not at all
		return proof, dev, err
	}
	key, page := randomText(), randomText()
	dev = Device{ID: randomText()[:12], Name: deviceName(name), Hash: hashOf(key), Page: hashOf(page), Created: d.now(), Seen: d.now()}
	err = d.change(func(all []Device) ([]Device, error) {
		if len(all) >= maxDevices {
			return nil, fmt.Errorf("%d devices are signed in already: sign one out first", len(all))
		}
		return append(all, dev), nil
	})
	return Proof{Cookie: dev.ID + "." + key, Page: page}, dev, err
}

// plainCode is code as it was made, however it was typed.
func plainCode(code string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(codeLetters, r) {
			return r
		}
		return -1
	}, strings.ToUpper(textutil.TruncateUTF8(code, 64)))
}

func deviceName(name string) string {
	if name = textutil.OneLine(textutil.TruncateUTF8(name, 1000), maxDeviceName); name != "" {
		return name
	}
	return "a device"
}

// Known returns the device that proof belongs to. With secure its cookie is enough: the browser
// sends that one over HTTPS alone, and Safari throws away what a page keeps after a week
// without a visit, which would lock out somebody who is far from the computer.
func (d *Door) Known(proof Proof, secure bool) (Device, bool) {
	id, key, ok := strings.Cut(proof.Cookie, ".")
	all, err := d.Devices()
	if err != nil || !ok {
		return Device{}, false
	}
	hash, page := hashOf(key), hashOf(proof.Page)
	for _, dev := range all {
		if dev.ID == id && sameText(hash, dev.Hash) && (secure || sameText(page, dev.Page)) {
			if d.now().Sub(dev.Seen) >= seenEvery {
				d.noteUse(id)
			}
			return dev, true
		}
	}
	return Device{}, false
}

// noteUse writes when the device was last here. Whatever goes wrong with that is no reason
// to turn it away.
func (d *Door) noteUse(id string) {
	_ = d.change(func(all []Device) ([]Device, error) {
		for i := range all {
			if all[i].ID == id {
				all[i].Seen = d.now()
			}
		}
		return all, nil
	})
}

// Subscribe keeps where a device takes notifications, nil for none.
func (d *Door) Subscribe(id string, to *Subscription) error {
	return d.change(func(all []Device) ([]Device, error) {
		for i := range all {
			if all[i].ID == id {
				all[i].Push = to
				return all, nil
			}
		}
		return nil, ErrNoDevice
	})
}

// Devices returns those that are signed in, the one that was here last first.
func (d *Door) Devices() ([]Device, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stamp := ""
	if info, err := os.Stat(d.devicesPath()); err == nil {
		stamp = fmt.Sprintf("%v %d %d", info.ModTime().UnixNano(), info.Size(), inode(info))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if stamp != d.stamp {
		var all []Device
		if err := readState(d.devicesPath(), &all); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		slices.SortStableFunc(all, func(a, b Device) int { return b.Seen.Compare(a.Seen) })
		d.known, d.stamp = all, stamp
	}
	return slices.Clone(d.known), nil
}

// ErrNoDevice is returned for a device that is not signed in.
var ErrNoDevice = errors.New("no such device is signed in")

// SignOut ends the sign-in of a device. The page that it shows is closed by the kode that
// serves it, see Server.watchDoor.
func (d *Door) SignOut(id string) error {
	return d.change(func(all []Device) ([]Device, error) {
		rest := slices.DeleteFunc(slices.Clone(all), func(dev Device) bool { return dev.ID == id })
		if len(rest) == len(all) {
			return nil, ErrNoDevice
		}
		return rest, nil
	})
}

func (d *Door) change(edit func([]Device) ([]Device, error)) error {
	unlock, err := config.LockFile(d.devicesPath())
	if err != nil {
		return err
	}
	defer unlock()
	var all []Device
	if err := readState(d.devicesPath(), &all); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if all, err = edit(all); err != nil {
		return err
	}
	return writeState(d.devicesPath(), all)
}

// inode is the number of the file that info is about, as one that replaces another may have
// its size and, on a coarse clock, its time.
func inode(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

func readState(path string, v any) error {
	raw, err := config.ReadRegularFileMax(path, maxStateBytes)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

func writeState(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(path, append(raw, '\n'), 0o600)
}

// randomText is 32 random bytes as text for a cookie.
func randomText() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // it never fails
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func hashOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sameText(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
