package browser

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// A page of the workspace is opened by its path. A file:// address could read the whole
// machine, and a server for it would be open to everyone on this machine. Instead the
// browser asks for a host whose name only it knows, and the proxy, which is kode, answers
// with files of the workspace.

func newFilesHost() string {
	return "workspace-" + strings.ToLower(rand.Text()[:12]) + ".localhost"
}

// isFiles reports whether u is an address of a file of the workspace.
func (m *Manager) isFiles(u *url.URL) bool {
	return u != nil && u.Scheme == "http" && u.Host == m.filesHost && u.User == nil
}

// fileAddress is the address for what browser_open was given: a path becomes one of the
// workspace's host, anything else is left to the checks of an address.
func (m *Manager) fileAddress(given string) (string, error) {
	name, isURL := strings.CutPrefix(given, "file://")
	if !isURL && (strings.Contains(given, "://") || hasForbiddenSchemePrefix(given)) {
		return given, nil
	}
	rest := ""
	if u, err := url.Parse(given); isURL && err == nil && (u.Host == "" || u.Host == "localhost") {
		if _, err := os.Lstat(name); err != nil { // a name as it is written goes first
			if at := strings.IndexAny(given, "?#"); at > 0 {
				rest = given[at:]
			}
			name = u.Path
		}
	}
	if _, _, err := m.openFile(name); err != nil { // a page may be opened at a part or with a query
		if at := strings.IndexAny(name, "?#"); at > 0 {
			name, rest = name[:at], name[at:]
		}
	}
	if filepath.IsAbs(name) {
		dir, _ := os.Stat(m.opts.Workspace.WorktreeRoot)
		rel, ok := pathguard.BelowByIdentity(dir, name)
		if !ok && isURL {
			return given, nil // refused like every file outside
		}
		if !ok {
			return "", fmt.Errorf("%s is outside of the workspace", name)
		}
		name = rel
	}
	f, info, err := m.openFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the workspace has no file %s; an address begins with https:// or, on this machine, http://", name)
	}
	if err != nil {
		return "", err
	}
	_ = f.Close()
	at := "/" + filepath.ToSlash(filepath.Clean(name))
	if info.IsDir() {
		at = strings.TrimSuffix(at, ".")
		at = strings.TrimSuffix(at, "/") + "/"
	}
	return (&url.URL{Scheme: "http", Host: m.filesHost, Path: at}).String() + rest, nil
}

// openFile opens a file or a directory that a page may read: one of the workspace, which
// the rules let kode read, and whose name says that it is no secret or bookkeeping.
func (m *Manager) openFile(name string) (*os.File, fs.FileInfo, error) {
	name = filepath.Clean(name)
	if hasDotName(name) {
		return nil, nil, staysPrivate(name)
	}
	dir := m.opts.Workspace.WorktreeRoot
	if dir == "" || m.opts.Authorizer == nil {
		return nil, nil, fs.ErrNotExist
	}
	if dec, reason := m.opts.Authorizer.CheckReadThroughLinks(dir, filepath.ToSlash(name)); dec != agent.DecisionAllow {
		return nil, nil, &policyDeniedError{reason: reason}
	}
	guards, err := buildBrowserPathGuards(m.opts.Workspace)
	if err == nil {
		err = pathguard.CheckAll(guards, name) // a second name of one of kode's own files
	}
	if err != nil {
		return nil, nil, err
	}
	target, err := behindLinks(dir, name)
	if err != nil {
		return nil, nil, err
	}
	if hasDotName(target) {
		return nil, nil, staysPrivate(name)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(target, os.O_RDONLY|syscall.O_NONBLOCK, 0) // opening a pipe would wait for its writer
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() && !info.IsDir() || !pathguard.LiesAt(root, target, info)) { // or a link took its place
		err = fs.ErrNotExist
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// behindLinks is the file of dir that name leads to, named without a link in it.
func behindLinks(dir, name string) (string, error) {
	real, err := filepath.EvalSymlinks(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	top, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(real); err == nil && os.SameFile(info, top) {
		return ".", nil
	}
	target, ok := pathguard.BelowByIdentity(top, real)
	if !ok {
		return "", fmt.Errorf("%s leads out of the workspace", name)
	}
	return target, nil
}

func hasDotName(name string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(name), "/"), func(part string) bool {
		return strings.HasPrefix(part, ".") && part != "."
	})
}

func staysPrivate(name string) error {
	return fmt.Errorf("the browser is not given %s: names that begin with a dot stay private", name)
}

// serveFile answers a request for a file of the workspace, and gives nil for any other.
func (m *Manager) serveFile(req *http.Request) *http.Response {
	if !m.isFiles(req.URL) {
		return nil
	}
	resp := &http.Response{ProtoMajor: 1, ProtoMinor: 1, Request: req, Close: true, Body: http.NoBody, Header: http.Header{
		"Cache-Control": {"no-store"},
		// A page of the workspace that leads to another site tells it the name of the host,
		// and any page may load a script from a host that it knows.
		"Cross-Origin-Resource-Policy": {"same-origin"}, "Referrer-Policy": {"same-origin"},
	}}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		resp.StatusCode = http.StatusMethodNotAllowed
		return resp
	}
	name := strings.TrimPrefix(path.Clean("/"+req.URL.Path), "/")
	f, info, err := m.openFile(name)
	if err == nil && info.IsDir() {
		_ = f.Close()
		if !strings.HasSuffix(req.URL.Path, "/") {
			resp.StatusCode = http.StatusMovedPermanently
			resp.Header.Set("Location", (&url.URL{Path: req.URL.Path + "/", RawQuery: req.URL.RawQuery}).String())
			return resp
		}
		name = path.Join(name, "index.html")
		f, info, err = m.openFile(name)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir():
		resp.StatusCode = http.StatusNotFound
	case err != nil:
		resp.StatusCode = http.StatusForbidden
	default:
		resp.StatusCode, resp.Body, resp.ContentLength = http.StatusOK, f, info.Size()
		if kind := mime.TypeByExtension(path.Ext(name)); kind != "" {
			resp.Header.Set("Content-Type", kind)
		}
		return resp
	}
	if f != nil {
		_ = f.Close()
	}
	return resp
}
