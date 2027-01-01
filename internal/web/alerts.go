package web

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

const (
	// longWork is how long a session has to have worked for its end to be told: who asked
	// for something short waits for it.
	longWork = time.Minute
	// alertAfter is how long a session has to stand as it does before anybody is told. An
	// answer that is given at once, or the next message, is quicker.
	alertAfter = 4 * time.Second
)

// alert is a message to the phone of the user: that a session needs them, or that long work
// is over. It names the session and says what kind of thing it wants, and nothing of a
// command, a file or an answer.
type alert struct {
	Session string   `json:"session"`
	Title   string   `json:"title,omitempty"`
	Text    string   `json:"text,omitempty"`
	Gone    bool     `json:"gone,omitempty"` // take the one from before away
	Waiting []string `json:"waiting"`        // the sessions that need the user now

	urgent bool
}

// watched is what alerts knows of a session.
type watched struct {
	state string
	asked string    // the question that is open
	began time.Time // when the work began that is not over
	since time.Time // when it came to stand so
	over  bool      // it was told, or there is nothing to tell
	sent  bool      // a message about it is on the phone
}

// alerts finds out what the user is to be told. It lives in the loop that looks at the list.
type alerts struct {
	seen map[string]watched
}

// next returns what is to be told now, given the list as it is. The first list tells nothing:
// what stands in it is no news.
func (a *alerts) next(rows []Row, now time.Time) (out []alert) {
	first := a.seen == nil
	seen := map[string]watched{}
	var waiting []string
	for _, row := range rows {
		if row.State == RowAsks {
			waiting = append(waiting, row.ID)
		}
	}
	for _, row := range rows {
		was, known := a.seen[row.ID]
		is := was
		if !known || was.state != row.State || was.asked != row.Asked {
			is = watched{state: row.State, asked: row.Asked, began: was.began, since: now, over: first || !known && row.State != RowAsks && row.State != RowWorks}
			if was.state == RowAsks && was.sent {
				out = append(out, alert{Session: row.ID, Gone: true})
			}
			if is.began.IsZero() && (row.State == RowWorks || row.State == RowAsks) {
				is.began = now
			}
		}
		ended := row.State == RowDone || row.State == RowWrong
		if ended && (row.Wants == "" || is.began.IsZero() || is.since.Sub(is.began) < longWork) {
			is.over = true
		}
		if !is.over && row.State != RowWorks && now.Sub(is.since) >= alertAfter {
			is.over, is.sent = true, true
			out = append(out, alert{Session: row.ID, Title: row.Name, Text: row.Wants, urgent: row.State == RowAsks})
		}
		if ended && is.over {
			is.began = time.Time{}
		}
		seen[row.ID] = is
	}
	a.seen = seen
	for i := range out {
		out[i].Waiting = waiting
	}
	return out
}

// news is what one device is still to be told, the oldest first and one alert of a session at
// most: what was answered meanwhile is not news any more.
type news struct {
	waits []alert
	more  chan struct{} // something has come
}

// notify tells the devices that want it, but for those that have the page in front of them.
func (s *Server) notify(ctx context.Context, all []alert) {
	devices, err := s.opts.Door.Devices()
	if err != nil {
		s.opts.Log("read the devices: " + err.Error())
		return
	}
	for _, dev := range devices {
		if dev.Push != nil && !s.inFront(dev.ID) {
			s.queue(ctx, dev.ID, all)
		}
	}
}

// queue has a device hear of all after what it is told already. A message that is slow must not
// arrive after the one that takes it away.
func (s *Server) queue(ctx context.Context, device string, all []alert) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, runs := s.news[device]
	if !runs {
		n = &news{more: make(chan struct{}, 1)}
		s.news[device] = n
	}
	for _, one := range all {
		n.waits = slices.DeleteFunc(n.waits, func(old alert) bool { return old.Session == one.Session })
		n.waits = append(n.waits, one)
	}
	select {
	case n.more <- struct{}{}:
	default:
	}
	if runs {
		return
	}
	go func() {
		defer crash.Recover()
		for {
			s.mu.Lock()
			if len(n.waits) == 0 {
				delete(s.news, device)
				s.mu.Unlock()
				return
			}
			one := n.waits[0]
			n.waits = n.waits[1:]
			s.mu.Unlock()
			s.tellDevice(ctx, device, one, n)
		}
	}()
}

// maxPushPause is the longest that a push service may ask for: a question that waits all night is
// still news an hour later.
const maxPushPause = time.Hour

// pushPauseFor is how long to wait after err, and whether to at all.
func pushPauseFor(delay time.Duration, err error) (time.Duration, bool) {
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		delay = max(delay, status.RetryAfter)
	}
	return delay, delay <= maxPushPause
}

// errOld says that there is something newer to tell of the same session.
var errOld = errors.New("there is newer news")

// tellDevice sends one alert, again for about a minute while the push service or the network
// is not well, or when the service wants it: otherwise nobody hears that a session waits all night.
func (s *Server) tellDevice(ctx context.Context, device string, one alert, n *news) {
	name := ""
	err := httpclient.Retry(ctx, func(ctx context.Context) error {
		devices, err := s.opts.Door.Devices() // it may have signed out, or have the page in front of it
		i := slices.IndexFunc(devices, func(d Device) bool { return d.ID == device && d.Push != nil })
		if err != nil || i < 0 || s.inFront(device) {
			return err
		}
		name = devices[i].Name
		err = s.sendAlert(ctx, *devices[i].Push, one)
		if errors.Is(err, errUnsubscribed) {
			return s.opts.Door.Subscribe(device, nil)
		}
		return err
	}, httpclient.WithMaxAttempts(6), httpclient.WithBaseDelay(s.pushPause), httpclient.WithMaxDelay(8*s.pushPause), httpclient.WithPause(pushPauseFor), httpclient.WithSleep(func(ctx context.Context, d time.Duration) error {
		over, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			defer crash.Recover()
			_ = httpclient.SleepUntil(over, time.Now().Add(d)) // or there is no need to wait any more
			stop()
		}()
		for {
			s.mu.Lock()
			old := slices.ContainsFunc(n.waits, func(newer alert) bool { return newer.Session == one.Session })
			s.mu.Unlock()
			if old {
				return errOld
			}
			select {
			case <-over.Done():
				return ctx.Err() // nil when the time is over
			case <-n.more:
			}
		}
	}))
	if err != nil && !errors.Is(err, errOld) && ctx.Err() == nil {
		s.opts.Log("notify " + name + ": " + err.Error())
	}
}

func (s *Server) sendAlert(ctx context.Context, to Subscription, one alert) error {
	u, err := url.Parse(to.Endpoint)
	if err != nil || one.Gone && strings.HasSuffix(u.Hostname(), ".push.apple.com") {
		return err // Safari ends the subscription of a page that gets messages and shows nothing
	}
	text, err := json.Marshal(one)
	if err != nil {
		return err
	}
	key, err := s.opts.Door.pushKey()
	if err != nil {
		return err
	}
	topic := sha256.Sum256([]byte(one.Session))
	return s.deliver(ctx, to, key, text, b64.EncodeToString(topic[:])[:32], one.urgent)
}

// inFront reports whether a device shows the page now.
func (s *Server) inFront(device string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for st := range s.streams {
		if st.device == device && st.front && !st.ended {
			return true
		}
	}
	return false
}

// wanted reports whether somebody sees the list now, on a page that is in front of them, and
// whether a phone or a page that is hidden still hears of it.
func (s *Server) wanted() (seen, heard bool) {
	s.mu.Lock()
	for st := range s.streams {
		seen, heard = seen || st.front, true
	}
	s.mu.Unlock()
	devices, err := s.opts.Door.Devices()
	return seen, heard || err == nil && slices.ContainsFunc(devices, func(d Device) bool { return d.Push != nil })
}

// front takes from a page whether it is the one that the user sees.
func (s *Server) front(w http.ResponseWriter, r *http.Request, dev Device) {
	var in struct {
		Page  string
		Front bool
	}
	if !read(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for st := range s.streams {
		if st.device == dev.ID && st.page == in.Page {
			st.front = in.Front
		}
	}
	answer(w, http.StatusOK, struct{}{})
}

// notifications tells a page the key that its browser needs, and whether it has them.
func (s *Server) notifications(w http.ResponseWriter, _ *http.Request, dev Device) {
	key, err := s.opts.Door.pushKey()
	var public string
	if err == nil {
		public, err = key.public()
	}
	s.done(w, "read the key for notifications", err, map[string]any{"key": public, "on": dev.Push != nil})
}

// subscribe turns the notifications of a device on, and with an empty body off.
func (s *Server) subscribe(w http.ResponseWriter, r *http.Request, dev Device) {
	var in Subscription
	if !read(w, r, &in) {
		return
	}
	to := &in
	if in == (Subscription{}) {
		to = nil
	} else if err := in.check(); err != nil {
		refuse(w, http.StatusBadRequest, "form", "kode cannot use the push service of this browser: "+err.Error()+".")
		return
	}
	s.done(w, "keep the subscription", s.opts.Door.Subscribe(dev.ID, to), struct{}{})
}
