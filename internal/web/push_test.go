package web

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func unb64(t *testing.T, text string) []byte {
	t.Helper()
	raw, err := b64.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The example of RFC 8291, appendix A.
func TestAMessageIsSealedAsTheStandardHasIt(t *testing.T) {
	t.Parallel()
	own, err := ecdh.P256().NewPrivateKey(unb64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	to := Subscription{Key: "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4", Secret: "BTBZMqHH6r4Tts7J_aSIgg"}
	got, err := to.seal([]byte("When I grow up, I want to be a watermelon"), own, unb64(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"; err != nil || b64.EncodeToString(got) != want {
		t.Errorf("sealed %s, %v", b64.EncodeToString(got), err)
	}
}

// pushService stands in for that of a browser, under a public name.
type pushService struct {
	*httptest.Server
	got    chan *http.Request
	bodies chan []byte
	status atomic.Int32
	first  chan int    // what it says before it says status, when somebody has sent that
	long   atomic.Bool // whether it asks for a pause of five minutes
}

func newPushService(t *testing.T) *pushService {
	t.Helper()
	p := &pushService{got: make(chan *http.Request, 9), bodies: make(chan []byte, 9), first: make(chan int, 9)}
	p.status.Store(http.StatusCreated)
	p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.got <- r
		p.bodies <- body
		if p.status.Load() == 0 {
			says := <-p.first
			if p.long.Load() {
				w.Header().Set("Retry-After", "300")
			}
			w.WriteHeader(says)
			return
		}
		w.WriteHeader(int(p.status.Load()))
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *pushService) client() *httpclient.WebClient {
	roots := x509.NewCertPool()
	roots.AddCert(p.Certificate())
	return httpclient.NewWebClient(httpclient.WebOptions{
		Timeout: pushTime, NoRedirects: true, TLSConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		LookupAddr: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.9").Next()}, nil
		},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, p.Listener.Addr().String())
		},
	})
}

func newSubscription(t *testing.T, endpoint string) Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return Subscription{Endpoint: endpoint, Key: b64.EncodeToString(key.PublicKey().Bytes()), Secret: b64.EncodeToString(make([]byte, 16))}
}

func TestAPhoneIsToldOnce(t *testing.T) {
	t.Parallel()
	r, service := newRig(t), newPushService(t)
	r.opts.Push = service.client()
	phone := r.signIn(t, public, "iPhone")
	w := r.call("GET", public, "/api/notifications", "", with(phone))
	var said struct {
		Key string
		On  bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &said); err != nil || said.On {
		t.Fatalf("%s, %v", w.Body, err)
	}
	body, _ := json.Marshal(newSubscription(t, "https://example.com/send/1"))
	if w := r.call("POST", public, "/api/notifications", string(body), with(phone)); w.Code != 200 {
		t.Fatalf("subscribe: %d %s", w.Code, w.Body)
	}
	if w := r.call("GET", public, "/api/devices", "", with(phone)); strings.Contains(w.Body.String(), "send/1") {
		t.Errorf("the page is told where another device takes its messages: %s", w.Body)
	}
	r.notify(t.Context(), []alert{{Session: "a", Title: "First", Text: "It has a question.", urgent: true}})
	req := <-service.got
	if sealed := <-service.bodies; len(sealed) < 100 || strings.Contains(string(sealed), "question") || req.Header.Get("Urgency") != "high" || len(req.Header.Get("Topic")) != 32 || req.URL.Path != "/send/1" {
		t.Errorf("sent %d bytes to %s with %v", len(sealed), req.URL, req.Header)
	}
	checkVapid(t, req.Header.Get("Authorization"), said.Key)

	// The one who has the page in front of them sees it there.
	st := &stream{device: strings.SplitN(phone.Value, ".", 2)[0], page: "p", front: true, end: func() { /* nothing runs */ }}
	r.enter(st)
	r.notify(t.Context(), []alert{{Session: "a", Title: "First"}})
	if w := r.call("POST", public, "/api/front", `{"page":"p","front":false}`, with(phone)); w.Code != 200 || r.inFront(st.device) {
		t.Errorf("the page went to the back: %d", w.Code)
	}
	r.leave(st)
	for deadline := time.Now().Add(10 * time.Second); r.hasNews() && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		// The answer to the first message is under way, and has to be the one from before.
	}
	service.status.Store(http.StatusGone) // the browser has thrown its subscription away
	r.notify(t.Context(), []alert{{Session: "b", Title: "Second"}})
	if told(service, 10*time.Second) == "" {
		t.Fatal("the phone is not told any more")
	}
	waits := true
	for deadline := time.Now().Add(5 * time.Second); waits && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		_, waits = r.wanted()
	}
	if waits || len(service.got) != 0 {
		t.Errorf("wanted after the end of the subscription: %v, %d messages more", waits, len(service.got))
	}
}

// told waits for the next message and returns its urgency, "" when none comes.
func told(p *pushService, patience time.Duration) string {
	select {
	case r := <-p.got:
		return r.Header.Get("Urgency")
	case <-time.After(patience):
		return ""
	}
}

func (r *rig) hasNews() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.news) > 0
}

// withPhone is a rig with a phone that wants to be told, by a service that says what the test sends
// to its first.
func withPhone(t *testing.T, pause time.Duration) (r *rig, service *pushService, device string) {
	t.Helper()
	r, service = newRig(t), newPushService(t)
	service.status.Store(0)
	r.opts.Push, r.pushPause = service.client(), pause
	device, _, _ = strings.Cut(r.signIn(t, public, "iPhone").Value, ".")
	to := newSubscription(t, "https://example.com/send/1")
	if err := r.door.Subscribe(device, &to); err != nil {
		t.Fatal(err)
	}
	return r, service, device
}

// A service that is asked too often names a pause of minutes. The message waits for it, unless there
// is something newer to say.
func TestAPhoneIsToldAfterALongPause(t *testing.T) {
	t.Parallel()
	r, service, _ := withPhone(t, time.Millisecond)
	service.long.Store(true)
	service.first <- http.StatusTooManyRequests
	r.notify(t.Context(), []alert{{Session: "a", Title: "First", urgent: true}})
	if got := told(service, 10*time.Second); got != "high" {
		t.Fatalf("first comes %q", got)
	}
	if got := told(service, 500*time.Millisecond); got != "" || !r.hasNews() {
		t.Errorf("in the pause comes %q, and it still waits: %v", got, r.hasNews())
	}
	service.first <- http.StatusCreated
	r.notify(t.Context(), []alert{{Session: "a", Gone: true}})
	if got := told(service, 10*time.Second); got != "normal" {
		t.Errorf("then comes %q", got)
	}
}

// A push service may be slow, or not well for a while. What is news then still arrives, in order,
// and what is not news any more does not.
func TestAPhoneIsToldInOrder(t *testing.T) {
	t.Parallel()
	asks, gone := alert{Session: "a", Title: "First", urgent: true}, alert{Session: "a", Gone: true}
	const soon, no = 10 * time.Second, 100 * time.Millisecond
	for name, tc := range map[string]struct {
		pause time.Duration
		then  func(t *testing.T, r *rig, p *pushService, device string)
	}{
		"a slow message and its end": {time.Minute, func(t *testing.T, r *rig, p *pushService, _ string) {
			r.notify(t.Context(), []alert{gone})
			if got := told(p, no); got != "" {
				t.Errorf("a %s message has overtaken the first", got)
			}
			p.first <- http.StatusCreated
			if got := told(p, soon); got != "normal" {
				t.Errorf("then comes %q", got)
			}
			p.first <- http.StatusCreated
		}},
		"not well for a while": {time.Millisecond, func(t *testing.T, _ *rig, p *pushService, _ string) {
			p.first <- http.StatusServiceUnavailable
			for _, says := range []int{http.StatusTooManyRequests, http.StatusCreated} {
				if got := told(p, soon); got != "high" {
					t.Errorf("before it says %d comes %q", says, got)
				}
				p.first <- says
			}
		}},
		"answered in the pause": {time.Minute, func(t *testing.T, r *rig, p *pushService, _ string) {
			p.first <- http.StatusServiceUnavailable
			r.notify(t.Context(), []alert{gone})
			if got := told(p, soon); got != "normal" {
				t.Errorf("then comes %q", got)
			}
			p.first <- http.StatusCreated
		}},
		"the page opened in the pause": {20 * time.Millisecond, func(_ *testing.T, r *rig, p *pushService, device string) {
			r.enter(&stream{device: device, page: "p", front: true, end: func() { /* nothing runs */ }})
			p.first <- http.StatusServiceUnavailable
		}},
		"signed out in the pause": {20 * time.Millisecond, func(t *testing.T, r *rig, p *pushService, device string) {
			if err := r.door.SignOut(device); err != nil {
				t.Error(err)
			}
			p.first <- http.StatusServiceUnavailable
		}},
		"a message that is wrong": {time.Millisecond, func(_ *testing.T, _ *rig, p *pushService, _ string) {
			p.first <- http.StatusBadRequest
		}},
		"no subscription any more": {time.Millisecond, func(_ *testing.T, _ *rig, p *pushService, _ string) {
			p.first <- http.StatusGone
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, service, device := withPhone(t, tc.pause)
			r.notify(t.Context(), []alert{asks})
			if got := told(service, soon); got != "high" {
				t.Fatalf("first comes %q", got)
			}
			tc.then(t, r, service, device)
			if got := told(service, no); got != "" {
				t.Errorf("and then a %s message", got)
			}
			for deadline := time.Now().Add(soon); r.hasNews(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("it never ends")
				}
			}
		})
	}
}

// checkVapid checks who signed the message, and for whom.
func checkVapid(t *testing.T, header, key string) {
	t.Helper()
	token, public, ok := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if !ok || public != key || len(parts) != 3 {
		t.Fatalf("the header is %q, the key of the page %q", header, key)
	}
	point, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), unb64(t, key))
	if err != nil {
		t.Fatal(err)
	}
	sum, sig := sha256.Sum256([]byte(parts[0]+"."+parts[1])), unb64(t, parts[2])
	if !ecdsa.Verify(point, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature is wrong")
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(unb64(t, parts[1]), &claims); err != nil || claims.Aud != "https://example.com" || !strings.HasPrefix(claims.Sub, "https://") || time.Until(time.Unix(claims.Exp, 0)) > 24*time.Hour {
		t.Errorf("claims %+v, %v", claims, err)
	}
}

// The address comes from a browser, and kode goes there by itself later.
func TestWhereMessagesMayGo(t *testing.T) {
	t.Parallel()
	good := newSubscription(t, "https://push.example.com/x")
	if err := good.check(); err != nil {
		t.Error(err)
	}
	for name, change := range map[string]func(s *Subscription){
		"plain HTTP": func(s *Subscription) { s.Endpoint = "http://push.example.com/x" }, "this computer": func(s *Subscription) { s.Endpoint = "https://127.0.0.1/x" },
		"by name": func(s *Subscription) { s.Endpoint = "https://localhost/x" }, "a private network": func(s *Subscription) { s.Endpoint = "https://10.0.0.1/x" },
		"another number": func(s *Subscription) { s.Endpoint = "https://[::ffff:10.0.0.1]/x" }, "metadata of a cloud": func(s *Subscription) { s.Endpoint = "https://169.254.169.254/x" },
		"a file": func(s *Subscription) { s.Endpoint = "file:///etc/passwd" }, "a password": func(s *Subscription) { s.Endpoint = "https://a:b@push.example.com/x" },
		"very long": func(s *Subscription) { s.Endpoint += strings.Repeat("x", maxEndpoint) }, "no key": func(s *Subscription) { s.Key = "" },
		"no point": func(s *Subscription) { s.Key = b64.EncodeToString(append([]byte{4}, make([]byte, 64)...)) }, "a short secret": func(s *Subscription) { s.Secret = "AAAA" },
	} {
		s := good
		if change(&s); s.check() == nil {
			t.Errorf("%s: %+v is taken", name, s)
		}
	}
}

func TestWhatTheUserIsTold(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_800_000_000, 0)
	works, asks, done := Row{ID: "a", Title: "T and more", Name: "T", State: RowWorks}, Row{ID: "a", Title: "T and more", Name: "T", State: RowAsks, Asked: "1", Wants: "w"}, Row{ID: "a", Title: "T and more", Name: "T", State: RowDone, Wants: "d"}
	asks2 := asks
	asks2.Asked = "2"
	type step struct {
		after time.Duration
		row   Row
		want  string
	}
	for name, steps := range map[string][]step{
		"what stands in the first list": {{0, asks, ""}, {time.Hour, asks, ""}, {time.Second, asks2, ""}, {alertAfter, asks2, "a w"}},
		"a question, once":              {{0, works, ""}, {time.Second, asks, ""}, {alertAfter, asks, "a w"}, {time.Hour, asks, ""}, {time.Second, works, "gone a"}},
		"a quick answer":                {{0, works, ""}, {time.Second, asks, ""}, {time.Second, works, ""}, {time.Hour, works, ""}},
		"another question":              {{0, works, ""}, {time.Second, asks, ""}, {alertAfter, asks, "a w"}, {time.Second, asks2, "gone a"}, {alertAfter, asks2, "a w"}},
		"long work":                     {{0, works, ""}, {longWork, done, ""}, {alertAfter, done, "a d"}, {time.Hour, done, ""}},
		"short work":                    {{0, done, ""}, {time.Second, works, ""}, {longWork / 2, done, ""}, {time.Hour, done, ""}},
		"long work with a question":     {{0, done, ""}, {time.Second, works, ""}, {longWork / 2, asks, ""}, {time.Second, works, ""}, {longWork / 2, done, ""}, {alertAfter, done, "a d"}},
		"work after short work":         {{0, works, ""}, {time.Second, done, ""}, {longWork, works, ""}, {time.Second, done, ""}, {time.Hour, done, ""}},
		"the next message at once":      {{0, works, ""}, {longWork, done, ""}, {time.Second, works, ""}, {time.Second, works, ""}},
	} {
		var a alerts
		now := at
		for i, s := range steps {
			now = now.Add(s.after)
			var got []string
			for _, one := range a.next([]Row{s.row}, now) {
				if !one.Gone && one.Title != "T" {
					t.Errorf("%s, step %d: the phone shows %q", name, i, one.Title)
				}
				got = append(got, map[bool]string{true: "gone ", false: ""}[one.Gone]+one.Session+strings.TrimRight(" "+one.Text, " "))
			}
			if strings.Join(got, "|") != s.want {
				t.Errorf("%s, step %d: told %q, want %q", name, i, got, s.want)
			}
		}
	}
	var a alerts
	a.next(nil, at)
	a.next([]Row{asks}, at)
	if got := a.next([]Row{asks}, at.Add(alertAfter)); len(got) != 1 || len(got[0].Waiting) != 1 {
		t.Errorf("a session that is new: %+v", got)
	}
}
