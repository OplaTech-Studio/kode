package slash

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// listsDir has the lists of the providers below ~/.kode, so that /model shows them at once. They are
// what each provider tells everybody, or at least this user.
const listsDir = "model-lists"

// listAge is how old a list may get before it is asked for anew. The old one is there until then.
const listAge = 24 * time.Hour

// listFormat is the number of the form in which lists are kept. One of another form is none.
const listFormat = 1

// modelList is what a provider offers.
type modelList struct {
	Format int
	At     time.Time
	Models []llm.ModelInfo

	asking bool
	asked  bool
	err    error
}

// modelLists are the lists of all providers, each fetched once somebody needs it. They live as long
// as /model is open.
type modelLists struct {
	ctx     context.Context
	dir     string // "" keeps nothing
	address func(provider string) string
	ask     func(ctx context.Context, provider string) ([]llm.ModelInfo, error)
	changed chan struct{}

	mu      sync.Mutex
	lists   map[string]*modelList
	version int // goes up whenever one of them changes
}

func (r *Router) newModelLists(ctx context.Context) *modelLists {
	dir := ""
	if home := r.opts.Workspace.HomeDir; home != "" {
		dir = filepath.Join(home, listsDir)
	}
	return &modelLists{
		ctx: ctx, dir: dir, ask: r.opts.Models.ListModels, changed: make(chan struct{}, 1), lists: map[string]*modelList{},
		address: func(provider string) string { return r.config().Providers[provider].BaseURL },
	}
}

// file is where the list of provider is kept. Another address is another list.
func (l *modelLists) file(provider string) string {
	sum := sha256.Sum256([]byte(provider + "\n" + l.address(provider)))
	return filepath.Join(l.dir, hex.EncodeToString(sum[:8])+".json")
}

// of is the list of provider as it is known now, from the file at most. The caller only reads it.
func (l *modelLists) of(provider string) modelList {
	l.mu.Lock()
	defer l.mu.Unlock()
	return *l.ofLocked(provider)
}

func (l *modelLists) ofLocked(provider string) *modelList {
	if list := l.lists[provider]; list != nil {
		return list
	}
	list := &modelList{}
	l.lists[provider] = list
	if l.dir == "" {
		return list
	}
	var kept modelList
	if raw, err := os.ReadFile(l.file(provider)); err == nil && json.Unmarshal(raw, &kept) == nil && kept.Format == listFormat {
		*list = kept
	}
	return list
}

// need asks provider for its list, unless that is known and new enough. It does not wait.
func (l *modelLists) need(provider string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	list := l.ofLocked(provider)
	if list.asked || len(list.Models) > 0 && time.Since(list.At) < listAge {
		return
	}
	list.asking, list.asked = true, true
	l.version++
	go func() {
		defer crash.Recover()
		models, err := l.ask(l.ctx, provider)
		if err == nil && len(models) == 0 {
			err = errors.New("its list is empty")
		}
		l.mu.Lock()
		list.asking, list.err = false, err
		l.version++
		if err == nil {
			list.Format, list.At, list.Models = listFormat, time.Now(), models
			l.keepLocked(provider, *list)
		}
		l.mu.Unlock()
		l.tell()
	}()
}

func (l *modelLists) versionNow() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.version
}

func (l *modelLists) tell() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// keepLocked writes the list down. One that cannot be written is asked for again the next time.
func (l *modelLists) keepLocked(provider string, list modelList) {
	if l.dir == "" {
		return
	}
	if raw, err := json.Marshal(list); err == nil && os.MkdirAll(l.dir, 0o700) == nil {
		_ = config.AtomicWriteFile(l.file(provider), raw, 0o600)
	}
}

// wait is need, and returns the list once it is there.
func (l *modelLists) wait(provider string) modelList {
	l.need(provider)
	for {
		list := l.of(provider)
		if !list.asking {
			return list
		}
		select {
		case <-l.ctx.Done():
			return list
		case <-l.changed:
		}
	}
}

// find is the entry for a model of provider, as far as its list is known.
func (l *modelLists) find(provider, name string) (llm.ModelInfo, bool) {
	models := l.of(provider).Models
	i := slices.IndexFunc(models, func(m llm.ModelInfo) bool { return strings.EqualFold(m.ID, name) })
	if i < 0 {
		return llm.ModelInfo{}, false
	}
	return models[i], true
}

// note says how whole the list of provider is.
func (list modelList) note(provider string, now time.Time) string {
	provider = ui.TermSafe(provider)
	why := ""
	if list.err != nil {
		why = provider + " does not answer: " + ui.TermSafe(list.err.Error())
	}
	switch {
	case len(list.Models) == 0 && list.asking:
		return "asking " + provider + " for its models…"
	case len(list.Models) == 0 && why != "":
		return "type a name to use it all the same · " + why
	case len(list.Models) == 0:
		return ""
	}
	out := fmt.Sprintf("%d models", len(llm.Fit(list.Models)))
	reasons := map[string]int{}
	for _, m := range list.Models {
		if m.Unfit != "" {
			reasons[m.Unfit]++
		}
	}
	var left []string
	for _, reason := range slices.Sorted(maps.Keys(reasons)) {
		left = append(left, fmt.Sprintf("%s: %d", reason, reasons[reason]))
	}
	if len(left) > 0 {
		out = joinNote(out, "left out, as kode cannot use them: "+strings.Join(left, ", "))
	}
	if age := now.Sub(list.At); age >= listAge && !list.asking && why != "" {
		out = joinNote(fmt.Sprintf("%d days old", int(age/listAge)), joinNote(why, out))
	}
	if list.asking {
		out = joinNote(out, "asking for what is new")
	}
	return out
}

// usedFile has the models that were used last, the newest first, one "provider/model" in each line.
const usedFile = "used"

// used are the models that were used last.
func (l *modelLists) used() []string {
	if l.dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(l.dir, usedFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return strings.Fields(string(raw))
}

// use notes that spec is in use from now on.
func (l *modelLists) use(spec config.ModelSpec) {
	if l.dir == "" {
		return
	}
	path := filepath.Join(l.dir, usedFile)
	unlock, err := config.LockFile(path)
	if err != nil {
		return
	}
	defer unlock()
	id := modelID(spec)
	ids := append([]string{id}, slices.DeleteFunc(l.used(), func(old string) bool { return old == id })...)
	_ = config.AtomicWriteFile(path, []byte(strings.Join(ids[:min(len(ids), 50)], "\n")+"\n"), 0o600)
}

// modelID tells a model from that of the same name at another provider.
func modelID(spec config.ModelSpec) string {
	return defaultProviderName(spec.Provider) + "/" + strings.ToLower(spec.Model)
}
