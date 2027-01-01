package slash_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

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

func (d *scriptDialogs) CanAnswer() bool { return true }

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

func TestSlashModelPickerListsConfiguredModelsThenAddRow(t *testing.T) {
	t.Parallel()

	env := newModelEnv(t, "", &scriptDialogs{})
	if out := env.run(t, "/model"); out != "cancelled" {
		t.Fatalf("/model = %q", out)
	}
	rows := env.dlg.items[0]
	if env.dlg.titles[0] != "Select a model" || len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	if r := rows[0]; r.Label != "gpt-4.1" || !r.Current || r.Note != "main · 1M context" || len(r.Keys) != 5 {
		t.Errorf("main row = %+v", r)
	}
	if r := rows[1]; r.Label != "gpt-5" || r.Current || r.Note != "400k context · $1.25/$10 per 1M · medium" {
		t.Errorf("choice row = %+v", r)
	}
	if r := rows[2]; r.Label != "+ Add model…" || r.Keys != nil || r.Current {
		t.Errorf("last row = %+v", r)
	}
	if k := rows[0].Keys; k[0] != (ui.PickKey{Key: 'm', Label: "set main"}) || k[1] != (ui.PickKey{Key: 's', Label: "set strong"}) || k[2] != (ui.PickKey{Key: 'f', Label: "set fast"}) || k[3] != (ui.PickKey{Key: 'b', Label: "backup"}) || k[4] != (ui.PickKey{Key: 'd', Label: "remove"}) {
		t.Errorf("row keys = %+v", k)
	}

	t.Run("right after kode init the main model is listed on its own", func(t *testing.T) {
		t.Parallel()
		models, err := llm.NewRouter(map[string]llm.Client{"default": &nopClient{}}, config.ModelsConfig{
			Main: config.ModelSpec{Provider: "default", Model: "glm-4.6", ContextWindow: 200000},
		})
		if err != nil {
			t.Fatal(err)
		}
		dlg := &scriptDialogs{}
		_, _ = slash.NewRouter(slash.Options{Models: models, Picker: dlg}).Dispatch(context.Background(), "/model")
		if rows := dlg.items[0]; len(rows) != 2 || rows[0].Label != "glm-4.6" || !rows[0].Current || rows[1].Label != "+ Add model…" {
			t.Fatalf("rows = %+v", rows)
		}
	})
}

func TestSlashEffortChangesOnlyTheLevel(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 0}, {idx: 0}, {idx: 2}, {idx: 0}}})
	if _, err := env.router.Dispatch(t.Context(), "/effort high"); err == nil || !strings.Contains(err.Error(), "gpt-4.1 has no reasoning levels") {
		t.Errorf("for a model without levels: %v", err)
	}
	env.run(t, "/model") // gpt-5 at low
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

func TestTheListTellsTheModelOfThisSessionFromTheDefault(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 2}, {idx: 0}}})
	env.run(t, "/model") // gpt-5 for this session
	env.run(t, "/model")
	if rows := env.dlg.items[3]; !strings.HasPrefix(rows[0].Note, "main in this session · ") || !strings.HasPrefix(rows[1].Note, "default · ") {
		t.Errorf("rows = %+v", rows[:2])
	}
}

func TestSlashModelPickThenLevelThenScope(t *testing.T) {
	t.Parallel()

	t.Run("this session only", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 2}, {idx: 0}}})
		if out := env.run(t, "/model"); out != "model set to gpt-5 (high)" {
			t.Fatalf("/model = %q", out)
		}
		if env.dlg.titles[1] != "Reasoning level for gpt-5" || !env.dlg.items[1][1].Current {
			t.Errorf("level step = %q %+v", env.dlg.titles[1], env.dlg.items[1])
		}
		if scope := env.dlg.items[2]; env.dlg.titles[2] != "Use gpt-5 (high)" || scope[0].Label != "Use for this session" || scope[1].Label != "Make default" {
			t.Errorf("scope step = %q %+v", env.dlg.titles[2], scope)
		}
		if m := env.main(t); m.Model != "gpt-5" || m.ContextWindow != 400000 || m.ReasoningEffort != "high" || m.Pricing.OutputPer1M != 10 {
			t.Errorf("main = %+v", m)
		}
		if saved := env.saved(t); saved.Main.Model != "gpt-4.1" {
			t.Errorf("session-only pick changed the file: %+v", saved.Main)
		}
	})
	t.Run("make default", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 0}, {idx: 1}}})
		out := env.run(t, "/model")
		if !strings.HasPrefix(out, "model set to gpt-5 (low) as the default (saved to ") {
			t.Fatalf("/model = %q", out)
		}
		saved := env.saved(t)
		if m := saved.Main; m.Model != "gpt-5" || m.ContextWindow != 400000 || m.ReasoningEffort != "low" || len(m.Efforts) != 3 || m.Pricing.InputPer1M != 1.25 {
			t.Errorf("saved main = %+v", m)
		}
		if _, ok := saved.FindChoice("gpt-4.1"); !ok {
			t.Errorf("previous main dropped from choices: %+v", saved.Choices)
		}
		if m := env.main(t); m.Model != "gpt-5" || m.ReasoningEffort != "low" {
			t.Errorf("session main = %+v", m)
		}
	})
	t.Run("make default keeps an unlisted previous main selectable", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 0}, {idx: 1}}})
		if _, err := config.RemoveModelChoice(env.path, config.ModelSpec{Model: "gpt-4.1"}); err != nil {
			t.Fatal(err)
		}
		env.models.SetChoices(env.saved(t).Choices)
		env.run(t, "/model")
		if _, ok := env.saved(t).FindChoice("gpt-4.1"); !ok {
			t.Error("previous main not added to choices in the file")
		}
		if _, ok := env.models.ModelsSnapshot().FindChoice("gpt-4.1"); !ok {
			t.Error("previous main not added to choices in the session")
		}
	})
	for _, tc := range []struct {
		name  string
		picks []pickAnswer
	}{
		{"esc at the model", nil},
		{"esc at the level", []pickAnswer{{idx: 1}}},
		{"esc at the scope", []pickAnswer{{idx: 1}, {idx: 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newModelEnv(t, "", &scriptDialogs{picks: tc.picks})
			before, _ := os.ReadFile(env.path)
			if out := env.run(t, "/model"); out != "cancelled" {
				t.Fatalf("/model = %q", out)
			}
			if m := env.main(t); m.Model != "gpt-4.1" {
				t.Errorf("cancel switched to %q", m.Model)
			}
			if after, _ := os.ReadFile(env.path); string(after) != string(before) {
				t.Error("cancel changed the file")
			}
		})
	}
}

// A model that a tier works with stays on the list, and so does what its provider is for.
func TestTheStrongModelIsNotRemovedUnnoticed(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 's'}, {idx: 0}, {idx: 1, key: 'd'}}})
	env.run(t, "/model") // the list stays open, with what came of a key in its title
	if want := "gpt-5 is the strong model; make another one strong before removing it"; !strings.HasSuffix(env.dlg.titles[3], want) || len(env.dlg.questions) != 0 {
		t.Errorf("after d the title is %q, want %q", env.dlg.titles[3], want)
	}
	if roles, _ := config.ProviderUsers(env.saved(t), "default"); !slices.Contains(roles, "strong") {
		t.Errorf("its provider is used by %q only", roles)
	}
}

func TestSlashModelKeysRemoveAndSetFast(t *testing.T) {
	t.Parallel()

	t.Run("d removes after a yes", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 'd'}}, confirms: []bool{true}})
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
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 'd'}}, confirms: []bool{false}})
		if out := env.run(t, "/model"); out != "cancelled" {
			t.Fatalf("/model d n = %q", out)
		}
		if _, ok := env.saved(t).FindChoice("gpt-5"); !ok {
			t.Error("gpt-5 removed after a no")
		}
	})
	t.Run("d refuses the model in use", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 0, key: 'd'}}})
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
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 'f'}}})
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
		if note := env.dlg.items[1][1].Note; !strings.HasPrefix(note, "fast · ") {
			t.Errorf("fast row note = %q", note)
		}
	})
}

func TestSlashModelSetsTheStrongModel(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 's'}, {idx: 2}}})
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
	if note := env.dlg.items[2][1].Note; !strings.HasPrefix(note, "strong · ") {
		t.Errorf("strong row note = %q", note)
	}
}

func TestSlashModelSetsABackup(t *testing.T) {
	t.Parallel()
	b, onMain, remove := pickAnswer{idx: 1, key: 'b'}, pickAnswer{idx: 0, key: 'b'}, pickAnswer{idx: 1, key: 'd'}
	for name, tc := range map[string]struct {
		picks  []pickAnswer
		backup []string
		says   string
	}{
		"on":                    {[]pickAnswer{b}, []string{"gpt-5"}, "backup model set to gpt-5 (saved to "},
		"on and off again":      {[]pickAnswer{b, b}, nil, "gpt-5 is no backup any more"},
		"the model in use":      {[]pickAnswer{onMain}, nil, "gpt-4.1 is the model in use"},
		"removed from the list": {[]pickAnswer{b, remove}, nil, "removed gpt-5 from your models"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newModelEnv(t, "", &scriptDialogs{picks: tc.picks, confirms: []bool{true}})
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
			last := env.dlg.items[len(env.dlg.items)-1]
			if note := last[1].Note; strings.HasPrefix(note, "backup · ") != (tc.backup != nil) {
				t.Errorf("row note = %q", note)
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
	do := func(picks ...pickAnswer) string {
		env.dlg.picks = picks
		return env.run(t, "/model")
	}
	add := func(row, listed int) { do(pickAnswer{idx: row}, pickAnswer{idx: 1}, pickAnswer{idx: listed}) } // + Add, from other
	add(2, 0)
	if out := do(pickAnswer{idx: 2, key: 'b'}); !strings.Contains(out, "backup model set to gpt-4.1") || !strings.Contains(out, "goes to other then") {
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

	do(pickAnswer{idx: 2, key: 'm'})
	check("in its place", "other", "gpt-4.1") // now the one of default is the backup
	do(pickAnswer{idx: 1, key: 'm'})
	check("back again", "default", "gpt-4.1")

	add(3, 1) // gpt-5, which the user has from default already
	if m := env.saved(t); len(m.Choices) != 4 || m.Choices[1].ContextWindow != 400000 || m.Choices[3].Provider != "other" || m.Choices[3].ContextWindow != 900000 {
		t.Errorf("saved %+v", m.Choices)
	}
	if out := do(pickAnswer{idx: 3, key: 'b'}); !strings.Contains(out, "gpt-5 of default comes first") {
		t.Errorf("a backup by an ambiguous name: %q", out)
	}
	env.dlg.confirms = []bool{true}
	do(pickAnswer{idx: 2, key: 'd'}) // gpt-4.1 of other
	check("removed", "default")
}

// While the backup does the work, the list still shows and keeps the models as the user
// has set them: the main one cannot become its own backup or be removed.
func TestSlashModelKeepsTheMainModelWhileItsBackupWorks(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{
		picks:    []pickAnswer{{idx: 1, key: 'b'}, {idx: 0, key: 'b'}, {idx: 0, key: 'd'}},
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
	rows := env.dlg.items[len(env.dlg.items)-1]
	if !strings.HasPrefix(rows[0].Note, "main · ") || rows[0].Current || !strings.HasPrefix(rows[1].Note, "backup · ") || !rows[1].Current {
		t.Errorf("rows = %+v", rows)
	}
	if doctor := env.run(t, "/doctor"); !strings.Contains(doctor, "gpt-5 takes over while the provider of gpt-4.1") {
		t.Errorf("/doctor says\n%s", doctor)
	}
}

func TestSlashModelSetsAllTiersWithoutLeavingTheList(t *testing.T) {
	t.Parallel()
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 's'}, {idx: 2}, {idx: 1, key: 'm'}, {idx: 0}, {idx: 1, key: 'f'}}})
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
	// The list comes back with the cursor where it was, and says what was done.
	last := len(env.dlg.items) - 1
	if title := env.dlg.titles[last]; title != "Select a model · fast model set to gpt-4.1" {
		t.Errorf("title = %q", title)
	}
	if r := env.dlg.items[last][1]; r.Label != "gpt-4.1" || !r.Start || !strings.HasPrefix(r.Note, "fast · ") {
		t.Errorf("row = %+v", r)
	}
	if r := env.dlg.items[last][0]; !strings.HasPrefix(r.Note, "main · strong · ") || !r.Current {
		t.Errorf("row = %+v", r)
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

func TestSlashModelAddFromTheProviderList(t *testing.T) {
	t.Parallel()

	t.Run("with context and prices", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{picks: []pickAnswer{{idx: 2}, {idx: 1}, {idx: 0}}})
		out := env.run(t, "/model")
		if !strings.HasPrefix(out, "added kimi-k2 (262.1k context · $0.60/$2.50 per 1M) (saved to ") || !strings.HasSuffix(out, "\nmodel set to kimi-k2") {
			t.Fatalf("/model add = %q", out)
		}
		if strings.Contains(out, "/cost") || strings.Contains(out, "vision") || len(env.dlg.labels) != 0 {
			t.Errorf("asked or warned about what the provider told: %q %q", out, env.dlg.labels)
		}
		list := env.dlg.items[1]
		if env.dlg.titles[1] != "Add a model from provider default" || len(list) != 3 || list[0].Label != "gpt-5" || list[0].Note != "added" || list[1].Note != "262.1k context · $0.60/$2.50 per 1M" {
			t.Errorf("provider list = %q %+v", env.dlg.titles[1], list)
		}
		got, ok := env.saved(t).FindChoice("kimi-k2")
		if !ok || got.ContextWindow != 262144 || got.Pricing.InputPer1M != 0.6 || got.Pricing.OutputPer1M != 2.5 || !got.Vision || got.Provider != "default" {
			t.Errorf("saved choice = %+v", got)
		}
		if m := env.main(t); m.Model != "kimi-k2" || m.ContextWindow != 262144 || !m.Vision {
			t.Errorf("session main = %+v", m)
		}
	})
	t.Run("without metadata asks the context window once", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{
			picks: []pickAnswer{{idx: 2}, {idx: 2}, {idx: 1}},
			lines: []string{"lots", "256k"},
		})
		out := env.run(t, "/model")
		for _, want := range []string{"added qwen3-coder (256k context)", "/cost does not count it", "images stay off", "model set to qwen3-coder as the default"} {
			if !strings.Contains(out, want) {
				t.Errorf("output lacks %q:\n%s", want, out)
			}
		}
		if len(env.dlg.labels) != 2 || env.dlg.labels[0] != "context window of qwen3-coder in tokens" || !strings.Contains(env.dlg.labels[1], "a number such as") {
			t.Errorf("labels = %q", env.dlg.labels)
		}
		saved := env.saved(t)
		if got, ok := saved.FindChoice("qwen3-coder"); !ok || got.ContextWindow != 256000 || got.Pricing != (config.ModelPricing{}) || got.Vision {
			t.Errorf("saved choice = %+v", got)
		}
		if saved.Main.Model != "qwen3-coder" {
			t.Errorf("saved main = %+v", saved.Main)
		}
	})
	t.Run("an empty answer takes the 128k default", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{picks: []pickAnswer{{idx: 2}, {idx: 2}, {idx: 0}}, lines: []string{""}})
		env.run(t, "/model")
		if got, _ := env.saved(t).FindChoice("qwen3-coder"); got.ContextWindow != 128000 {
			t.Errorf("context window = %d", got.ContextWindow)
		}
	})
	t.Run("a provider without a list falls back to typing the name", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusNotFound, "nope"), &scriptDialogs{
			picks: []pickAnswer{{idx: 2}, {idx: 0}},
			lines: []string{"my-local-model", "32k"},
		})
		out := env.run(t, "/model")
		if !strings.HasPrefix(out, "added my-local-model (32k context)") || !strings.HasSuffix(out, "model set to my-local-model") {
			t.Fatalf("/model manual add = %q", out)
		}
		if env.dlg.labels[0] != "model name (GET /models answered HTTP 404)" {
			t.Errorf("name label = %q", env.dlg.labels[0])
		}
		if got, ok := env.saved(t).FindChoice("my-local-model"); !ok || got.ContextWindow != 32000 {
			t.Errorf("saved choice = %+v", got)
		}
	})
	t.Run("a bad typed name is refused", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 2}}, lines: []string{"two words"}})
		if _, err := env.router.Dispatch(context.Background(), "/model"); err == nil {
			t.Fatal("a name with a space was accepted")
		}
	})
	t.Run("esc after adding keeps the model added but unchanged", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{picks: []pickAnswer{{idx: 2}, {idx: 1}}})
		if out := env.run(t, "/model"); !strings.HasSuffix(out, "\nmodel unchanged") {
			t.Fatalf("/model = %q", out)
		}
		if _, ok := env.saved(t).FindChoice("kimi-k2"); !ok {
			t.Error("kimi-k2 not saved")
		}
		if m := env.main(t); m.Model != "gpt-4.1" {
			t.Errorf("main = %q", m.Model)
		}
	})
}

func TestSlashModelTypedName(t *testing.T) {
	t.Parallel()

	t.Run("a listed name switches for this session without asking", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{})
		if out := env.run(t, "/model GPT-5 low"); out != "model set to gpt-5 (low)" {
			t.Fatalf("/model GPT-5 low = %q", out)
		}
		if len(env.dlg.titles)+len(env.dlg.questions) != 0 {
			t.Error("a listed name asked something")
		}
		if _, err := env.router.Dispatch(context.Background(), "/model gpt-5 extreme"); err == nil {
			t.Error("an unknown level was accepted")
		}
	})
	t.Run("an unlisted name asks to add it", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, fakeModelsAPI(t, http.StatusOK, providerModels), &scriptDialogs{confirms: []bool{true}, picks: []pickAnswer{{idx: 0}}})
		out := env.run(t, "/model Kimi-K2")
		if env.dlg.questions[0] != "add Kimi-K2 to your models?" {
			t.Errorf("question = %q", env.dlg.questions)
		}
		if !strings.HasPrefix(out, "added kimi-k2 (262.1k context") || !strings.HasSuffix(out, "model set to kimi-k2") {
			t.Fatalf("/model Kimi-K2 = %q", out)
		}
		if got, ok := env.saved(t).FindChoice("kimi-k2"); !ok || got.ContextWindow != 262144 {
			t.Errorf("saved = %+v", got)
		}
	})
	t.Run("no leaves the model alone", func(t *testing.T) {
		t.Parallel()
		env := newModelEnv(t, "", &scriptDialogs{confirms: []bool{false}})
		if out := env.run(t, "/model local-coder"); !strings.HasPrefix(out, "model unchanged: local-coder is not in your models") {
			t.Fatalf("/model local-coder = %q", out)
		}
		if m := env.main(t); m.Model != "gpt-4.1" {
			t.Errorf("main = %q", m.Model)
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
	env := newModelEnv(t, "", &scriptDialogs{picks: []pickAnswer{{idx: 1}, {idx: 0}, {idx: 1}}})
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
	if err != nil || !strings.HasPrefix(res.Output, "model set to gpt-5 (low) as the default") {
		t.Fatalf("/model = %q, %v", res.Output, err)
	}
	env.run(t, "/model")
	if rows := env.dlg.items[len(env.dlg.items)-1]; !strings.HasPrefix(rows[0].Note, "main · ") {
		t.Errorf("the session has forgotten it: %+v", rows[:2])
	}
}
