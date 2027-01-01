// Package desktop lets an agent work in the apps on the screen of the user: it looks at a
// window as a list of things with names, and presses and fills them by name.
//
// What the package knows, it knows in words of its own: a button, a folder, an app that
// holds passwords. Each operating system has a System, its adapter, which maps these to what
// it has. Nothing else here names a system, one of its programs or its interfaces.
package desktop

import (
	"context"
	"errors"
)

// Role is what a thing in a window is for.
type Role uint8

const (
	// Other is everything that one reads and cannot work with.
	Other Role = iota
	Text
	Button
	Link
	CheckBox
	Choice // one of several, of which one is on
	Field
	// Secret is a field for a password. It is never read or filled.
	Secret
	Row
	MenuItem
)

var roleNames = [...]string{Other: "item", Text: "text", Button: "button", Link: "link", CheckBox: "checkbox", Choice: "choice", Field: "field", Secret: "secret field", Row: "row", MenuItem: "menu item"}

func (r Role) String() string { return roleNames[r] }

// What the Value of a box, a choice and a row can be.
const (
	isOn      = "on"
	isOff     = "off"
	rowChosen = "chosen"
)

// pressable and fillable are what the steps of the same name work with.
func (r Role) pressable() bool {
	return r == Button || r == Link || r == CheckBox || r == Choice || r == Row || r == MenuItem
}

func (r Role) fillable() bool { return r == Field }

// Kind is what an app is for, as far as a rule asks.
type Kind uint8

const (
	// Ordinary is an app that no rule is about.
	Ordinary Kind = iota
	Terminal
	Editor // has a terminal in it, or runs what is written there
	Passwords
	Settings   // of the system
	Automation // runs scripts or works in other apps
	Browser
	Files // shows folders, and runs what is opened in it
	Itself
)

// App is a program with windows.
type App struct {
	ID   string // names it for good, where the name does not
	Name string
	Kind Kind
	PID  int // 0 when it does not run
	// Place is where its program lies: another one can call itself by the same ID.
	Place string
}

// Window is one of an app, the front one first where there are several.
type Window struct {
	Title  string
	Menus  bool // it is for certain the one that the menus act on
	Handle any  // of the System
}

// Element is a thing in a window, as it was when it was read.
type Element struct {
	Role  Role
	Name  string
	Value string // of a field, or whether a box is on
	To    string // the address of a link
	// In is the name of the nearest group or row around it, which tells twins apart.
	In      string
	Lent    bool // the name is that of the text before it, as it has none
	Enabled bool
	Handle  any // of the System
}

// Ability is what a System can do besides looking, pressing and filling.
type Ability uint8

const (
	CanOpenApps Ability = 1 << iota
	CanOpenFolders
	CanUseMenus
)

var (
	// ErrGone is for a thing that is not in the window any more.
	ErrGone = errors.New("it is gone")
	// ErrUnconfirmed is for an app that did not answer in time: what was asked of it may
	// have happened.
	ErrUnconfirmed = errors.New("the app did not answer in time, so it may have been done or not")
	// ErrNoApp is for a name that no app has.
	ErrNoApp = errors.New("no app has this name")
)

// System is the desktop of one operating system. Everything works behind what the user looks
// at: no window comes to the front, and the pointer and the keyboard stay theirs.
type System interface {
	// Ready says what the user has to do before kode can work in apps, nil for nothing.
	Ready(ctx context.Context) error
	Abilities() Ability
	// App finds an app by the name that the user knows it by.
	App(ctx context.Context, name string) (App, error)
	// OpenApp starts an app, or gives it a window when it has none.
	OpenApp(ctx context.Context, a App) error
	// OpenFolder shows a folder to the user in whatever shows folders there.
	OpenFolder(ctx context.Context, dir string) error
	Windows(ctx context.Context, a App) ([]Window, error)
	// Same reports whether two handles are of one and the same window or thing.
	Same(a, b any) bool
	// Read returns what is in a window from its top to its end, at most limit of them, and
	// whether that was all.
	Read(ctx context.Context, w Window, limit int) (things []Element, all bool, err error)
	// Menu finds an item in the menus of an app without opening them, and returns the titles
	// on the way to it as they stand there.
	Menu(ctx context.Context, a App, path []string) (item Element, titles []string, err error)
	// Now reads a thing again. It returns ErrGone for one that is not there.
	Now(ctx context.Context, e Element) (Element, error)
	Press(ctx context.Context, e Element) error
	// Fill puts text in the place of what a field holds.
	Fill(ctx context.Context, e Element, text string) error
}
