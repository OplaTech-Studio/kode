// Package web serves the page on which the user goes on with their sessions from another
// device. Whoever signs in there acts as the user on this machine, so it refuses whatever it
// does not know: a host, an origin, a device, a path.
package web

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	maxRequestBytes = 64 << 10
	maxHeaderBytes  = 16 << 10
	maxConnections  = 200
	maxStreams      = 48 // open at once, over all devices
	maxOfOneDevice  = 8
	requestTime     = 30 * time.Second
	messageTime     = 3 * time.Minute
	streamWriteTime = 15 * time.Second
	beatEvery       = 8 * time.Second // so that both ends notice a broken connection
	doorEvery       = time.Second     // how soon a device that was signed out elsewhere is gone
)

//go:embed page
var pageFiles embed.FS

// Options are what a server needs.
type Options struct {
	Door    *Door
	Listen  string   // an address that CheckListen takes
	URLs    []string // others that people open, with HTTPS in front
	Machine string   // the name of this computer, for the page
	Log     func(string)
	// More is the sentence that says where the user reads what Log is given, "" for the terminal
	// of kode web.
	More string
	// Client asks the address that people open whether it leads here.
	Client *httpclient.Client
	// Push goes to the push services of the browsers.
	Push *httpclient.WebClient

	Sessions Sessions
}

// Server is the page and what is behind it.
type Server struct {
	opts    Options
	origins map[string]origin // by the Host that a request names
	files   map[string]pageFile
	mux     *http.ServeMux
	self    string // tells this server from any other

	closing atomic.Bool // the user has turned it off
	sent    sent
	answers sync.RWMutex // read while an answer is on its way, so that the end waits for it

	mu      sync.Mutex
	life    context.Context // while it serves
	streams map[*stream]bool
	entered int // streams so far
	talks   map[string]*talk
	list    []byte // of the sessions, as the pages have it
	version string // of the page

	alerts alerts // of the loop that looks at the list
	// news is what each device is still to be told, and pushPause how long the first pause is
	// before another try.
	news      map[string]*news
	pushPause time.Duration
	beat      time.Duration // how often a page hears that the connection is there
}

// New returns a server for opts.
func New(opts Options) (*Server, error) {
	if err := CheckListen(opts.Listen); err != nil {
		return nil, err
	}
	s := &Server{opts: opts, origins: map[string]origin{}, streams: map[*stream]bool{}, talks: map[string]*talk{}, self: randomText(), news: map[string]*news{}, pushPause: 4 * time.Second, beat: beatEvery}
	for _, o := range originsOf(opts.Listen) {
		s.origins[o.host] = o
	}
	for _, address := range opts.URLs {
		o, err := parseOrigin(address)
		if err != nil {
			return nil, err
		}
		s.origins[o.host] = o
	}
	var err error
	if s.files, err = readPage(); err != nil {
		return nil, err
	}
	s.version = versionOf(s.files)
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /api/door", s.door)
	s.mux.HandleFunc("POST /api/sign-in", s.signIn)
	s.mux.HandleFunc("GET /api/events", s.known(s.events))
	s.mux.HandleFunc("GET /api/devices", s.known(s.devices))
	s.mux.HandleFunc("POST /api/devices/sign-out", s.known(s.signOut))
	s.mux.HandleFunc("POST /api/front", s.known(s.front))
	s.mux.HandleFunc("GET /api/notifications", s.known(s.notifications))
	s.mux.HandleFunc("POST /api/notifications", s.known(s.subscribe))
	s.mux.HandleFunc("GET /api/folders", s.known(s.folders))
	s.mux.HandleFunc("POST /api/send", s.known(s.send))
	s.mux.HandleFunc("POST /api/start", s.known(s.begin))
	s.mux.HandleFunc("POST /api/answer", s.known(s.answerQuestion))
	s.mux.HandleFunc("GET /api/question", s.known(s.question))
	s.mux.HandleFunc("GET /api/recap", s.known(s.recap))
	s.mux.HandleFunc("GET /api/changes", s.known(s.changes))
	s.mux.HandleFunc("POST /api/stop", s.known(s.about("stop the session", func(ctx context.Context, id, _ string) error { return opts.Sessions.Stop(ctx, id) })))
	s.mux.HandleFunc("POST /api/rename", s.known(s.about("rename the session", opts.Sessions.Rename)))
	s.mux.HandleFunc("POST /api/mode", s.known(s.about("change the mode", opts.Sessions.SetMode)))
	s.mux.HandleFunc("POST /api/model", s.known(s.about("change the model", opts.Sessions.SetModel)))
	s.mux.HandleFunc("GET /api/offers", s.known(s.offers))
	s.mux.HandleFunc("POST /api/end", s.known(s.about("end the session", func(ctx context.Context, id, _ string) error { return opts.Sessions.End(ctx, id) })))
	return s, nil
}

// Serve answers on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	// farewell is the time for the last word to the pages.
	const farewell = 150 * time.Millisecond
	asked := ctx.Done()
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	srv := &http.Server{
		Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: maxHeaderBytes,
		ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return ctx },
	}
	s.mu.Lock()
	s.life = ctx
	s.mu.Unlock()
	for _, watch := range []func(context.Context){s.watchDoor, s.watchList} {
		go func() {
			defer crash.Recover()
			watch(ctx)
		}()
	}
	go func() {
		defer crash.Recover()
		select {
		case <-ctx.Done():
		case <-asked: // nothing new is done from here on, and the pages hear why they get no answer
			s.closing.Store(true)
			s.tell(func(*stream) bool { return true }, "closed", struct{}{})
			time.Sleep(farewell)
			stop()
		}
		_ = srv.Close() // the streams never end by themselves
	}()
	err := srv.Serve(&fewConnections{Listener: l, free: make(chan struct{}, maxConnections)})
	stop()
	s.answers.Lock() // once those on their way have come or gone
	defer s.answers.Unlock()
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return err
}

// fewConnections accepts no more connections at once than fit into free.
type fewConnections struct {
	net.Listener
	free chan struct{}
}

func (l *fewConnections) Accept() (net.Conn, error) {
	l.free <- struct{}{}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.free
		return nil, err
	}
	return &countedConn{Conn: conn, done: func() { <-l.free }}, nil
}

type countedConn struct {
	net.Conn
	once sync.Once
	done func()
}

func (c *countedConn) Close() error {
	c.once.Do(c.done)
	return c.Conn.Close()
}

// The page has all of its scripts and styles in files of its own, so that nothing which a
// model wrote can ever run in it.
const contentPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; " +
	"manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// ServeHTTP implements http.Handler: it checks who asks before anything else sees the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", contentPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	here, ok := s.origins[strings.ToLower(r.Host)]
	if !ok {
		// A foreign name that leads here is how a page of somebody else would talk to kode.
		refuse(w, http.StatusMisdirectedRequest, "host", "kode web is not open under this address. Open one that kode web names, or set web.url in ~/.kode/config.yaml and start kode web again; a proxy in front has to pass the Host header on.")
		return
	}
	api := strings.HasPrefix(r.URL.Path, "/api/")
	switch from := r.Header.Get("Origin"); {
	case from != "" && from != here.String(),
		from == "" && r.Method != http.MethodGet && r.Method != http.MethodHead,
		api && r.Header.Get("Sec-Fetch-Site") != "" && r.Header.Get("Sec-Fetch-Site") != "same-origin":
		refuse(w, http.StatusForbidden, "origin", "This request does not come from the page of kode.")
		return
	}
	most, within := int64(maxRequestBytes), requestTime
	if r.URL.Path == "/api/send" || r.URL.Path == "/api/start" { // with pictures, over a phone
		most, within = maxMessageBytes, messageTime
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(within))
	_ = rc.SetWriteDeadline(time.Now().Add(within))
	r.Body = http.MaxBytesReader(w, r.Body, most)
	if !api {
		s.file(w, r)
		return
	}
	if s.closing.Load() {
		refuse(w, http.StatusServiceUnavailable, "closed", "This page was turned off on the computer.")
		return
	}
	if _, pattern := s.mux.Handler(r); pattern == "" {
		refuse(w, http.StatusNotFound, "path", "There is nothing here.")
		return
	}
	s.mux.ServeHTTP(w, r)
}

type pageFile struct {
	body []byte
	kind string
	tag  string
}

func readPage() (map[string]pageFile, error) {
	files := map[string]pageFile{}
	entries, err := pageFiles.ReadDir("page")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		body, err := pageFiles.ReadFile("page/" + e.Name())
		if err != nil {
			return nil, err
		}
		files["/"+e.Name()] = newPageFile(e.Name(), body)
	}
	for name, icon := range map[string]struct {
		size   int
		ground bool
	}{"icon-180.png": {180, true}, "icon-192.png": {192, true}, "icon-512.png": {512, true}, "badge.png": {96, false}} {
		body, err := ui.AppIcon(icon.size, icon.ground)
		if err != nil {
			return nil, err
		}
		files["/"+name] = newPageFile(name, body)
	}
	axolotls, err := ui.AxolotlsForPage()
	if err != nil {
		return nil, err
	}
	drawn, err := json.Marshal(axolotls)
	if err != nil {
		return nil, err
	}
	files["/axolotls.js"] = newPageFile("axolotls.js", slices.Concat([]byte("export default "), drawn))
	files["/"] = files["/index.html"]
	// The worker keeps the page for a time without a network, so it changes when that does.
	names, all := slices.Sorted(maps.Keys(files)), sha256.New()
	names = slices.DeleteFunc(names, func(name string) bool { return name == workerFile || name == "/index.html" })
	for _, name := range names {
		_, _ = io.WriteString(all, name+files[name].tag)
	}
	list, err := json.Marshal(append(names, versionFile))
	if err != nil {
		return nil, err
	}
	head := fmt.Sprintf("const version = \"kode-%x\", files = %s\n", all.Sum(nil)[:8], list)
	files[workerFile] = newPageFile(workerFile, append([]byte(head), files[workerFile].body...))
	files[versionFile] = newPageFile(versionFile, []byte(fmt.Sprintf("export default %q\n", versionOf(files))))
	return files, nil
}

const workerFile = "/worker.js"

// versionFile is how a page knows which one it is: a newer kode may serve another one while it is open.
const versionFile = "/version.js"

// versionOf is the version of the page. The worker knows all of its files.
func versionOf(files map[string]pageFile) string { return strings.Trim(files[workerFile].tag, `"`) }

func newPageFile(name string, body []byte) pageFile {
	kind := mime.TypeByExtension(path.Ext(name))
	if path.Ext(name) == ".webmanifest" {
		kind = "application/manifest+json"
	}
	sum := sha256.Sum256(body)
	return pageFile{body: body, kind: kind, tag: `"` + hex.EncodeToString(sum[:8]) + `"`}
}

// file answers with a file of the page, which holds nothing of the user.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	f, ok := s.files[r.URL.Path]
	if !ok || r.Method != http.MethodGet && r.Method != http.MethodHead {
		refuse(w, http.StatusNotFound, "path", "There is nothing here.")
		return
	}
	w.Header().Set("Cache-Control", "no-cache") // asked for each time, and sent when it is another one
	w.Header().Set("ETag", f.tag)
	w.Header().Set("Content-Type", f.kind)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(f.body))
}

// problem is what the page is told when something does not work. Code is for the page, and
// Text for the user.
type problem struct {
	Code string `json:"code"`
	Text string `json:"text"`
	Left int    `json:"left,omitempty"` // tries for a sign-in code
	*ConfirmError
}

func refuse(w http.ResponseWriter, status int, code, text string) {
	answer(w, status, problem{Code: code, Text: text})
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the other end is gone when that fails
}

// failed answers for something that went wrong on this machine. What it was is told only there,
// as it may name files.
func (s *Server) failed(w http.ResponseWriter, what string, err error) {
	s.opts.Log(what + ": " + err.Error())
	refuse(w, http.StatusInternalServerError, "failed", "That did not work: "+what+". "+cmp.Or(s.opts.More, "kode web says more in its terminal."))
}

// read decodes the body of a request into v. Only a script can send JSON, and a browser asks
// before it lets one of another page do so.
func read(w http.ResponseWriter, r *http.Request, v any) bool {
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		refuse(w, http.StatusUnsupportedMediaType, "kind", "This needs JSON.")
		return false
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			refuse(w, http.StatusRequestEntityTooLarge, "large", "That is too much for one message.")
			return false
		}
		refuse(w, http.StatusBadRequest, "form", "kode cannot read this request.")
		return false
	}
	return true
}

const cookieLife = 180 * 24 * time.Hour

// cookieName is the name of the cookie of a device. Over HTTPS the browser itself keeps it to
// this one host.
func cookieName(here origin) string {
	if here.secure() {
		return "__Host-kode"
	}
	return "kode"
}

func (s *Server) setCookie(w http.ResponseWriter, here origin, secret string, life time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName(here), Value: secret, Path: "/", MaxAge: int(life.Seconds()),
		HttpOnly: true, Secure: here.secure(), SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) here(r *http.Request) origin { return s.origins[strings.ToLower(r.Host)] }

func (s *Server) device(r *http.Request) (Device, bool) {
	here := s.here(r)
	c, err := r.Cookie(cookieName(here))
	if err != nil {
		return Device{}, false
	}
	page := r.Header.Get("Kode-Page")
	if page == "" {
		page = r.URL.Query().Get("kept") // the request for the events can have no header of its own
	}
	return s.opts.Door.Known(Proof{Cookie: c.Value, Page: page}, here.secure())
}

// known lets only devices in that have signed in.
func (s *Server) known(next func(http.ResponseWriter, *http.Request, Device)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dev, ok := s.device(r)
		if !ok {
			refuse(w, http.StatusUnauthorized, "sign-in", "This device is not signed in.")
			return
		}
		next(w, r, dev)
	}
}

// door tells the page what to show first. It says nothing about the user to a stranger but
// the name of the computer, which the sign-in needs.
func (s *Server) door(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.device(r)
	answer(w, http.StatusOK, doorSays{Machine: s.opts.Machine, SignedIn: ok, Device: dev.Name, CodeOpen: s.opts.Door.CodeOpen(), Here: s.self})
}

// doorSays is what anybody hears who opens the page.
type doorSays struct {
	Machine  string `json:"machine"`
	SignedIn bool   `json:"signedIn"`
	Device   string `json:"device"`
	CodeOpen bool   `json:"codeOpen"`
	Here     string `json:"here"` // see Reach
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	var in struct{ Code, Name string }
	if !read(w, r, &in) {
		return
	}
	proof, dev, err := s.opts.Door.SignIn(in.Code, in.Name)
	if wrong, ok := errors.AsType[WrongCodeError](err); ok {
		answer(w, http.StatusForbidden, problem{Code: "wrong", Text: "That is not the code.", Left: wrong.Left})
		return
	}
	switch {
	case errors.Is(err, ErrCodeEnded):
		refuse(w, http.StatusGone, "ended", "This code has ended.")
		return
	case err != nil:
		s.failed(w, "sign in", err)
		return
	}
	s.setCookie(w, s.here(r), proof.Cookie, cookieLife)
	s.opts.Log(fmt.Sprintf("%s signed in", dev.Name))
	s.tell(func(st *stream) bool { return st.device != dev.ID }, "device", map[string]string{"name": dev.Name})
	answer(w, http.StatusOK, map[string]string{"name": dev.Name, "keep": proof.Page})
}

// deviceRow is a device as the page shows it, without its hash.
type deviceRow struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	Seen    time.Time `json:"seen"`
	This    bool      `json:"this"`
}

func (s *Server) devices(w http.ResponseWriter, _ *http.Request, dev Device) {
	all, err := s.opts.Door.Devices()
	if err != nil {
		s.failed(w, "list the devices", err)
		return
	}
	rows := make([]deviceRow, len(all))
	for i, d := range all {
		rows[i] = deviceRow{ID: d.ID, Name: d.Name, Created: d.Created, Seen: d.Seen, This: d.ID == dev.ID}
	}
	answer(w, http.StatusOK, map[string]any{"devices": rows})
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request, dev Device) {
	var in struct{ ID string }
	if !read(w, r, &in) {
		return
	}
	if err := s.opts.Door.SignOut(in.ID); errors.Is(err, ErrNoDevice) {
		refuse(w, http.StatusNotFound, "gone", "That device is signed out already.")
		return
	} else if err != nil {
		s.failed(w, "sign the device out", err)
		return
	}
	s.closeGone()
	if in.ID == dev.ID {
		s.setCookie(w, s.here(r), "", -time.Second)
	}
	answer(w, http.StatusOK, struct{}{})
}
