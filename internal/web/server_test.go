package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	local  = "127.0.0.1:7717"
	public = "kode.example.com"
)

// rig is a kode web with a clock that the test moves.
type rig struct {
	turnOff func() // once it serves
	*Server
	door *Door
	home string
	at   time.Time

	sessions *fakeSessions
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{home: t.TempDir(), at: time.Now(), sessions: newFakeSessions()}
	r.door = NewDoor(r.home)
	r.door.now = func() time.Time { return r.at }
	s, err := New(Options{Door: r.door, Listen: local, URLs: []string{"https://" + public}, Machine: "MacBook", Log: func(line string) { t.Log(line) }, Sessions: r.sessions})
	if err != nil {
		t.Fatal(err)
	}
	r.Server = s
	return r
}

// call sends a request as the page under host does. Each change is made to it before it goes.
func (r *rig) call(method, host, path, body string, changes ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, "http://"+host+path, strings.NewReader(body))
	scheme := map[bool]string{true: "https", false: "http"}[host == public]
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if method == http.MethodPost {
		req.Header.Set("Origin", scheme+"://"+host)
		req.Header.Set("Content-Type", "application/json")
	}
	for _, change := range changes {
		change(req)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func header(name, value string) func(*http.Request) {
	return func(r *http.Request) {
		if name == "Host" {
			r.Host = value
			return
		}
		r.Header.Set(name, value)
	}
}

// visitor is a device that has signed in: its cookie, and what its page keeps.
type visitor struct {
	*http.Cookie
	kept string
}

// signIn returns a new device.
func (r *rig) signIn(t *testing.T, host, name string) visitor {
	t.Helper()
	code, err := r.door.NewCode()
	if err != nil {
		t.Fatal(err)
	}
	w := r.call("POST", host, "/api/sign-in", `{"code":"`+code+`","name":"`+name+`"}`)
	var says struct{ Keep string }
	if err := json.Unmarshal(w.Body.Bytes(), &says); err != nil || w.Code != http.StatusOK || len(w.Result().Cookies()) != 1 {
		t.Fatalf("sign in: %d %s", w.Code, w.Body)
	}
	return visitor{Cookie: w.Result().Cookies()[0], kept: says.Keep}
}

func with(v visitor) func(*http.Request) {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: v.Name, Value: v.Value})
		r.Header.Set("Kode-Page", v.kept)
	}
}

func TestStrangersAreRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	home, away := r.signIn(t, local, "Mac"), r.signIn(t, public, "iPhone")
	for name, c := range map[string]struct {
		method, host, path, body string
		change                   []func(*http.Request)
		want                     int
	}{
		"a device":                       {"GET", local, "/api/devices", "", []func(*http.Request){with(home)}, 200},
		"a device from outside":          {"GET", public, "/api/devices", "", []func(*http.Request){with(away)}, 200},
		"localhost":                      {"GET", "localhost:7717", "/api/devices", "", []func(*http.Request){with(home)}, 200},
		"the page itself":                {"GET", local, "/", "", nil, 200},
		"the page from a link elsewhere": {"GET", local, "/", "", []func(*http.Request){header("Sec-Fetch-Site", "cross-site")}, 200},
		"no cookie":                      {"GET", local, "/api/devices", "", nil, 401},
		"no cookie on the events":        {"GET", local, "/api/events", "", nil, 401},
		"a made-up cookie":               {"GET", local, "/api/devices", "", []func(*http.Request){header("Cookie", "kode=abc.def")}, 401},
		"another secret":                 {"GET", local, "/api/devices", "", []func(*http.Request){header("Cookie", "kode="+strings.Split(home.Value, ".")[0]+"."+strings.Split(away.Value, ".")[1])}, 401},
		"the cookie under the name of HTTP over HTTPS": {"GET", public, "/api/devices", "", []func(*http.Request){header("Cookie", "kode="+away.Value)}, 401},
		"a foreign Host":                      {"GET", local, "/", "", []func(*http.Request){header("Host", "evil.example")}, 421},
		"a foreign Host with a cookie":        {"GET", local, "/api/devices", "", []func(*http.Request){with(home), header("Host", "evil.example:7717")}, 421},
		"another port":                        {"GET", local, "/api/devices", "", []func(*http.Request){with(home), header("Host", "127.0.0.1:80")}, 421},
		"a foreign Origin":                    {"POST", local, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(home), header("Origin", "http://evil.example")}, 403},
		"the Origin of HTTP on HTTPS":         {"POST", public, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(away), header("Origin", "http://"+public)}, 403},
		"the Origin null":                     {"POST", local, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(home), header("Origin", "null")}, 403},
		"no Origin on a POST":                 {"POST", local, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(home), func(r *http.Request) { r.Header.Del("Origin") }}, 403},
		"a foreign Origin on the events":      {"GET", local, "/api/events", "", []func(*http.Request){with(home), header("Origin", "http://evil.example")}, 403},
		"the events from a page of a sibling": {"GET", public, "/api/events", "", []func(*http.Request){with(away), header("Sec-Fetch-Site", "same-site")}, 403},
		"the devices as a script of others":   {"GET", local, "/api/devices", "", []func(*http.Request){with(home), header("Sec-Fetch-Site", "cross-site")}, 403},
		"a form that says it is text":         {"POST", local, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(home), header("Content-Type", "text/plain")}, 415},
		"too much":                            {"POST", local, "/api/devices/sign-out", `{"id":"` + strings.Repeat("x", maxRequestBytes) + `"}`, []func(*http.Request){with(home)}, 413},
		"no JSON":                             {"POST", local, "/api/devices/sign-out", `{"id":`, []func(*http.Request){with(home)}, 400},
		"a field that is not there":           {"POST", local, "/api/devices/sign-out", `{"id":"x","all":true}`, []func(*http.Request){with(home)}, 400},
		"a device that is not there":          {"POST", local, "/api/devices/sign-out", `{"id":"x"}`, []func(*http.Request){with(home)}, 404},
		"a path that is not there":            {"GET", local, "/api/secrets", "", []func(*http.Request){with(home)}, 404},
		"a way out of the page":               {"GET", local, "/../devices.json", "", []func(*http.Request){with(home)}, 404},
		"the wrong method":                    {"POST", local, "/", `{}`, []func(*http.Request){with(home)}, 404},
		"a message from a stranger":           {"POST", local, "/api/send", `{"session":"a","key":"0123456789abcdef","text":"x"}`, nil, 401},
		"a message from elsewhere":            {"POST", local, "/api/send", `{"session":"a","key":"0123456789abcdef","text":"x"}`, []func(*http.Request){with(home), header("Origin", "http://evil.example")}, 403},
		"a message without a key":             {"POST", local, "/api/send", `{"session":"a","text":"x"}`, []func(*http.Request){with(home)}, 400},
		"a message without a word":            {"POST", local, "/api/send", `{"session":"a","key":"0123456789abcdef","text":" "}`, []func(*http.Request){with(home)}, 400},
		"no such session":                     {"POST", local, "/api/send", `{"session":"zz","key":"0123456789abcdef","text":"x"}`, []func(*http.Request){with(home)}, 404},
		"a folder that kode refuses":          {"POST", local, "/api/start", `{"folder":"/etc","key":"0123456789abcdef","text":"x"}`, []func(*http.Request){with(home)}, 409},
		"a sign-in without a code":            {"POST", local, "/api/sign-in", `{"code":"K4TQ-9XWM","name":"x"}`, nil, 410},
		"a question for a stranger":           {"GET", local, "/api/question?session=a", "", nil, 401},
		"a question for a foreign Host":       {"GET", local, "/api/question?session=a", "", []func(*http.Request){with(home), header("Host", "evil.example:7717")}, 421},
		"a question from a foreign Origin":    {"GET", local, "/api/question?session=a", "", []func(*http.Request){with(home), header("Origin", "http://evil.example")}, 403},
		"a question across sites":             {"GET", local, "/api/question?session=a", "", []func(*http.Request){with(home), header("Sec-Fetch-Site", "cross-site")}, 403},
		"a recap for a stranger":              {"GET", local, "/api/recap?session=a", "", nil, 401},
		"a recap for a foreign Host":          {"GET", local, "/api/recap?session=a", "", []func(*http.Request){with(home), header("Host", "evil.example:7717")}, 421},
		"a recap from a foreign Origin":       {"GET", local, "/api/recap?session=a", "", []func(*http.Request){with(home), header("Origin", "http://evil.example")}, 403},
		"a recap across sites":                {"GET", local, "/api/recap?session=a", "", []func(*http.Request){with(home), header("Sec-Fetch-Site", "cross-site")}, 403},
	} {
		t.Run(name, func(t *testing.T) {
			if c.want == 200 && strings.HasSuffix(c.path, "/events") {
				t.Fatal("this would not end")
			}
			w := r.call(c.method, c.host, c.path, c.body, c.change...)
			if w.Code != c.want {
				t.Errorf("%d %s, want %d", w.Code, w.Body, c.want)
			}
			if strings.Contains(w.Body.String(), "hash") || c.want != 200 && strings.Contains(w.Body.String(), "iPhone") {
				t.Errorf("it tells a stranger: %s", w.Body)
			}
			policy, cache := w.Header().Get("Content-Security-Policy"), w.Header().Get("Cache-Control")
			if !strings.HasPrefix(policy, "default-src 'none'; script-src 'self';") || strings.Contains(policy, "unsafe") {
				t.Errorf("the policy is %q", policy)
			}
			if wantCache := map[bool]string{true: "no-cache", false: "no-store"}[c.path == "/" && c.want == 200]; cache != wantCache {
				t.Errorf("it may be kept: %q, want %q", cache, wantCache)
			}
		})
	}
}

func TestACodeWorksOnceForAWhile(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	try := func(code string) (int, string) {
		w := r.call("POST", local, "/api/sign-in", `{"code":"`+code+`","name":"x"}`)
		return w.Code, w.Body.String()
	}
	newCode := func() string {
		t.Helper()
		code, err := r.door.NewCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 9 || code[4] != '-' || strings.ContainsAny(code, "IL1O0") {
			t.Fatalf("the code is %q", code)
		}
		return code
	}
	code := newCode()
	if status, said := try(strings.ToLower(strings.ReplaceAll(code, "-", " "))); status != 200 {
		t.Errorf("typed in small letters: %d %s", status, said)
	}
	if status, _ := try(code); status != 410 {
		t.Errorf("the second time: %d", status)
	}

	code = newCode()
	r.at = r.at.Add(CodeLife)
	if status, _ := try(code); status != 410 {
		t.Errorf("after five minutes: %d", status)
	}

	before, code := newCode(), newCode()
	for left := codeTries - 1; left > 0; left-- {
		if status, said := try(before); status != 403 || !strings.Contains(said, `"left":`+string(rune('0'+left))) {
			t.Errorf("a wrong code with %d left: %d %s", left, status, said)
		}
	}
	if status, _ := try("AAAAAAAA"); status != 410 {
		t.Errorf("the fifth wrong one: %d", status)
	}
	if status, _ := try(code); status != 410 {
		t.Errorf("the right one after five wrong ones: %d", status)
	}
	for _, file := range []string{"code.json", "devices.json"} {
		raw, err := os.ReadFile(filepath.Join(r.home, "web", file))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), strings.ReplaceAll(code, "-", "")) {
			t.Errorf("%s holds the code: %s", file, raw)
		}
	}
}

// Many that try at the same moment share the five tries, and one code lets one device in.
func TestTriesAtTheSameMomentAreCounted(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	code, err := r.door.NewCode()
	if err != nil {
		t.Fatal(err)
	}
	answers := make(chan int, 60)
	for i := range 60 {
		go func() {
			sent := code
			if i%3 > 0 {
				sent = "AAAAAAAA"
			}
			answers <- r.call("POST", local, "/api/sign-in", `{"code":"`+sent+`","name":"x"}`).Code
		}()
	}
	got := map[int]int{}
	for range 60 {
		got[<-answers]++
	}
	if got[200] > 1 || got[403] > codeTries-1 || got[200]+got[403]+got[410] != 60 {
		t.Errorf("answers: %v", got)
	}
}

// A browser sends the cookie to every port of the computer, so another program there has it.
func TestTheCookieAloneOpensNothingOverHTTP(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	home, other, away := r.signIn(t, local, "Mac"), r.signIn(t, local, "iPad"), r.signIn(t, public, "iPhone")
	for name, c := range map[string]struct {
		host, path string
		from       visitor
		want       int
	}{
		"the page":                    {local, "/api/devices", home, 200},
		"the cookie alone":            {local, "/api/devices", visitor{home.Cookie, ""}, 401},
		"what another page keeps":     {local, "/api/devices", visitor{home.Cookie, other.kept}, 401},
		"the events":                  {local, "/api/events", visitor{home.Cookie, ""}, 401},
		"over HTTPS, a week later":    {public, "/api/devices", visitor{away.Cookie, ""}, 200},
		"the cookie of HTTPS on HTTP": {local, "/api/devices", visitor{&http.Cookie{Name: "kode", Value: away.Value}, ""}, 401},
	} {
		if w := r.call("GET", c.host, c.path, "", with(c.from)); w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
	}
	if w := r.call("GET", local, "/api/door", "", with(visitor{home.Cookie, ""})); !strings.Contains(w.Body.String(), `"signedIn":false,"device":""`) {
		t.Errorf("the door says %s", w.Body)
	}
	if raw, err := os.ReadFile(filepath.Join(r.home, "web", "devices.json")); err != nil || strings.Contains(string(raw), home.kept) {
		t.Errorf("the disk has what the page keeps: %v", err)
	}
}

func TestTheCookieIsForThisSiteAlone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for host, want := range map[string]string{local: "kode", public: "__Host-kode"} {
		c := r.signIn(t, host, "a\\u202eb\\u0007 "+strings.Repeat("x", 80))
		if c.Name != want || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure != (host == public) || c.Path != "/" || c.Domain != "" {
			t.Errorf("%s: %+v", host, c)
		}
		raw, err := os.ReadFile(filepath.Join(r.home, "web", "devices.json"))
		if err != nil || strings.Contains(string(raw), strings.Split(c.Value, ".")[1]) {
			t.Errorf("the disk has the secret: %v", err)
		}
	}
	if info, err := os.Stat(filepath.Join(r.home, "web", "devices.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the devices: %v, %v", info, err)
	}
	all, err := r.door.Devices()
	if err != nil || len(all) != 2 || len([]rune(all[0].Name)) > maxDeviceName || strings.ContainsAny(all[0].Name, "\u202e\a") {
		t.Errorf("the devices: %+v, %v", all, err)
	}
}

// serve runs the server for real and returns its address.
func (r *rig) serve(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range originsOf(l.Addr().String()) {
		r.origins[o.host] = o
	}
	ctx, stop := context.WithCancel(t.Context())
	r.turnOff = stop
	done := make(chan error, 1)
	go func() { done <- r.Serve(ctx, l) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return l.Addr().String()
}

// open connects c to the events and returns their lines.
func open(t *testing.T, address string, v visitor) *bufio.Reader {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/api/events?kept="+v.kept, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(v.Cookie)
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("the events: %s", res.Status)
	}
	lines := bufio.NewReader(res.Body)
	if first, err := lines.ReadString('\n'); err != nil || first != "retry: 1000\n" {
		t.Fatalf("the events begin with %q, %v", first, err)
	}
	return lines
}

// A device that is signed out hears nothing from then on, wherever it was signed out, and a new
// one is announced to the others.
func TestASignOutEndsTheOpenPage(t *testing.T) {
	t.Parallel()
	for _, elsewhere := range []bool{false, true} {
		r := newRig(t)
		address := r.serve(t)
		phone, tablet := r.signIn(t, local, "iPhone"), r.signIn(t, local, "iPad")
		lost, stays := open(t, address, phone), open(t, address, tablet)
		id := strings.Split(phone.Value, ".")[0]
		if elsewhere { // by kode web in another terminal
			if err := NewDoor(r.home).SignOut(id); err != nil {
				t.Fatal(err)
			}
		} else if w := r.call("POST", local, "/api/devices/sign-out", `{"id":"`+id+`"}`, with(tablet)); w.Code != 200 {
			t.Fatalf("sign out: %d %s", w.Code, w.Body)
		}
		ended := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, lost) // however it ends
			close(ended)
		}()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("elsewhere %v: the page of the device is still open", elsewhere)
		}
		if w := r.call("GET", local, "/api/devices", "", with(phone)); w.Code != 401 {
			t.Errorf("its cookie still works: %d", w.Code)
		}
		r.signIn(t, local, "Pixel")
		said := ""
		for !strings.Contains(said, "Pixel") {
			line, err := stays.ReadString('\n')
			if err != nil {
				t.Fatalf("the other page: %q, %v", said, err)
			}
			said += line
		}
		if !strings.Contains(said, "event: device\ndata: {\"name\":\"Pixel\"}\n") {
			t.Errorf("a new device is announced as %q", said)
		}
	}
}

// One device has room for so many pages. With one more the oldest ends, and the new one is let in.
func TestADeviceCannotTakeAllConnections(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	address := r.serve(t)
	phone, other := r.signIn(t, local, "iPhone"), r.signIn(t, local, "iPad")
	stays := open(t, address, other)
	oldest := open(t, address, phone)
	for range maxOfOneDevice {
		open(t, address, phone)
	}
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, oldest) // however it ends
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the oldest page of the device is still open")
	}
	r.signIn(t, local, "Pixel")
	for said := ""; !strings.Contains(said, "Pixel"); {
		line, err := stays.ReadString('\n')
		if err != nil {
			t.Fatalf("the page of another device has ended: %v", err)
		}
		said += line
	}
}

func TestWhereKodeListens(t *testing.T) {
	t.Parallel()
	home := netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 168, 1, 5}), 80).String() // as a router gives them
	for listen, ok := range map[string]bool{
		"127.0.0.1:7717": true, "localhost:7717": true, "[::1]:7717": true, "10.0.0.12:7717": true, home: true, "172.16.0.1:7717": true, "100.101.102.103:7717": true, "[fd00::1]:7717": true,
		"0.0.0.0:7717": false, ":7717": false, "[::]:7717": false, "8.8.8.8:7717": false, "[2001:db8::1]:7717": false, "kode.example.com:7717": false, "127.0.0.1": false, "127.0.0.1:0": false, "127.0.0.1:http": false,
		"172.32.0.1:7717": false, "169.254.169.254:80": false, "[::ffff:8.8.8.8]:7717": false, "[::ffff:10.0.0.1]:7717": true,
	} {
		err := CheckListen(listen)
		if (err == nil) != ok {
			t.Errorf("%s: %v", listen, err)
		}
		if err != nil && strings.Contains(listen, "0.0.0.0") && !strings.Contains(err.Error(), "web.url") {
			t.Errorf("%s: it does not say how: %v", listen, err)
		}
	}
	for address, want := range map[string]string{
		"https://kode.example.com": "https://kode.example.com", "https://Kode.Example.com:443/": "https://kode.example.com", "https://kode.example.com:8443": "https://kode.example.com:8443",
		"http://localhost:7717": "http://localhost:7717", "http://10.0.0.12": "http://10.0.0.12", "http://[fd00::1]:7717": "http://[fd00::1]:7717",
		"http://kode.example.com": "", "kode.example.com": "", "https://me:pw@kode.example.com": "", "https://kode.example.com/kode": "", "ftp://kode.example.com": "", "": "",
	} {
		if o, err := parseOrigin(address); (err != nil) != (want == "") || want != "" && o.String() != want {
			t.Errorf("%q is %q, %v; want %q", address, o, err, want)
		}
	}
}

// A page whose server is turned off hears that, so that it does not take the computer for asleep.
func TestThePagesHearThatItIsTurnedOff(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	address := r.serve(t)
	lines := open(t, address, r.signIn(t, address, "iPhone"))
	r.turnOff()
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("the connection ended without a word: %v", err)
		}
		if line == "event: closed\n" {
			return
		}
	}
}
