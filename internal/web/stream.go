package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// stream is an open connection on which a page hears what happens.
type stream struct {
	device string
	out    chan event
	end    context.CancelFunc
}

type event struct {
	id, kind string
	body     []byte
}

// maxBehind is how many events a page may lag behind before its connection is closed. It
// connects again by itself, and catches up.
const maxBehind = 256

// events is the connection on which the page of dev hears what happens.
func (s *Server) events(w http.ResponseWriter, r *http.Request, dev Device) {
	ctx, end := context.WithCancel(r.Context())
	defer end()
	st := &stream{device: dev.ID, out: make(chan event, maxBehind), end: end}
	if !s.enter(st) {
		refuse(w, http.StatusTooManyRequests, "many", "Too many pages of kode are open.")
		return
	}
	defer s.leave(st)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no") // or nginx keeps the events to itself
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	send := func(text string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTime))
		_, err := w.Write([]byte(text))
		return err == nil && rc.Flush() == nil
	}
	if !send("retry: 1000\n\n") {
		return
	}
	beat := time.NewTicker(beatEvery)
	defer beat.Stop()
	for {
		text := "event: beat\ndata: {}\n\n"
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
		case e := <-st.out:
			text = e.String()
		}
		if !send(text) {
			return
		}
	}
}

func (e event) String() string {
	var b strings.Builder
	if e.id != "" {
		fmt.Fprintf(&b, "id: %s\n", e.id)
	}
	fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", e.kind, e.body) // JSON has no line breaks
	return b.String()
}

func (s *Server) enter(st *stream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	same := 0
	for other := range s.streams {
		if other.device == st.device {
			same++
		}
	}
	if len(s.streams) >= maxStreams || same >= maxOfOneDevice {
		return false
	}
	s.streams[st] = true
	return true
}

func (s *Server) leave(st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.streams, st)
}

// tell sends an event to the pages that to picks.
func (s *Server) tell(to func(*stream) bool, kind string, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		s.opts.Log("tell the pages: " + err.Error())
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for st := range s.streams {
		if !to(st) {
			continue
		}
		select {
		case st.out <- event{kind: kind, body: body}:
		default:
			st.end() // it is too far behind
		}
	}
}

// watchDoor closes the pages of devices that another kode has signed out.
func (s *Server) watchDoor(ctx context.Context) {
	tick := time.NewTicker(doorEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.closeGone()
		}
	}
}

// closeGone closes the pages of the devices that are not signed in any more. When the list
// cannot be read nobody is known, so all are closed.
func (s *Server) closeGone() {
	s.mu.Lock()
	none := len(s.streams) == 0
	s.mu.Unlock()
	if none {
		return
	}
	in := map[string]bool{}
	all, err := s.opts.Door.Devices()
	if err != nil {
		s.opts.Log("read the devices: " + err.Error())
	}
	for _, d := range all {
		in[d.ID] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for st := range s.streams {
		if !in[st.device] {
			st.end()
		}
	}
}
