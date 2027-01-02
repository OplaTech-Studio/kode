package slash_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pickAnswer chooses row idx (with key, 0 for Enter); idx -1 cancels.
type pickAnswer struct {
	idx int
	key rune
}

// scriptDialogs answers each dialog with the next scripted answer and records
// what was asked. A dialog without an answer left cancels.
type scriptDialogs struct {
	// models answer /model in order, and tabs records what it showed then.
	models    []modelAnswer
	tabs      [][]ui.PickTab
	said      []string // what it told of the last choice
	picks     []pickAnswer
	confirms  []bool
	lines     []string
	titles    []string
	items     [][]ui.PickItem
	questions []string
	labels    []string
	// secrets answer AskSecret in order; secretLabels records what it asked.
	secrets      []string
	secretLabels []string
}

// modelAnswer chooses the model row of /model, or the name typed in tab.
type modelAnswer struct {
	row   string
	key   rune
	typed string
}

func (d *scriptDialogs) CanAnswer() bool { return true }

// PickTabs goes to the tab where its answer is, and waits for the list there.
func (d *scriptDialogs) PickTabs(ctx context.Context, t ui.Tabs) (ui.TabChoice, bool, error) {
	t.Need(t.Tab)
	lists := t.Lists()
	if len(d.models) > 0 {
		provider, _, _ := strings.Cut(d.models[0].row, "/")
		if i := slices.IndexFunc(lists, func(l ui.PickTab) bool { return l.Name == provider }); i >= 0 {
			t.Need(i)
			lists = t.Lists()
		}
	}
	for slices.ContainsFunc(lists, func(l ui.PickTab) bool { return strings.Contains(l.Note, "asking ") }) {
		select {
		case <-t.Changed:
		case <-ctx.Done():
			return ui.TabChoice{}, false, ctx.Err()
		}
		lists = t.Lists()
	}
	d.titles, d.tabs, d.said = append(d.titles, t.Title), append(d.tabs, lists), append(d.said, t.Said)
	if len(d.models) == 0 {
		return ui.TabChoice{}, false, nil
	}
	a := d.models[0]
	d.models = d.models[1:]
	if a.typed != "" {
		if !lists[t.Tab].AnyName {
			return ui.TabChoice{}, false, fmt.Errorf("%s takes no name", lists[t.Tab].Name)
		}
		return ui.TabChoice{Tab: t.Tab, Typed: a.typed}, true, nil
	}
	if _, ok := rowIn(lists, a.row); !ok {
		return ui.TabChoice{}, false, fmt.Errorf("no row %s in %+v", a.row, lists)
	}
	return ui.TabChoice{Tab: t.Tab, Row: a.row, Key: a.key}, true, nil
}

// rowIn is the row of the model id, such as default/gpt-5.
func rowIn(lists []ui.PickTab, id string) (ui.PickRow, bool) {
	for _, l := range lists {
		for _, row := range l.Rows {
			if row.ID == id {
				return row, true
			}
		}
	}
	return ui.PickRow{}, false
}

// shown is the row of the model id as /model showed it the last time.
func (d *scriptDialogs) shown(t *testing.T, id string) ui.PickRow {
	t.Helper()
	row, ok := rowIn(d.tabs[len(d.tabs)-1], id)
	if !ok {
		t.Fatalf("no row %s in %+v", id, d.tabs[len(d.tabs)-1])
	}
	return row
}

func (d *scriptDialogs) Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, _, ok, err := d.PickKey(ctx, title, items)
	return idx, ok, err
}

func (d *scriptDialogs) PickKey(_ context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	d.titles, d.items = append(d.titles, title), append(d.items, items)
	if len(d.picks) == 0 || d.picks[0].idx < 0 {
		return 0, 0, false, nil
	}
	a := d.picks[0]
	d.picks = d.picks[1:]
	return a.idx, a.key, true, nil
}

func (d *scriptDialogs) Confirm(_ context.Context, question string) (bool, error) {
	d.questions = append(d.questions, question)
	if len(d.confirms) == 0 {
		return false, nil
	}
	yes := d.confirms[0]
	d.confirms = d.confirms[1:]
	return yes, nil
}

func (d *scriptDialogs) AskLine(_ context.Context, label, def string) (string, bool, error) {
	d.labels = append(d.labels, label)
	if len(d.lines) == 0 {
		return "", false, nil
	}
	v := d.lines[0]
	d.lines = d.lines[1:]
	if v == "" {
		v = def
	}
	return v, true, nil
}

func (d *scriptDialogs) AskSecret(_ context.Context, label string) (config.Secret, bool, error) {
	d.secretLabels = append(d.secretLabels, label)
	if len(d.secrets) == 0 {
		return config.Secret{}, false, nil
	}
	v := d.secrets[0]
	d.secrets = d.secrets[1:]
	return config.NewSecret(v), true, nil
}

const userConfig = `# mine
models:
  main:
    model: gpt-4.1 # daily
    context_window: 1000000
  fast:
    model: gpt-4.1-mini
    context_window: 128000
  choices:
    - model: gpt-4.1
      context_window: 1000000
    - model: gpt-5 # thinking
      context_window: 400000
      pricing: {input_per_1m: 1.25, output_per_1m: 10.0}
      reasoning_effort: medium
      efforts: [low, medium, high]
`

type modelEnv struct {
	home   string
	path   string
	models *llm.Router
	router *slash.Router
	dlg    *scriptDialogs
}

// newModelEnv loads userConfig from a temp kode home, as kode does at start,
// with the provider at baseURL ("" for one that cannot list models).
func newModelEnv(t *testing.T, baseURL string, dlg *scriptDialogs) *modelEnv {
	t.Helper()
	var client llm.Client = &nopClient{}
	if baseURL != "" {
		client = openai.NewClient(openai.Options{BaseURL: baseURL, APIKey: config.NewSecret("sk-test")})
	}
	return openModelEnv(t, userConfig, map[string]llm.Client{"default": client}, dlg)
}

func openModelEnv(t *testing.T, text string, clients map[string]llm.Client, dlg *scriptDialogs) *modelEnv {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	models, err := llm.NewRouter(clients, cfg.Models)
	if err != nil {
		t.Fatal(err)
	}
	opts := slash.Options{Models: models, Config: cfg, Workspace: config.WorkspacePaths{HomeDir: home, UserHomeDir: home}}
	if dlg != nil {
		opts.Picker = dlg
	}
	return &modelEnv{home: home, path: path, models: models, router: slash.NewRouter(opts), dlg: dlg}
}

func (e *modelEnv) run(t *testing.T, line string) string {
	t.Helper()
	res, err := e.router.Dispatch(context.Background(), line)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return res.Output
}

func (e *modelEnv) saved(t *testing.T) config.ModelsConfig {
	t.Helper()
	raw, err := os.ReadFile(e.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# mine") || !strings.Contains(string(raw), "# daily") {
		t.Errorf("config lost its comments:\n%s", raw)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(e.path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Models
}

func (e *modelEnv) main(t *testing.T) config.ModelSpec {
	t.Helper()
	_, m, err := e.models.Main()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const four, five, mini = "default/gpt-4.1", "default/gpt-5", "default/gpt-4.1-mini"

// What is in use comes first, and then what was used last. Who has one provider that lists nothing
// sees one list.
func TestSlashModelShowsWhatIsInUseFirst(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{})
	ids := func() (out []string) {
		if out := env.run(t, "/model"); out != "cancelled" {
			t.Fatalf("/model = %q", out)
		}
		for _, row := range env.dlg.tabs[len(env.dlg.tabs)-1][0].Rows {
			out = append(out, row.ID)
		}
		return out
	}
	if got, want := ids(), []string{four, mini, five}; !slices.Equal(got, want) || env.dlg.titles[0] != "Select a model" || len(env.dlg.tabs[0]) != 1 {
		t.Fatalf("it shows %v in %d tabs, want %v in one", got, len(env.dlg.tabs[0]), want)
	}
	main := env.dlg.shown(t, four)
	if !main.Current || main.Role != "main" || !slices.Equal(main.Cells, []string{"", "1M", "price ?", ""}) {
		t.Errorf("the main one = %+v", main)
	}
	keys := ""
	for _, k := range main.Keys {
		keys += string(k.Key)
	}
	if other := env.dlg.shown(t, five); keys != "msfbd" || other.Current || !slices.Equal(other.Cells, []string{"", "400k", "$1.25/$10", ""}) || !slices.Contains(other.Facts, "reasoning low medium high") {
		t.Errorf("keys %q, another one = %+v", keys, other)
	}
	for _, name := range []string{"old-one", "older-one"} {
		if _, err := config.SaveModelChoice(env.path, config.ModelSpec{Model: name, ContextWindow: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	env.models.SetChoices(env.saved(t).Choices)
	if got, want := ids(), []string{four, mini, "default/older-one", "default/old-one", five}; !slices.Equal(got, want) {
		t.Errorf("the last one added comes first: %v, want %v", got, want)
	}
	env.run(t, "/model old-one")
	env.run(t, "/model gpt-4.1")
	if got, want := ids(), []string{four, mini, "default/old-one", "default/older-one", five}; !slices.Equal(got, want) {
		t.Errorf("the last one used comes first: %v, want %v", got, want)
	}
}

func TestSlashEffortChangesOnlyTheLevel(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five}}, picks: []pickAnswer{{idx: 2}, {idx: 0}}})
	if _, err := env.router.Dispatch(t.Context(), "/effort high"); err == nil || !strings.Contains(err.Error(), "gpt-4.1 has no reasoning levels") {
		t.Errorf("for a model without levels: %v", err)
	}
	env.run(t, "/model") // gpt-5 as the config has it, at medium
	if m := env.main(t); m.Model != "gpt-5" || m.ReasoningEffort != "medium" {
		t.Errorf("main = %+v", m)
	}
	if out := env.run(t, "/effort HIGH"); out != "model set to gpt-5 (high)" {
		t.Errorf("/effort HIGH = %q", out)
	}
	if out := env.run(t, "/effort"); out != "model set to gpt-5 (high)" || env.main(t).ReasoningEffort != "high" {
		t.Errorf("/effort with a pick = %q", out)
	}
	if _, err := env.router.Dispatch(t.Context(), "/effort max"); err == nil || !strings.Contains(err.Error(), "must be one of: low, medium, high") {
		t.Errorf("a level that the model does not have: %v", err)
	}
	if m := env.main(t); m.Model != "gpt-5" || m.ReasoningEffort != "high" {
		t.Errorf("main = %+v", m)
	}
}

// Enter has a model answer in this session, without another question, and m makes it the one of
// every session.
func TestSlashModelForThisSessionAndForAll(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five}}})
	before, _ := os.ReadFile(env.path)
	if out := env.run(t, "/model"); out != "model set to gpt-5 (medium) for this session" {
		t.Fatalf("/model = %q", out)
	}
	if m := env.main(t); m.Model != "gpt-5" || m.ContextWindow != 400000 || m.Pricing.OutputPer1M != 10 || len(env.dlg.items)+len(env.dlg.questions) != 0 {
		t.Errorf("main = %+v, and it asked %v", m, env.dlg.titles)
	}
	if after, _ := os.ReadFile(env.path); string(after) != string(before) {
		t.Errorf("the choice for a session changed the file:\n%s", after)
	}
	env.run(t, "/model")
	if now, was := env.dlg.shown(t, five), env.dlg.shown(t, four); now.Role != "in this session" || !now.Current || was.Role != "main" {
		t.Errorf("rows = %+v %+v", now, was)
	}

	if _, err := config.RemoveModelChoice(env.path, config.ModelSpec{Model: "gpt-4.1"}); err != nil {
		t.Fatal(err)
	}
	env.models.SetChoices(env.saved(t).Choices)
	env.dlg.models, env.dlg.picks = []modelAnswer{{row: five, key: 'm'}}, []pickAnswer{{idx: 0}}
	if out := env.run(t, "/model"); !strings.HasPrefix(out, "main model set to gpt-5 (low) (saved to ") {
		t.Fatalf("/model m = %q", out)
	}
	if level := env.dlg.items[0]; env.dlg.titles[3] != "Reasoning level for gpt-5" || !level[1].Current {
		t.Errorf("the level is asked with %q %+v", env.dlg.titles[3], level)
	}
	saved := env.saved(t)
	if m := saved.Main; m.Model != "gpt-5" || m.ContextWindow != 400000 || m.ReasoningEffort != "low" || len(m.Efforts) != 3 || m.Pricing.InputPer1M != 1.25 {
		t.Errorf("saved main = %+v", m)
	}
	for name, m := range map[string]config.ModelsConfig{"file": saved, "session": env.models.ModelsSnapshot()} {
		if _, ok := m.FindChoice("gpt-4.1"); !ok {
			t.Errorf("%s: the main model of before cannot be chosen any more", name)
		}
	}
}

// A model whose level nobody has chosen yet does not think the least because of an enter.
func TestTheLevelOfANewMainModelIsThatOfItsProvider(t *testing.T) {
	t.Parallel()
	api := fakeModelsAPI(t, http.StatusOK, `{"data": [{"id": "thinker", "context_length": 200000, "supported_parameters": ["tools", "reasoning_effort"]}]}`)
	env := newModelEnv(t, api, &scriptDialogs{models: []modelAnswer{{row: "default/thinker", key: 'm'}}, picks: []pickAnswer{{idx: 0}}})
	env.run(t, "/model")
	if rows := env.dlg.items[0]; rows[0].Label != "as its provider has it" || !rows[0].Current || len(rows) != 5 {
		t.Errorf("levels = %+v", rows)
	}
	if m := env.saved(t).Main; m.Model != "thinker" || m.ReasoningEffort != "" || len(m.Efforts) != 4 {
		t.Errorf("saved main = %+v", m)
	}
}

func TestLeavingTheListChangesNothing(t *testing.T) {
	t.Parallel()
	for name, answers := range map[string][]modelAnswer{"esc at the model": nil, "esc at the level": {{row: five, key: 'm'}}} {
		env := newModelEnv(t, "", &scriptDialogs{models: answers})
		before, _ := os.ReadFile(env.path)
		if out := env.run(t, "/model"); out != "cancelled" {
			t.Errorf("%s: /model = %q", name, out)
		}
		if after, _ := os.ReadFile(env.path); string(after) != string(before) || env.main(t).Model != "gpt-4.1" {
			t.Errorf("%s: something has changed", name)
		}
	}
}

// A model that a tier works with stays on the list, and so does what its provider is for.
func TestTheStrongModelIsNotRemovedUnnoticed(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 's'}, {row: five, key: 'd'}}, picks: []pickAnswer{{idx: 0}}})
	env.run(t, "/model") // the list stays open, with what came of a key in its title
	if want := "gpt-5 is the strong model; make another one strong before removing it"; env.dlg.said[2] != want || len(env.dlg.questions) != 0 {
		t.Errorf("after d it says %q, want %q", env.dlg.said[2], want)
	}
	if roles, _ := config.ProviderUsers(env.saved(t), "default"); !slices.Contains(roles, "strong") {
		t.Errorf("its provider is used by %q only", roles)
	}
}

func TestSlashModelKeysRemoveAndSetFast(t *testing.T) {
	t.Parallel()

	t.Run("d removes after a yes", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 'd'}}, confirms: []bool{true}})
		if out := env.run(t, "/model"); !strings.HasPrefix(out, "removed gpt-5 from your models (saved to ") {
			t.Fatalf("/model d = %q", out)
		}
		if env.dlg.questions[0] != "remove gpt-5 from your models?" {
			t.Errorf("question = %q", env.dlg.questions[0])
		}
		if _, ok := env.saved(t).FindChoice("gpt-5"); ok {
			t.Error("gpt-5 still in the file")
		}
		if _, ok := env.models.ModelsSnapshot().FindChoice("gpt-5"); ok {
			t.Error("gpt-5 still in the session")
		}
	})
	t.Run("d then no keeps it", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 'd'}}, confirms: []bool{false}})
		if out := env.run(t, "/model"); out != "cancelled" {
			t.Fatalf("/model d n = %q", out)
		}
		if _, ok := env.saved(t).FindChoice("gpt-5"); !ok {
			t.Error("gpt-5 removed after a no")
		}
	})
	t.Run("d refuses the model in use", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: four, key: 'd'}}})
		if out := env.run(t, "/model"); out != "gpt-4.1 is the model in use; switch to another model before removing it" {
			t.Fatalf("/model d on main = %q", out)
		}
		if len(env.dlg.questions) != 0 {
			t.Error("asked to confirm a refused removal")
		}
		if _, ok := env.saved(t).FindChoice("gpt-4.1"); !ok {
			t.Error("main removed from the file")
		}
	})
	t.Run("f sets the fast model and tags its row", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 'f'}}})
		if out := env.run(t, "/model"); !strings.HasPrefix(out, "fast model set to gpt-5 (medium) (saved to ") {
			t.Fatalf("/model f = %q", out)
		}
		if f := env.saved(t).Fast; f.Model != "gpt-5" || f.ContextWindow != 400000 || f.ReasoningEffort != "medium" || f.Efforts != nil {
			t.Errorf("saved fast = %+v", f)
		}
		if _, f, _ := env.models.Fast(); f.Model != "gpt-5" {
			t.Errorf("session fast = %+v", f)
		}
		env.run(t, "/model")
		if row := env.dlg.shown(t, five); row.Role != "fast" {
			t.Errorf("fast row = %+v", row)
		}
	})
}

func TestSlashModelSetsTheStrongModel(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 's'}}, picks: []pickAnswer{{idx: 2}}})
	if out := env.run(t, "/model"); !strings.HasPrefix(out, "strong model set to gpt-5 (high) (saved to ") || !strings.Contains(out, "plan mode") {
		t.Fatalf("/model s = %q", out)
	}
	if s := env.saved(t).Strong; s.Model != "gpt-5" || s.ReasoningEffort != "high" || len(s.Efforts) != 3 {
		t.Errorf("saved strong = %+v", s)
	}
	if s := env.models.ModelsSnapshot(); s.Strong.Model != "gpt-5" || s.Main.Model != "gpt-4.1" {
		t.Errorf("session = %+v", s)
	}
	env.run(t, "/model")
	if row := env.dlg.shown(t, five); row.Role != "strong" {
		t.Errorf("strong row = %+v", row)
	}
}

func TestSlashModelSetsABackup(t *testing.T) {
	t.Parallel()
	b, onMain, remove := modelAnswer{row: five, key: 'b'}, modelAnswer{row: four, key: 'b'}, modelAnswer{row: five, key: 'd'}
	for name, tc := range map[string]struct {
		keys   []modelAnswer
		backup []string
		says   string
	}{
		"on":                    {[]modelAnswer{b}, []string{"gpt-5"}, "backup model set to gpt-5 (saved to "},
		"on and off again":      {[]modelAnswer{b, b}, nil, "gpt-5 is no backup any more"},
		"the model in use":      {[]modelAnswer{onMain}, nil, "gpt-4.1 is the model in use"},
		"removed from the list": {[]modelAnswer{b, remove}, nil, "removed gpt-5 from your models"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newModelEnv(t, "", &scriptDialogs{models: tc.keys, confirms: []bool{true}})
			if out := env.run(t, "/model"); !strings.Contains(out, tc.says) {
				t.Errorf("%q does not say %q", out, tc.says)
			}
			for where, m := range map[string]config.ModelSpec{"file": env.saved(t).Main, "session": env.models.ModelsSnapshot().Main} {
				if !slices.Equal(m.Fallbacks, tc.backup) || m.Model != "gpt-4.1" {
					t.Errorf("%s: %+v, want the backups %v", where, m, tc.backup)
				}
			}
			if doctor, want := env.run(t, "/doctor"), "backup model: none"; tc.backup != nil {
				if !strings.Contains(doctor, "[ok] backup model: gpt-5 takes over") {
					t.Errorf("/doctor does not name the backup:\n%s", doctor)
				}
			} else if !strings.Contains(doctor, want) {
				t.Errorf("/doctor does not say %q:\n%s", want, doctor)
			}
			if row, _ := rowIn(env.dlg.tabs[len(env.dlg.tabs)-1], five); (row.Role == "backup") != (tc.backup != nil) {
				t.Errorf("row = %+v", row)
			}
		})
	}
}

// The best backup is the same model at another provider. Both are in the list, with all
// that the user has written about them, and neither is ever taken for the other.
func TestTheSameModelOfAnotherProviderIsABackup(t *testing.T) {
	t.Parallel()
	api := fakeModelsAPI(t, http.StatusOK, `{"data":[{"id":"gpt-4.1","context_length":900000},{"id":"gpt-5","context_length":900000}]}`)
	clients := map[string]llm.Client{"default": &nopClient{}, "other": openai.NewClient(openai.Options{BaseURL: api, APIKey: config.NewSecret("sk-test")})}
	text := userConfig + "providers:\n  default: {base_url: http://127.0.0.1:1/v1}\n  other: {base_url: " + api + "}\n"
	env := openModelEnv(t, text, clients, &scriptDialogs{})
	do := func(answers ...modelAnswer) string {
		env.dlg.models = answers
		return env.run(t, "/model")
	}
	const fourThere, fiveThere = "other/gpt-4.1", "other/gpt-5"
	if out := do(modelAnswer{row: fourThere, key: 'b'}); !strings.Contains(out, "backup model set to gpt-4.1") || !strings.Contains(out, "goes to other then") {
		t.Fatalf("/model b = %q", out)
	}
	is := func(m config.ModelSpec, provider string) bool {
		return m.Same(config.ModelSpec{Provider: provider, Model: "gpt-4.1"})
	}
	check := func(when, main string, backups ...string) {
		t.Helper()
		for where, m := range map[string]config.ModelsConfig{"file": env.saved(t), "session": env.models.ModelsSnapshot()} {
			if !is(m.Main, main) || !slices.Equal(m.Main.Fallbacks, backups) || !is(m.Choices[0], "default") || m.Choices[0].ContextWindow != 1000000 {
				t.Errorf("%s, %s: %+v", when, where, m)
			}
		}
	}
	check("with a backup", "default", "gpt-4.1")
	if doctor := env.run(t, "/doctor"); !strings.Contains(doctor, "gpt-4.1 of other takes over") {
		t.Errorf("/doctor says\n%s", doctor)
	}
	if _, m, err := env.models.Choice("gpt-4.1"); err != nil || !is(m, "default") {
		t.Errorf("a sub-agent with that model asks %+v, %v", m, err)
	}
	if !env.models.FailOver(env.models.Chosen(), &llm.APIError{StatusCode: http.StatusTooManyRequests}, false) || !is(env.models.ModelsSnapshot().Main, "other") {
		t.Errorf("%+v did not take over", env.models.ModelsSnapshot().Main)
	}

	do(modelAnswer{row: fourThere, key: 'm'})
	check("in its place", "other", "gpt-4.1") // now the one of default is the backup
	do(modelAnswer{row: four, key: 'm'})
	check("back again", "default", "gpt-4.1")

	do(modelAnswer{row: fiveThere}) // which the user has from default already
	env.run(t, "/model gpt-4.1")
	if m := env.saved(t); len(m.Choices) != 4 || m.Choices[1].ContextWindow != 400000 || m.Choices[3].Provider != "other" || m.Choices[3].ContextWindow != 900000 {
		t.Errorf("saved %+v", m.Choices)
	}
	if out := do(modelAnswer{row: fiveThere, key: 'b'}); !strings.Contains(out, "gpt-5 of default comes first") {
		t.Errorf("a backup by an ambiguous name: %q", out)
	}
	env.dlg.confirms = []bool{true}
	do(modelAnswer{row: fourThere, key: 'd'})
	check("removed", "default")
}

// While the backup does the work, the list still shows and keeps the models as the user
// has set them: the main one cannot become its own backup or be removed.
func TestSlashModelKeepsTheMainModelWhileItsBackupWorks(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{
		models:   []modelAnswer{{row: five, key: 'b'}, {row: four, key: 'b'}, {row: four, key: 'd'}},
		confirms: []bool{true},
	})
	env.models.SetFallbacks([]string{"gpt-5"})
	if !env.models.FailOver(env.models.Chosen(), &llm.APIError{StatusCode: http.StatusTooManyRequests}, false) {
		t.Fatal("the backup did not take over")
	}
	env.models.SetFallbacks(nil)
	out := env.run(t, "/model")
	for _, want := range []string{"backup model set to gpt-5", "gpt-4.1 is the model in use; its backup", "gpt-4.1 is the model in use; switch"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q does not say %q", out, want)
		}
	}
	if m := env.saved(t); m.Main.Model != "gpt-4.1" || !slices.Equal(m.Main.Fallbacks, []string{"gpt-5"}) {
		t.Errorf("saved %+v", m)
	}
	if main, backup := env.dlg.shown(t, four), env.dlg.shown(t, five); main.Role != "main" || main.Current || backup.Role != "backup" || !backup.Current {
		t.Errorf("rows = %+v %+v", main, backup)
	}
	if doctor := env.run(t, "/doctor"); !strings.Contains(doctor, "gpt-5 takes over while the provider of gpt-4.1") {
		t.Errorf("/doctor says\n%s", doctor)
	}
}

func TestSlashModelSetsAllTiersWithoutLeavingTheList(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{
		models: []modelAnswer{{row: five, key: 's'}, {row: five, key: 'm'}, {row: four, key: 'f'}},
		picks:  []pickAnswer{{idx: 2}, {idx: 0}},
	})
	out := env.run(t, "/model")
	for _, want := range []string{"strong model set to gpt-5 (high)", "main model set to gpt-5 (low)", "fast model set to gpt-4.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q does not say %q", out, want)
		}
	}
	saved, now := env.saved(t), env.models.ModelsSnapshot()
	for name, m := range map[string]config.ModelsConfig{"file": saved, "session": now} {
		if m.Main.Model != "gpt-5" || m.Main.ReasoningEffort != "low" || m.Strong.Model != "gpt-5" || m.Fast.Model != "gpt-4.1" {
			t.Errorf("%s: %+v", name, m)
		}
	}
	// The list comes back and says what was done.
	if said := env.dlg.said[len(env.dlg.said)-1]; !strings.HasPrefix(said, "fast model set to gpt-4.1 (saved to ") {
		t.Errorf("it says %q", said)
	}
	if fast, main := env.dlg.shown(t, four), env.dlg.shown(t, five); fast.Role != "fast" || main.Role != "main · strong" || !main.Current {
		t.Errorf("rows = %+v %+v", fast, main)
	}
}

// fakeModelsAPI serves GET /v1/models with body (status 200), or status alone.
func fakeModelsAPI(t *testing.T, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

const providerModels = `{"data": [
	{"id": "gpt-5"},
	{"id": "kimi-k2", "context_length": 262144, "pricing": {"prompt": "0.0000006", "completion": "0.0000025"},
	 "architecture": {"input_modalities": ["text", "image"]}},
	{"id": "qwen3-coder"}
]}`

// What a provider lists is used like what the user has set up. Its details go into the config, and
// only what nobody knows is asked.
func TestSlashModelUsesWhatAProviderLists(t *testing.T) {
	t.Parallel()
	const kimi, qwen = "default/kimi-k2", "default/qwen3-coder"
	for name, tc := range map[string]struct {
		answer modelAnswer
		lines  []string
		want   config.ModelSpec
		says   []string
		asks   []string
	}{
		"all is known": {
			modelAnswer{row: kimi}, nil,
			config.ModelSpec{Provider: "default", Model: "kimi-k2", ContextWindow: 262144, Vision: true, Pricing: config.ModelPricing{InputPer1M: 0.6, OutputPer1M: 2.5}},
			[]string{"model set to kimi-k2 for this session\nit is kept under Recent (saved to "}, nil,
		},
		"only its name": {
			modelAnswer{row: qwen}, []string{"lots", "256k"},
			config.ModelSpec{Provider: "default", Model: "qwen3-coder", ContextWindow: 256000},
			[]string{"/cost does not count it", "images stay off"},
			[]string{"context window of qwen3-coder in tokens", "context window of qwen3-coder (a number such as 128000 or 128k)"},
		},
		"and nobody knows how much": {
			modelAnswer{row: qwen}, []string{""},
			config.ModelSpec{Provider: "default", Model: "qwen3-coder", ContextWindow: 128000}, nil,
			[]string{"context window of qwen3-coder in tokens"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{models: []modelAnswer{tc.answer}, lines: tc.lines})
			out := env.run(t, "/model")
			for _, want := range tc.says {
				if !strings.Contains(out, want) {
					t.Errorf("it does not say %q:\n%s", want, out)
				}
			}
			got, _ := env.saved(t).FindChoice(tc.want.Model)
			if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(env.main(t), tc.want) || env.saved(t).Main.Model != "gpt-4.1" {
				t.Errorf("saved %+v, in use %+v, want %+v", got, env.main(t), tc.want)
			}
			if !slices.Equal(env.dlg.labels, tc.asks) || len(env.dlg.questions) != 0 {
				t.Errorf("it asks %q and %q, want %q", env.dlg.labels, env.dlg.questions, tc.asks)
			}
		})
	}
}

// A provider without a list takes the name that is typed.
func TestSlashModelOfAProviderThatListsNothing(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, fakeModelsAPI(t, http.StatusNotFound, "nope"), &scriptDialogs{models: []modelAnswer{{typed: "my-local-model"}}, lines: []string{"32k"}})
	if out := env.run(t, "/model"); !strings.HasPrefix(out, "model set to my-local-model for this session") {
		t.Fatalf("/model = %q", out)
	}
	if note := env.dlg.tabs[0][0].Note; note != "type a name to use it all the same · default does not answer: GET /models answered HTTP 404" {
		t.Errorf("the list says %q", note)
	}
	if got, ok := env.saved(t).FindChoice("my-local-model"); !ok || got.ContextWindow != 32000 {
		t.Errorf("saved %+v", got)
	}
	env.dlg.models = []modelAnswer{{typed: "two words"}}
	if _, err := env.router.Dispatch(t.Context(), "/model"); err == nil {
		t.Error("a name with a space was accepted")
	}
}

// A model that was set up before its provider told of it learns the rest when it is chosen again.
func TestAChosenModelLearnsWhatTheConfigDoesNotSay(t *testing.T) {
	t.Parallel()
	api := fakeModelsAPI(t, http.StatusOK, `{"data": [{"id": "gpt-4.1", "context_length": 5000, "pricing": {"input": 2, "output": 8}, "input_modalities": ["text", "image"]},
		{"id": "gpt-5", "pricing": {"input": 7, "output": 7}, "input_modalities": ["image"]}]}`)
	env := newModelEnv(t, api, &scriptDialogs{models: []modelAnswer{{row: four}}})
	env.run(t, "/model")
	for where, m := range map[string]config.ModelsConfig{"file": env.saved(t), "session": env.models.ModelsSnapshot()} {
		if m.Main.ContextWindow != 1000000 || m.Main.Pricing.InputPer1M != 2 || !m.Main.Vision || !m.Choices[0].Vision || m.Choices[1].Vision || m.Choices[1].Pricing.InputPer1M != 1.25 {
			t.Errorf("%s: %+v", where, m)
		}
	}
}

// A model that its provider has paused is not offered, and one of the user's own says so.
func TestAPausedModelSaysSo(t *testing.T) {
	t.Parallel()
	api := fakeModelsAPI(t, http.StatusOK, `{"data": [{"id": "gpt-5", "active": false}, {"id": "gpt-4.1"}, {"id": "other", "active": false}]}`)
	env := newModelEnv(t, api, &scriptDialogs{})
	env.run(t, "/model")
	if _, there := rowIn(env.dlg.tabs[0], "default/other"); there {
		t.Error("a paused model is offered")
	}
	for id, want := range map[string]string{five: "switched off", four: ""} {
		if cells := env.dlg.shown(t, id).Cells; cells[len(cells)-1] != want {
			t.Errorf("%s is %q, want %q at the end", id, cells, want)
		}
	}
}

// The list of a provider is asked for once a day, and shown until the new one is there or when it
// does not come.
func TestTheListsOfTheProvidersAreKept(t *testing.T) {
	t.Parallel()
	var asked, down atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1); down.Load() > 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, providerModels)
	}))
	t.Cleanup(srv.Close)
	env := newModelEnv(t, srv.URL+"/v1", &scriptDialogs{})
	look := func(requests int32, note string) {
		t.Helper()
		env.run(t, "/model")
		if got := env.dlg.tabs[len(env.dlg.tabs)-1][0]; asked.Load() != requests || !strings.Contains(got.Note, note) {
			t.Errorf("%d requests, want %d, and the note %q, want %q", asked.Load(), requests, got.Note, note)
		}
		env.dlg.shown(t, "default/kimi-k2")
	}
	look(1, "3 models")
	look(1, "3 models")
	kept, err := filepath.Glob(filepath.Join(env.home, "model-lists", "*.json"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept in %v, %v", kept, err)
	}
	raw, err := os.ReadFile(kept[0])
	if err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	list["At"] = time.Now().Add(-50 * time.Hour)
	old, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept[0], old, 0o600); err != nil {
		t.Fatal(err)
	}
	down.Store(1)
	look(2, "2 days old · default does not answer: GET /models answered HTTP 502 · 3 models")
	down.Store(0)
	look(3, "3 models")
}

func TestSlashModelTypedName(t *testing.T) {
	t.Parallel()

	t.Run("a listed name switches for this session without asking", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{})
		if out := env.run(t, "/model GPT-5 low"); out != "model set to gpt-5 (low) for this session" {
			t.Fatalf("/model GPT-5 low = %q", out)
		}
		if len(env.dlg.titles)+len(env.dlg.questions) != 0 {
			t.Error("a listed name asked something")
		}
		if _, err := env.router.Dispatch(context.Background(), "/model gpt-5 extreme"); err == nil {
			t.Error("an unknown level was accepted")
		}
	})
	t.Run("a name that the provider lists is used at once", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"Kimi-K2", "default/kimi-k2", "default kimi-k2"} {
			env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{})
			if out := env.run(t, "/model "+name); !strings.HasPrefix(out, "model set to kimi-k2 for this session") || len(env.dlg.questions)+len(env.dlg.titles) != 0 {
				t.Errorf("/model %s = %q", name, out)
			}
			if got, ok := env.saved(t).FindChoice("kimi-k2"); !ok || got.ContextWindow != 262144 {
				t.Errorf("saved = %+v", got)
			}
			if out := env.run(t, "/model default/gpt-5"); out != "model set to gpt-5 (medium) for this session" {
				t.Errorf("/model default/gpt-5 = %q", out)
			}
		}
	})
	t.Run("one that kode cannot work with is refused", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, `{"data": [{"id": "talker", "supports_tools": false}]}`), &scriptDialogs{})
		if _, err := env.router.Dispatch(t.Context(), "/model talker"); err == nil || !strings.Contains(err.Error(), "kode cannot work with talker: no tools") {
			t.Errorf("/model talker: %v", err)
		}
	})
	t.Run("a name that nobody lists is searched", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{})
		if out := env.run(t, "/model local-coder"); out != "cancelled" || env.main(t).Model != "gpt-4.1" || len(env.dlg.tabs) != 1 {
			t.Errorf("/model local-coder = %q after %d lists", out, len(env.dlg.tabs))
		}
	})
	t.Run("with nobody to ask it switches and warns", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", nil)
		out := env.run(t, "/model local-coder")
		if !strings.HasPrefix(out, "model set to local-coder\nwarning: local-coder is not in your models") || !strings.Contains(out, "borrows the 1M context window of gpt-4.1") {
			t.Fatalf("/model local-coder = %q", out)
		}
	})
}

func TestSlashModelWithoutATerminalPrintsTheStatus(t *testing.T) {
	t.Parallel()

	for name, picker := range map[string]slash.SessionPicker{"no picker": nil, "headless": &fakePicker{canAnswer: false}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newModelEnv(t, "", nil)
			opts := slash.Options{Models: env.models, Picker: picker}
			res, err := slash.NewRouter(opts).Dispatch(context.Background(), "/model")
			if err != nil || !strings.HasPrefix(res.Output, "models:\n  main       gpt-4.1 · 1M context · provider default\n  strong     gpt-4.1 (same as main)\n  fast       gpt-4.1-mini · provider default") {
				t.Fatalf("/model = (%q, %v)", res.Output, err)
			}
		})
	}
}

// A default that is chosen while a turn runs holds in the session as well, and the model may ask
// for the state of kode at the same time.
func TestADefaultChosenDuringATurnHolds(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{models: []modelAnswer{{row: five, key: 'm'}}, picks: []pickAnswer{{idx: 0}}})
	var asks sync.WaitGroup
	asks.Go(func() {
		for range 20 {
			if _, err := env.router.DispatchBeside(t.Context(), "/doctor"); err != nil {
				t.Error(err)
			}
		}
	})
	res, err := env.router.DispatchBeside(t.Context(), "/model")
	asks.Wait()
	if err != nil || !strings.HasPrefix(res.Output, "main model set to gpt-5 (low)") {
		t.Fatalf("/model = %q, %v", res.Output, err)
	}
	env.run(t, "/model")
	if row := env.dlg.shown(t, five); row.Role != "main" {
		t.Errorf("the session has forgotten it: %+v", row)
	}
}

func TestConcurrentBackupTogglesPreserveBothModels(t *testing.T) {
	t.Parallel()
	const cfgText = userConfig + `    - model: gpt-5-mini
      context_window: 200000
`
	home := t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	openSession := func(ans modelAnswer) *modelEnv {
		cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
		if err != nil {
			t.Fatal(err)
		}
		models, err := llm.NewRouter(map[string]llm.Client{"default": &nopClient{}}, cfg.Models)
		if err != nil {
			t.Fatal(err)
		}
		dlg := &scriptDialogs{models: []modelAnswer{ans}}
		opts := slash.Options{Models: models, Config: cfg, Workspace: config.WorkspacePaths{HomeDir: home, UserHomeDir: home}, Picker: dlg}
		return &modelEnv{home: home, path: path, models: models, router: slash.NewRouter(opts), dlg: dlg}
	}
	// Both sessions load config.yaml before either toggles a backup.
	s1 := openSession(modelAnswer{row: five, key: 'b'})
	s2 := openSession(modelAnswer{row: "default/gpt-5-mini", key: 'b'})

	s1.run(t, "/model")
	s2.run(t, "/model")

	got := s2.saved(t).Main.Fallbacks
	if !slices.Equal(got, []string{"gpt-5", "gpt-5-mini"}) {
		t.Fatalf("saved fallbacks = %v, want [gpt-5 gpt-5-mini]", got)
	}
	if mem := s2.models.ModelsSnapshot().Main.Fallbacks; !slices.Equal(mem, []string{"gpt-5", "gpt-5-mini"}) {
		t.Fatalf("session 2 fallbacks = %v, want [gpt-5 gpt-5-mini]", mem)
	}
}
