package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// stream is an open connection on which a page hears what happens.
type stream struct {
	device string
	out    chan event // about the list and the devices
	talk   chan event // about the conversation; who has more waits until this is taken
	end    context.CancelFunc
	page   string // a name that the page made up for itself
	front  bool   // the user sees it
	number int    // the order in which they came
	ended  bool   // to make room
}

type event struct {
	id, kind string
	body     []byte
}

// maxBehind is how many events a page may lag behind before its connection is closed. It
// connects again by itself, and catches up.
const maxBehind = 64

// events is the connection on which the page of dev hears what happens.
func (s *Server) events(w http.ResponseWriter, r *http.Request, dev Device) {
	ctx, end := context.WithCancel(r.Context())
	defer end()
	st := &stream{device: dev.ID, out: make(chan event, maxBehind), talk: make(chan event), end: end, page: r.URL.Query().Get("page"), front: r.URL.Query().Get("front") != ""}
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
	s.mu.Lock()
	if s.list != nil {
		s.push(st, event{kind: "list", body: s.list})
	}
	s.mu.Unlock()
	if id := r.URL.Query().Get("session"); id != "" {
		t, err := s.openTalk(id)
		if err != nil {
			return
		}
		defer s.closeTalk(t)
		v := &showing{t: t, pos: t.parsePlace(cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after")))}
		next := v.next
		if r.URL.Query().Get("board") != "" { // in place of the conversation
			next = (&boardShown{t: t}).next
		}
		go func() {
			defer crash.Recover()
			showTalk(ctx, st, t, next)
		}()
	}
	beat := time.NewTicker(s.beat)
	defer beat.Stop()
	for {
		s.mu.Lock()
		text := event{kind: "beat", body: []byte(`{"page":"` + s.version + `"}`)}.String()
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
		case e := <-st.out:
			text = e.String()
		case e := <-st.talk:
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

// showTalk sends what next finds to be new in the feed of t, and the place that it has looked up to,
// until ctx ends.
func showTalk(ctx context.Context, st *stream, t *talk, next func() ([]event, uint64)) {
	for {
		news, pos := next()
		for _, e := range news {
			select {
			case st.talk <- e: // it waits for a slow page, and then sends what is so by then
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(talkEvery):
		}
		if t.feed.Wait(ctx, pos) != nil {
			return
		}
	}
}

// enter lets a stream in. One device has room for some pages; with one more the oldest ends, as
// a phone that changes its network leaves connections behind that nobody has closed.
func (s *Server) enter(st *stream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest *stream
	same := 0
	for other := range s.streams {
		if other.device == st.device && !other.ended {
			if same++; oldest == nil || other.number < oldest.number {
				oldest = other
			}
		}
	}
	if same >= maxOfOneDevice {
		oldest.ended = true
		oldest.end()
	} else if len(s.streams) >= maxStreams {
		return false
	}
	s.entered++
	st.number = s.entered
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
		if to(st) {
			s.push(st, event{kind: kind, body: body})
		}
	}
}

// push sends an event to one page without waiting for it. s.mu is held.
func (s *Server) push(st *stream, e event) {
	select {
	case st.out <- e:
	default:
		st.end() // it is too far behind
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
