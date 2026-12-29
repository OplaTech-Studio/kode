package ui

import (
	"container/list"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// LinkOptions configures terminal hyperlinks (OSC 8) and inline images in
// rendered Markdown. The zero value keeps the plain text form.
type LinkOptions struct {
	// Enabled is set when the terminal supports OSC 8 hyperlinks.
	Enabled bool
	// ResolvePath maps a file reference such as "internal/ui/x.go" to an
	// absolute path inside the workspace, or reports false. nil disables file
	// links and inline images.
	ResolvePath func(ref string) (absPath string, ok bool)
	// Images is the terminal's inline image protocol for local images.
	Images ImageProtocol
	// ImagesInCells says that it can show them as text, too (kitty's Unicode
	// placeholders), as fullscreen needs it.
	ImagesInCells bool
}

const (
	// maxLinkURLBytes bounds a hyperlink target; longer ones print as text.
	maxLinkURLBytes = 2048
	// maxLinkCacheEntries bounds the per-renderer resolver cache.
	maxLinkCacheEntries = 4096
	osc8Close           = "\x1b]8;;\x1b\\"
)

func osc8Open(target string) string { return "\x1b]8;;" + target + "\x1b\\" }

// linker turns Markdown links, bare URLs and file references into hyperlink
// targets and finds local images to draw. A nil *linker means both are off.
// It is shared by every stream of one Renderer, so its caches are locked.
type linker struct {
	links   bool
	images  ImageProtocol
	resolve func(string) (string, bool)
	inCells atomic.Bool
	// fullscreen is on: images are drawn in cells, or not at all.
	fullscreen atomic.Bool
	// screen turns the plots of the conversation in fullscreen.
	screen *Screen

	mu        sync.Mutex
	paths     map[string]string // file reference -> absolute path, "" when unresolved
	imgs      map[string]*list.Element
	imgLRU    list.List // *cachedImage, most recently drawn first
	imgsBytes int
}

func newLinker(opts LinkOptions) *linker {
	if opts.Images != ImageNone && opts.ResolvePath == nil {
		opts.Images = ImageNone
	}
	if !opts.Enabled && opts.Images == ImageNone {
		return nil
	}
	lk := &linker{links: opts.Enabled, images: opts.Images, resolve: opts.ResolvePath}
	lk.inCells.Store(opts.ImagesInCells)
	return lk
}

// NoImagesInCells is for a terminal that has turned out not to show them.
func (r *Renderer) NoImagesInCells() { r.links.inCells.Store(false) }

func (lk *linker) linksOn() bool { return lk != nil && lk.links }
func (lk *linker) imagesOn() bool {
	return lk != nil && lk.images != ImageNone && (lk.inCells.Load() || !lk.fullscreen.Load())
}

// safeLinkURL validates raw as a hyperlink target: http, https or file
// scheme, no control, bidi, space or backslash characters, at most
// maxLinkURLBytes. Other characters outside RFC 3986 are percent-encoded, so
// only printable ASCII reaches the escape sequence.
func safeLinkURL(raw string) (string, bool) {
	if raw == "" || len(raw) > maxLinkURLBytes {
		return "", false
	}
	for _, r := range raw {
		if r <= ' ' || r == '\\' || r == utf8.RuneError || unsafeRune(r) {
			return "", false
		}
	}
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c >= utf8.RuneSelf || strings.IndexByte("\"<>^`{|}", c) >= 0 {
			const hex = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		} else {
			b.WriteByte(c)
		}
	}
	s := b.String()
	if len(s) > maxLinkURLBytes {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" || strings.ContainsFunc(u.Host, func(r rune) bool { return r == '%' || r >= utf8.RuneSelf }) {
			return "", false
		}
	case "file":
		if u.Path == "" || u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", false
		}
	default:
		return "", false
	}
	return s, true
}

// mdTarget returns the hyperlink target of a Markdown link destination and
// the dim hint printed after its label, so a label cannot pass for another
// site: the host when the label does not name it, or the file reference as
// written (a decoded path could hold control characters). A file: URL links
// only to a file the resolver places in the workspace, like a bare path.
func (lk *linker) mdTarget(label, href string) (target, hint string, ok bool) {
	if target, ok = safeLinkURL(href); ok {
		u, _ := url.Parse(target)
		if strings.EqualFold(u.Scheme, "file") {
			if target, ok = lk.fileURL(u.Path); !ok {
				return "", "", false
			}
			if strings.TrimSpace(label) != href {
				hint = href
			}
			return target, hint, true
		}
		if host := strings.ToLower(u.Hostname()); !labelNamesHost(label, host) {
			hint = TermSafe(host)
		}
		return target, hint, true
	}
	if target, ok = lk.fileURL(href); ok && strings.TrimSpace(label) != href {
		hint = href
	}
	return target, hint, ok
}

// labelNamesHost reports whether some word of label is a URL or domain whose
// host is exactly host.
func labelNamesHost(label, host string) bool {
	if host == "" {
		return false
	}
	for _, w := range strings.Fields(strings.ToLower(label)) {
		w = strings.Trim(w, "*_~`'\"()[]<>.,:;!?")
		if i := strings.Index(w, "://"); i >= 0 {
			w = w[i+3:]
		}
		if j := strings.IndexAny(w, "/:?#"); j >= 0 {
			w = w[:j]
		}
		if w == host {
			return true
		}
	}
	return false
}

// autoLink finds a bare http(s) URL or a resolvable file reference in the
// word starting at s[i]. The word ends at whitespace; one opening bracket or
// quote and trailing punctuation are not part of the link. s[start:end] is
// the linked text.
func (lk *linker) autoLink(s string, i int) (start, end int, target string, ok bool) {
	tokEnd := i
	for tokEnd < len(s) && !isSpaceByte(s[tokEnd]) {
		tokEnd++
	}
	if tokEnd-i > maxLinkURLBytes+2 {
		return 0, 0, "", false
	}
	start = i
	if strings.IndexByte(`("'<`, s[i]) >= 0 {
		start++
	}
	tok := trimLinkTail(s[start:tokEnd])
	if tok == "" {
		return 0, 0, "", false
	}
	end = start + len(tok)
	if hasPrefixFold(tok, "http://") || hasPrefixFold(tok, "https://") {
		target, ok = safeLinkURL(tok)
	} else {
		target, ok = lk.fileURL(tok)
	}
	return start, end, target, ok
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// trimLinkTail drops sentence punctuation after a URL or path, and a closing
// bracket that has no opening one inside it.
func trimLinkTail(tok string) string {
	parens := strings.Count(tok, ")") - strings.Count(tok, "(")
	brackets := strings.Count(tok, "]") - strings.Count(tok, "[")
	for tok != "" {
		switch c := tok[len(tok)-1]; {
		case strings.IndexByte(".,:;!?'\"*_~>", c) >= 0:
		case c == ')' && parens > 0:
			parens--
		case c == ']' && brackets > 0:
			brackets--
		default:
			return tok
		}
		tok = tok[:len(tok)-1]
	}
	return tok
}

// fileURL returns the file:// target of a reference such as "a/b.go",
// "a/b.go:12" or "a/b.go:12:5" when it names a file in the workspace.
func (lk *linker) fileURL(ref string) (string, bool) {
	abs, ok := lk.resolveRef(splitLineSuffix(ref))
	if !ok {
		return "", false
	}
	return safeLinkURL((&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String())
}

// resolveRef asks the resolver about a file reference once per renderer;
// words that cannot be a path are never looked up.
func (lk *linker) resolveRef(path string) (string, bool) {
	if lk == nil || lk.resolve == nil || !isFileCandidate(path) {
		return "", false
	}
	lk.mu.Lock()
	defer lk.mu.Unlock()
	if abs, ok := lk.paths[path]; ok {
		return abs, abs != ""
	}
	abs, ok := lk.resolve(path)
	if !ok || !filepath.IsAbs(abs) {
		abs = ""
	}
	// ponytail: the cache is dropped when full; an LRU only if long sessions miss often.
	if lk.paths == nil || len(lk.paths) >= maxLinkCacheEntries {
		lk.paths = make(map[string]string)
	}
	lk.paths[path] = abs
	return abs, abs != ""
}

// splitLineSuffix drops a trailing ":line" or ":line:col".
func splitLineSuffix(ref string) string {
	for range 2 {
		i := strings.LastIndexByte(ref, ':')
		if i <= 0 || i == len(ref)-1 || strings.TrimLeft(ref[i+1:], "0123456789") != "" {
			break
		}
		ref = ref[:i]
	}
	return ref
}

// isFileCandidate reports whether word looks like a path: path characters
// only, and a '/' or a file extension with a letter in it.
func isFileCandidate(word string) bool {
	if word == "" || len(word) > 1024 || word == "." || word == ".." {
		return false
	}
	for _, r := range word {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-/~+@", r) {
			return false
		}
	}
	if strings.Contains(word, "/") {
		return true
	}
	dot := strings.LastIndexByte(word, '.')
	if dot <= 0 || dot == len(word)-1 || len(word)-dot > 11 {
		return false
	}
	return strings.ContainsFunc(word[dot+1:], unicode.IsLetter)
}
