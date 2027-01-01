package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// A text over one of these is known only as a whole.
	maxHashedBytes = 1 << 20
	maxHashedLines = 20000

	maxFilesTold  = 5 // one line each; the others are counted
	maxPlacesTold = 8 // of one file
	// mostTold is how often the model hears of a file that it does not read again: what a
	// program writes all the time is different every time.
	mostTold = 3
	// fewLines is the length of a file of which every changed place is named.
	fewLines = 20

	maxNamedWords = 100 // of one message, which may be a pasted program
	maxNameBlanks = 3
)

// News that are not about lines or cells.
const (
	fileChanged = "changed"
	fileDeleted = "deleted"
	fileAsKnown = "again as it was before"
)

const fileNewsHead = "[kode: these files have changed since you last saw them or the user named them, and not by an edit of yours. " +
	"Their content is not shown here; lines and cells have the numbers that they have now.]"

// knownFile is what is kept of a file that the agent has read or the user has named, to say
// later what somebody else changed in it: hashes, never the content. One is replaced as a
// whole and not changed.
type knownFile struct {
	sum   [32]byte
	size  int64
	lines string // hashBytes for each line, "" for a file that is no text or too long
	cells []knownCell
	// since stands for all of that in a conversation that was resumed: the file is known
	// as it was then.
	since time.Time

	seen  fileStamp // at the last look
	news  string    // what was different then
	told  string    // what the model takes it for, in the same words
	times int       // how often it was told
}

type knownCell struct{ id, source, outputs string }

// fileStamp tells without reading it whether a file may have changed. The one of a file
// that is not there has the size -1.
type fileStamp struct{ size, modified int64 }

const hashBytes = 8

var hashSeed = maphash.MakeSeed()

func hashOf(text string) string {
	return string(binary.LittleEndian.AppendUint64(nil, maphash.String(hashSeed, text)))
}

func knownAs(key string, data []byte) *knownFile {
	k := &knownFile{sum: sha256Bytes(data), size: int64(len(data))}
	if isNotebook(key) {
		if nb, err := decodeNotebook(data); err == nil && nb.Cells != nil {
			k.cells = make([]knownCell, len(nb.Cells))
			for i, c := range nb.Cells {
				outputs, _ := json.Marshal(c.Outputs) // strings only
				k.cells[i] = knownCell{string(c.ID), hashOf(c.Type + "\n" + string(c.Source)), hashOf(string(outputs))}
			}
			return k
		}
	}
	if len(data) > maxHashedBytes || holdsNUL(string(data)) || bytes.HasPrefix(data, pdfMagic) || llm.ImageMediaType(data) != "" {
		return k
	}
	if lines := textutil.SplitNormalizedLines(string(data)); len(lines) <= maxHashedLines {
		var b strings.Builder
		b.Grow(len(lines) * hashBytes)
		for _, line := range lines {
			b.WriteString(hashOf(line))
		}
		k.lines = b.String()
	}
	return k
}

// differs says what is different in now, which has another sum, in a few words.
func (k *knownFile) differs(now *knownFile) string {
	switch {
	case k.cells != nil && now.cells != nil:
		return cellNews(k.cells, now.cells)
	case k.lines != "" && now.lines != "":
		return lineNews(lineHashes(k.lines), lineHashes(now.lines))
	}
	return fileChanged
}

func lineHashes(lines string) []string {
	hashes := make([]string, 0, len(lines)/hashBytes)
	for ; lines != ""; lines = lines[hashBytes:] {
		hashes = append(hashes, lines[:hashBytes])
	}
	return hashes
}

// lineNews names the lines that differ. Of a file that only grows, or that is written anew
// again and again, it says the same every time, and so the model hears it once.
func lineNews(was, now []string) string {
	places := ui.Places(was, now)
	if len(places) == 0 {
		return "" // only the line ends are others
	}
	if p := places[0]; len(places) == 1 && p.Was == len(was) && p.WasCount <= 1 && p.IsCount > p.WasCount {
		return fmt.Sprintf("new lines from line %d on", p.Is)
	}
	var changed, added, gone []string
	nChanged, nAdded := 0, 0
	for _, p := range places {
		span := strconv.Itoa(p.Is)
		if p.IsCount > 1 {
			span += "-" + strconv.Itoa(p.Is+p.IsCount-1)
		}
		switch {
		case p.IsCount == 0:
			gone = append(gone, span)
		case p.WasCount == 0:
			added, nAdded = append(added, span), nAdded+p.IsCount
		default:
			changed, nChanged = append(changed, span), nChanged+p.IsCount
		}
	}
	if len(now) > fewLines && 2*(nChanged+nAdded) > len(now) {
		return "changed in most of its lines"
	}
	return joinNews(listed("changed", "line", nChanged, changed), listed("new", "line", nAdded, added), listed("lines gone after", "line", len(gone), gone))
}

// cellNews names the cells that differ. What else a notebook holds, such as how often a cell
// has run, is no news.
func cellNews(was, now []knownCell) string {
	var changed, added, outputs, gone []string
	name := func(i int, c knownCell) string {
		if c.id == "" {
			return strconv.Itoa(i + 1)
		}
		return fmt.Sprintf("%d (id %s)", i+1, c.id)
	}
	left := make([]bool, len(was))
	before, moved := -1, false
	for i, from := range cellsFrom(was, now) {
		switch {
		case from < 0:
			added = append(added, name(i, now[i]))
			continue
		case was[from].source != now[i].source:
			changed = append(changed, name(i, now[i]))
		case was[from].outputs != now[i].outputs:
			outputs = append(outputs, name(i, now[i]))
		}
		left[from], before, moved = true, from, moved || from < before
	}
	for i, c := range was {
		if !left[i] {
			gone = append(gone, name(i, c))
		}
	}
	order := ""
	if moved {
		order = "cells in another order"
	}
	return joinNews(listed("changed", "cell", len(changed), changed), listed("new", "cell", len(added), added),
		listed("other output of", "cell", len(outputs), outputs), listed("deleted, by the numbers of before,", "cell", len(gone), gone), order)
}

// cellsFrom returns for each cell of now which one of was it is, or -1 for a new one. Cells
// without ids are told by what stands around them.
func cellsFrom(was, now []knownCell) []int {
	from := slices.Repeat([]int{-1}, len(now))
	nameless := func(c knownCell) bool { return c.id == "" }
	if !slices.ContainsFunc(was, nameless) && !slices.ContainsFunc(now, nameless) {
		at := make(map[string]int, len(was))
		for i, c := range was {
			at[c.id] = i
		}
		for i, c := range now {
			if old, ok := at[c.id]; ok {
				from[i] = old
			}
		}
		return from
	}
	sources := func(cells []knownCell) (out []string) {
		for _, c := range cells {
			out = append(out, c.source)
		}
		return out
	}
	i, old := 0, 0
	same := func(n int) {
		for range n {
			from[i] = old
			i, old = i+1, old+1
		}
	}
	for _, p := range ui.Places(sources(was), sources(now)) {
		start := p.Is - 1
		if p.IsCount == 0 {
			start = p.Is
		}
		same(start - i)
		both := min(p.WasCount, p.IsCount)
		same(both)
		i, old = i+p.IsCount-both, old+p.WasCount-both
	}
	same(len(now) - i)
	return from
}

func listed(what, noun string, n int, names []string) string {
	if len(names) == 0 {
		return ""
	}
	more := ""
	if left := len(names) - maxPlacesTold; left > 0 {
		names, more = names[:maxPlacesTold], fmt.Sprintf(" and %d more", left)
	}
	return what + " " + textutil.Plural(n, noun, noun+"s") + " " + strings.Join(names, ", ") + more
}

func joinNews(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), "; ")
}

// heard reports whether the model knows all that k.news says.
func (k *knownFile) heard() bool {
	return k.news == k.told || k.times == mostTold || k.news == fileChanged && k.told != "" && k.told != fileDeleted
}

// knownFiles are the files that are known now.
func (t *ReadTracker) knownFiles() map[string]*knownFile {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return maps.Clone(t.known)
}

// replaceKnown puts now in the place of was, unless the agent has read the file meanwhile.
// Without now the file is not known any more.
func (t *ReadTracker) replaceKnown(key string, was, now *knownFile) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.known[key] != was:
	case now == nil:
		delete(t.known, key)
	default:
		t.known[key] = now
	}
}

// madeByKode says that the file key holds data because a tool of kode wrote that, for this
// agent or for another one: it is no news then. The agent may still have to read it.
func (t *ReadTracker) madeByKode(key string, data []byte) {
	if was := t.knownFiles()[key]; was != nil {
		t.replaceKnown(key, was, knownAs(key, data))
	}
}

// knownAgain is known after the conversation went back to where the agent had read the files
// of sums. What it was told since then it has not heard.
func knownAgain(known map[string]*knownFile, sums map[string][32]byte) map[string]*knownFile {
	again := make(map[string]*knownFile, len(sums))
	for key, sum := range sums {
		k := knownFile{sum: sum}
		if was := known[key]; was != nil && was.sum == sum {
			k = *was
			k.told, k.times = "", 0
		}
		again[key] = &k
	}
	return again
}

// look compares the file key with what is known of it. It reads the file only when its
// stamp is another one and the agent may read it. A file that a tool of kode is at work on
// is left for the next time.
func (s *sharedFSState) look(ctx context.Context, key string, was *knownFile) *knownFile {
	if was.times == mostTold {
		return was
	}
	info, err := os.Stat(key)
	gone := errors.Is(err, fs.ErrNotExist)
	if err != nil && !gone {
		return was
	}
	stamp := fileStamp{size: -1}
	if !gone {
		stamp = stampOf(info)
	}
	if stamp == was.seen {
		return was
	}
	unlock, free := s.pathLocks.TryLock(key)
	if !free {
		return was
	}
	defer unlock()

	now := *was
	now.seen, now.news, now.since = stamp, "", time.Time{}
	target, mayRead := s.knownTarget(ctx, key)
	switch {
	case !mayRead:
	case gone:
		if was.since.IsZero() { // else it may have gone before, by a command of the agent
			now.news = fileDeleted
		}
	case stamp.size > maxReadableFileBytes, was.size > 0 && stamp.size != was.size && stamp.size > maxHashedBytes && !isNotebook(key):
		now.news = fileChanged
	default:
		data, failed := readRegularFileViaRoot(target, key)
		if failed != nil {
			break
		}
		if !was.since.IsZero() && !info.ModTime().After(was.since) {
			now = *knownAs(key, data)
			now.seen = stamp
		} else if sha256Bytes(data) != was.sum {
			now.news = was.differs(knownAs(key, data))
		}
	}
	s.defaultTracker.replaceKnown(key, was, &now)
	return &now
}

func stampOf(info os.FileInfo) fileStamp {
	return fileStamp{info.Size(), info.ModTime().UnixNano()}
}

// knownTarget is where read_file would read the file key for the main agent without asking
// anybody, if it would.
func (s *sharedFSState) knownTarget(ctx context.Context, key string) (target resolvedReadTarget, ok bool) {
	main := AgentContext{Authorizer: s.defaultAuth}
	target, _, _, asks := (&readFileTool{state: s}).resolveReadRootLocal(WithAgentContext(ctx, main), key)
	return target, !asks && target.denied == nil && s.workspaceReadDeny(main, target) == nil
}

// ownChanges is run for the commands of the agents and for the hooks: a known file that one
// of them changes is no news, unless somebody else had changed it before, or it changes so
// late that the user may have saved it.
func (s *sharedFSState) ownChanges(run CommandRunner) CommandRunner {
	return func(ctx context.Context, spec procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
		before := s.defaultTracker.knownFiles()
		for key, k := range before {
			if k = s.look(ctx, key, k); k.news != "" {
				delete(before, key)
				continue
			}
			before[key] = k
		}
		started := time.Now()
		defer func() {
			for key, k := range before {
				info, err := os.Stat(key)
				switch {
				case errors.Is(err, fs.ErrNotExist):
					s.defaultTracker.replaceKnown(key, k, nil)
				case err != nil || stampOf(info) == k.seen || info.ModTime().Sub(started) >= ownChange:
				default:
					if target, ok := s.knownTarget(ctx, key); ok {
						if data, failed := readRegularFileViaRoot(target, key); failed == nil {
							s.defaultTracker.replaceKnown(key, k, knownAs(key, data))
						}
					}
				}
			}
		}()
		return run(ctx, spec, policy)
	}
}

// FileNews is the block that tells the main agent, with the message said of the user, which
// files somebody else has changed since the agent read them or the user named them, or "".
// It says where and not what: the agent reads that when it needs it. files are their names,
// for the user. The files that said names are known from now on.
func (r *Registry) FileNews(ctx context.Context, said string) (block string, files []string) {
	if r == nil || r.fsState == nil {
		return "", nil
	}
	s := r.fsState
	type fileNews struct {
		name, text string
		modified   int64
	}
	var news []fileNews
	for key, k := range s.defaultTracker.knownFiles() {
		k = s.look(ctx, key, k)
		if k.heard() {
			continue
		}
		told := *k
		told.told, told.times = k.news, k.times+1
		s.defaultTracker.replaceKnown(key, k, &told)
		name, ok := s.fileName(key)
		if !ok {
			name = key
		}
		news = append(news, fileNews{ui.SingleLineTermSafe(filepath.ToSlash(name)), cmp.Or(k.news, fileAsKnown), k.seen.modified})
	}
	for _, name := range s.namedFiles(said) {
		s.know(ctx, name)
	}
	if len(news) == 0 {
		return "", nil
	}
	slices.SortFunc(news, func(a, b fileNews) int { // what was saved last is what the message is about
		return cmp.Or(cmp.Compare(b.modified, a.modified), cmp.Compare(a.name, b.name))
	})
	lines := []string{fileNewsHead}
	for i, n := range news {
		files = append(files, n.name)
		if i < maxFilesTold {
			lines = append(lines, n.name+": "+n.text)
		}
	}
	if more := len(news) - maxFilesTold; more > 0 {
		lines = append(lines, "and "+countLabel(more, "more file", "more files"))
	}
	return ui.ContextBlock("files_changed", strings.Join(lines, "\n")), files
}

// know keeps what the workspace file name is like, if the agent may read it.
func (s *sharedFSState) know(ctx context.Context, name string) {
	key := s.trackerKeyForRel(name)
	target, ok := s.knownTarget(ctx, key)
	if !ok || s.defaultTracker.knownFiles()[key] != nil {
		return
	}
	if data, failed := readRegularFileViaRoot(target, key); failed == nil {
		s.defaultTracker.replaceKnown(key, nil, knownAs(key, data))
	}
}

// KnowFrom starts anew with the files of a conversation that is resumed, which the agent
// knows as they were when it was saved; with none of them when saved is no time. It has to
// read one again before it changes it.
func (r *Registry) KnowFrom(history []llm.Message, saved time.Time) {
	if r == nil || r.fsState == nil {
		return
	}
	s := r.fsState
	s.defaultTracker.Reset()
	if saved.IsZero() {
		return
	}
	for _, m := range history {
		var names []string
		if m.Role == llm.RoleUser {
			names = s.namedFiles(ui.TypedText(m.Content))
		}
		for _, call := range m.ToolCalls {
			var args struct {
				Path string `json:"path"`
			}
			if !slices.Contains([]string{"read_file", "edit_file", "write_file", notebookEditName}, call.Name) || json.Unmarshal([]byte(call.Arguments), &args) != nil {
				continue
			}
			if name, ok := s.fileName(args.Path); ok {
				names = append(names, name)
			}
		}
		for _, name := range names {
			s.defaultTracker.replaceKnown(s.trackerKeyForRel(name), nil, &knownFile{since: saved})
		}
	}
}

// placeInFile is what names a line behind the name of a file: lab.go:12, lab.go#L3-8.
var placeInFile = regexp.MustCompile(`(?:#L|:)\d[\dL:-]*$`)

// namedFiles are the files of the workspace that text names, by their names there.
func (s *sharedFSState) namedFiles(text string) (names []string) {
	spelledNames(text, func(word string) bool { return strings.ContainsAny(word, "./") }, func(spelled string) bool {
		name, ok := s.fileName(spelled)
		if !ok {
			return false
		}
		info, err := s.lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		names = append(names, name)
		return true
	})
	return names
}

// spelledNames calls is with what may be the name of a file in text, for each word that
// looks like the end of one, until is takes it.
func spelledNames(text string, endsName func(word string) bool, is func(spelled string) bool) {
	words := strings.Fields(strings.ReplaceAll(text, "](", " ")) // the two parts of a link
	tried := 0
	for i, word := range words {
		if !endsName(word) {
			continue
		}
		if tried++; tried > maxNamedWords {
			break
		}
		for from := i; from >= max(0, i-maxNameBlanks); from-- { // a name may have blanks
			spelled := strings.TrimLeft(strings.Join(words[from:i+1], " "), "([{<@\"'`*")
			spelled = strings.TrimRight(spelled, ")]}>\"'`*,;:!?.")
			if is(placeInFile.ReplaceAllString(spelled, "")) {
				break
			}
		}
	}
}
