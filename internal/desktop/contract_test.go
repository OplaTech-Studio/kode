//go:build integration

package desktop

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// inWindow is a desktop with the small window of the tests open in it.
type inWindow struct {
	*testing.T
	sys System
	app App
}

func (w inWindow) see() view {
	w.Helper()
	v, err := see(w.Context(), w.sys, w.app, "")
	if err != nil {
		w.Fatal(err)
	}
	return v
}

func (w inWindow) the(role Role, name string) Element {
	w.Helper()
	v := w.see()
	i := slices.IndexFunc(v.things, func(e Element) bool { return e.Role == role && e.Name == name })
	if i < 0 {
		w.Fatalf("no %s %q in:\n%s", role, name, v.text(""))
	}
	return v.things[i]
}

func (w inWindow) press(e Element) {
	w.Helper()
	if err := w.sys.Press(w.Context(), e); err != nil {
		w.Fatalf("press %q: %v", e.Name, err)
	}
}

// says waits for the last line of the window, which tells what was done to it.
func (w inWindow) says(want string) {
	w.Helper()
	for until := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		v := w.see()
		if slices.ContainsFunc(v.things, func(e Element) bool { return e.Name == want }) {
			return
		}
		if time.Now().After(until) {
			w.Fatalf("the window does not say %q:\n%s", want, v.text(""))
		}
	}
}

func openWindow(t *testing.T) inWindow {
	t.Helper()
	sys := Here()
	if sys == nil {
		t.Skip("this operating system has no adapter yet")
	}
	if err := sys.Ready(t.Context()); err != nil {
		t.Skip("kode may not work in apps here: ", err)
	}
	name := startWindow(t)
	for until := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		a, err := sys.App(t.Context(), name)
		if err == nil {
			if w, err := sys.Windows(t.Context(), a); err == nil && len(w) > 0 {
				return inWindow{t, sys, a}
			}
		}
		if time.Now().After(until) {
			t.Fatalf("the window does not show: %v", err)
		}
	}
}

// Every System has to pass this, each with a window of its own that shows the same.
func TestTheContract(t *testing.T) {
	w := openWindow(t)
	if w.app.Kind != Ordinary || w.app.ID == "" || w.app.PID == 0 {
		t.Errorf("app = %+v", w.app)
	}

	v := w.see()
	t.Logf("\n%s", v.text(""))
	if v.window.Title != "kode contract" || !v.all {
		t.Errorf("window %q, all = %v", v.window.Title, v.all)
	}
	if strings.Contains(v.text(""), "hunter2") || w.the(Secret, "Password").Value != "" {
		t.Error("what the password field holds was read")
	}
	if slices.ContainsFunc(v.things, func(e Element) bool { return e.Name == "Hidden" }) {
		t.Error("a hidden button is shown")
	}
	if w.the(Button, "Later").Enabled || !w.the(Button, "Save").Enabled {
		t.Error("a button that is off looks on, or the other way round")
	}

	w.fills()
	w.tellsTwinsApart()
	w.noticesWhatIsGone()
	w.usesMenus()
}

func (w inWindow) fills() {
	t := w.T
	field := w.the(Field, "Name")
	if err := w.sys.Fill(t.Context(), field, "Họp lúc 3 giờ 日本"); err != nil {
		t.Fatal(err)
	}
	if now, err := w.sys.Now(t.Context(), field); err != nil || now.Value != "Họp lúc 3 giờ 日本" {
		t.Errorf("read back %q, %v", now.Value, err)
	}
	w.press(w.the(Button, "Save"))
	w.says("saved Họp lúc 3 giờ 日本")
	if err := w.sys.Fill(t.Context(), w.the(Field, "Note"), "one\ntwo"); err != nil {
		t.Error(err)
	}

	box := w.the(CheckBox, "Urgent")
	w.press(box)
	w.says("pressed Urgent")
	if now, err := w.sys.Now(t.Context(), box); err != nil || box.Value != "off" || now.Value != "on" {
		t.Errorf("the box was %q and is %q, %v", box.Value, now.Value, err)
	}

}

func (w inWindow) tellsTwinsApart() {
	t, twins := w.T, 0
	for _, e := range w.see().things {
		if e.Name == "Open" {
			twins++
			if e.In == "Bread" {
				w.press(e)
			}
		}
	}
	if twins != 2 {
		t.Errorf("%d buttons named Open", twins)
	}
	w.says("opened Bread")
	milk := w.see()
	i := slices.IndexFunc(milk.things, func(e Element) bool { return e.Name == "Open" && e.In == "Milk" })
	w.press(w.the(Button, "Swap"))
	w.says("swapped")
	if now, err := w.sys.Now(t.Context(), milk.things[i]); err != nil || now.In != "Eggs" {
		t.Errorf("a button whose place has changed still stands in %q, %v", now.In, err)
	}

}

func (w inWindow) noticesWhatIsGone() {
	t := w.T
	gone := w.the(Button, "Remove me")
	w.press(gone)
	w.says("removed")
	if _, err := w.sys.Now(t.Context(), gone); !errors.Is(err, ErrGone) {
		t.Errorf("a button that is gone: %v", err)
	}

	w.press(w.the(Button, "Ask…"))
	w.press(w.later(Button, "Agree"))
	w.says("agreed")

}

func (w inWindow) usesMenus() {
	t := w.T
	if w.sys.Abilities()&CanUseMenus == 0 {
		return
	}
	item, titles, err := w.sys.Menu(t.Context(), w.app, []string{"file", "export"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(titles, []string{"File", "Export…"}) {
		t.Errorf("the titles on the way are %q", titles)
	}
	w.press(item)
	w.says("exported")
	for _, path := range [][]string{{"File", "ban"}, {"kode contract", "Dịch vụ", "Gửi đi"}, {"window", "Dịch vụ", "Gửi đi"}} {
		if _, _, err := w.sys.Menu(t.Context(), w.app, path); err == nil {
			t.Errorf("%q leads somewhere", path)
		}
	}
	if _, titles, err := w.sys.Menu(t.Context(), w.app, []string{"File", "bạn"}); err != nil || titles[1] != "Bạn" {
		t.Errorf("with its accents an item is named for certain: %q, %v", titles, err)
	}
	if _, _, err := w.sys.Menu(t.Context(), w.app, []string{"File", "Print"}); err == nil || !strings.Contains(err.Error(), "Export…") {
		t.Errorf("a way that leads nowhere: %v", err)
	}
}

// later waits for something that an earlier press brings.
func (w inWindow) later(role Role, name string) Element {
	w.Helper()
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if slices.ContainsFunc(w.see().things, func(e Element) bool { return e.Role == role && e.Name == name }) {
			break
		}
	}
	return w.the(role, name)
}
