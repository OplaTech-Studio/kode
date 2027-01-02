package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// remoteRig is a rig whose config says where the page is opened from.
func remoteRig(t *testing.T) (r *fleetRig, address string) {
	t.Helper()
	listen := freePort(t)
	r = newFleetRig(t, "web:\n  listen: "+listen+"\n")
	r.trusts()
	return r, "http://" + strings.Replace(listen, "127.0.0.1", "localhost", 1)
}

// serves waits until the page is there, or with want false is not.
func serves(t *testing.T, address string, want bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if status, _ := get(t, address+"/"); (status == 200) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the page at %s is there: %v", address, !want)
		}
	}
}

func (r *fleetRig) launchOf(id string) (l launchSettings) {
	r.t.Helper()
	if err := json.Unmarshal(r.row(id).Launch, &l); err != nil {
		r.t.Fatal(err)
	}
	return l
}

// /remote-control in an ordinary session moves it, and the page has all that was said. The
// terminal that opens it there shows how the phone gets in, and both go on with it.
func TestRemoteControlTakesTheSessionAlong(t *testing.T) {
	t.Parallel()
	r, address := remoteRig(t)
	term := r.open()
	term.send("remember 7\r")
	waitForOutput(t, term.out, "Did: remember 7")
	term.send("/rc\r")
	term.ends()
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("sessions: %+v, %v", rows, err)
	}
	id := rows[0].ID
	serves(t, address, true)
	a := r.attach(id)
	waitForPlain(t, a.seen, "Remote control is on")
	waitForPlain(t, a.seen, address+"/#")
	code := plainOutput(a.seen.String())
	code = code[strings.LastIndex(code, address+"/#")+len(address)+2:][:8]
	if !strings.Contains(plainOutput(a.seen.String()), code+"/"+id) {
		t.Errorf("the link does not name the session: %q", code)
	}
	if _, _, err := web.NewDoor(r.home).SignIn(code, "iPhone"); err != nil {
		t.Fatal(err)
	}
	waitForPlain(t, a.seen, "iPhone is in, and remote control is on")
	w := r.webOf()
	s := r.follow(w, id)
	s.wait("all that was said", answered("remember 7"))
	if _, err := w.Send(t.Context(), id, web.Message{Text: "add 1"}); err != nil {
		t.Fatal(err)
	}
	waitForPlain(t, a.seen, "Did: add 1")
	a.typed <- "add 2\r"
	s.wait("what the terminal adds", answered("add 2"))
	a.typed <- "\x1b[D" // one is not enough to leave a session that the user takes for the one they had begun
	waitForPlain(t, a.seen, "← again leaves this session")
	if l := r.launchOf(id); !l.Remote || l.Arrives != nil {
		t.Errorf("the next process starts with %+v", l)
	}
	a.typed <- "/remote-control off\r"
	serves(t, address, false)
	waitForPlain(t, a.seen, "remote control is off")
	a.typed <- "add 3\r"
	s.wait("the session goes on", answered("add 3"))
	if r.launchOf(id).Remote {
		t.Error("the next process would turn it on again")
	}
}

// The panel makes room for the work when nobody presses a key: the user has gone for the phone. What it
// showed stands there in words then, and who comes in with the code is named.
func TestThePanelThatMakesRoomLeavesItsCode(t *testing.T) {
	t.Parallel()
	r, address := remoteRig(t)
	id := r.start("begin")
	r.waitAsked("begin")
	a := r.attach(id)
	waitForPlain(t, a.seen, "Did: begin")
	a.typed <- "/rc\r"
	waitForPlain(t, a.seen, address+"/#")
	a.goes()
	a.leaves()
	r.send(id, "go on")
	r.waitAsked("go on")
	a = r.attach(id)
	opens := "On the computer, open " + address + " and type "
	waitForPlain(t, a.seen, opens)
	_, code, _ := strings.Cut(plainOutput(a.seen.String()), opens)
	if _, _, err := web.NewDoor(r.home).SignIn(code[:len("2UZM-ZAPN")], "iPhone"); err != nil {
		t.Fatal(err)
	}
	waitForPlain(t, a.seen, "iPhone is in, and remote control is on")
	a.typed <- "\x1b[D" // they have come from the list, and go back to it
	a.leaves()
}

// What was typed is not lost: the box moves along, and so does what was sent during the turn.
func TestRemoteControlInTheMiddleOfATurn(t *testing.T) {
	t.Parallel()
	r, address := remoteRig(t)
	term := r.open()
	term.send("work steps=30\r")
	waitForOutput(t, term.out, "Read")
	term.send("/remote-control\r")
	term.send("and then this\r")
	term.send("half a thou")
	term.ends()
	serves(t, address, true)
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("sessions: %+v, %v", rows, err)
	}
	a := r.attach(rows[0].ID)
	waitForPlain(t, a.seen, "Remote control is on")
	s := r.follow(r.webOf(), rows[0].ID)
	s.wait("the turn to end", func(all []fleet.Entry, now sessionStatus) bool {
		said := 0
		for _, e := range all {
			if e.Kind == fleet.EntryMe && e.Text == "and then this" {
				said++
			}
		}
		return said == 1 && !now.InTurn
	})
	time.Sleep(dialogQuiet)
	a.typed <- "\x1b"
	waitForPlain(t, a.seen, "half a thou")
}

// When the process that serves the page ends, another session with remote control does it, under
// the same address. One that is turned off closes the page only when nobody else needs it.
func TestTheNextSessionServesThePage(t *testing.T) {
	t.Parallel()
	r, address := remoteRig(t)
	remote := func(d *dispatch) { d.opts.Remote = true }
	first, second := r.start("one", remote), r.start("two", remote)
	r.waitState(first, fleet.Completed)
	r.waitState(second, fleet.Completed)
	serves(t, address, true)
	for _, id := range []string{first, second} {
		if _, err := r.s.stop(t.Context(), r.row(id)); err != nil {
			t.Fatal(err)
		}
		if r.launchOf(id).Remote {
			t.Error("a session that the user has stopped opens to the phone again by itself")
		}
		serves(t, address, id == first)
	}
}

// Off in one session is not off for the phone while another keeps the page open, and the user has to
// know.
func TestTurningOffSaysWhatStaysOpen(t *testing.T) {
	t.Parallel()
	r, address := remoteRig(t)
	remote := func(d *dispatch) { d.opts.Remote = true }
	first, second := r.start("one", remote), r.start("two", remote)
	r.waitState(first, fleet.Completed)
	r.waitState(second, fleet.Completed)
	serves(t, address, true)
	a := r.attach(first)
	waitForPlain(t, a.seen, "Did: one")
	a.typed <- "/rc off\r"
	waitForPlain(t, a.seen, "the session two keeps the page open")
	a.typed <- "/rc off\r" // as in a session that the phone has begun
	waitForPlain(t, a.seen, "remote control was not turned on in this session")
	a.typed <- "\x0c" // rows that stood there before are not drawn again by themselves
	waitForPlain(t, a.seen, "remote control was not turned on in this session the session two keeps the page open")
	a.goes()
	a.leaves()
	b := r.attach(second)
	waitForPlain(t, b.seen, "Did: two")
	b.typed <- "/rc off\r"
	waitForPlain(t, b.seen, "remote control is off, also for the 1 other session in the background")
	serves(t, address, false)
	if strings.Contains(plainOutput(b.seen.String()), "keeps the page open") {
		t.Error("nobody keeps it open any more")
	}
}
