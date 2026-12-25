package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestAgentsSectionComesFromTheUserOnly(t *testing.T) {
	t.Parallel()
	cfg, err := loadWith(t, "agents:\n  max_running: 2\n  limits:\n    steps: 9\n    cost_usd: 1.5\n    time: 30m\n  bell: false\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Agents; a.MaxRunning != 2 || a.Limits.Steps != 9 || a.Limits.CostUSD != 1.5 || a.Limits.Time.Std() != 30*time.Minute ||
		a.Bell || a.GroupBy != config.GroupByState || a.IdleExit.Std() != time.Hour {
		t.Errorf("agents = %+v", a)
	}
	if cfg, err = loadWith(t, "", ""); err != nil || cfg.Agents.MaxRunning != 4 || cfg.Agents.Limits != (config.AgentLimits{}) || cfg.Agents.OpenByDefault {
		t.Errorf("without a section: %+v, %v", cfg.Agents, err)
	}
	if _, err := loadWith(t, "", "agents:\n  max_running: 50\n"); err == nil || !strings.Contains(err.Error(), "project config") {
		t.Errorf("a project's agents section: %v", err)
	}
	for yaml, want := range map[string]string{
		"max_running: 0": "max_running", "limits: {steps: -1}": "agents.limits", "limits: {cost_usd: .nan}": "agents.limits",
		"group_by: color": "group_by", "idle_exit: -1s": "idle_exit", "no_such: 1": "no_such",
	} {
		if _, err := loadWith(t, "agents: {"+yaml+"}\n", ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", yaml, err)
		}
	}
}

func TestLimitsAreSetOneByOne(t *testing.T) {
	t.Parallel()
	var l config.AgentLimits
	for _, arg := range []string{"steps=50", "input=200,000", "output=9000", "cost=$1.5", "time=30m"} {
		if err := l.Set(arg); err != nil {
			t.Errorf("%s: %v", arg, err)
		}
	}
	if want := (config.AgentLimits{50, 200000, 9000, 1.5, config.Duration(30 * time.Minute)}); l != want {
		t.Errorf("limits %+v, want %+v", l, want)
	}
	for _, arg := range []string{"steps=0", "input=0", "output=0", "cost=0", "time=0"} {
		if err := l.Set(arg); err != nil {
			t.Errorf("%s: %v", arg, err)
		}
	}
	if l != (config.AgentLimits{}) {
		t.Errorf("limits %+v are left", l)
	}
	for _, arg := range []string{"", "steps", "steps=-1", "steps=many", "cost=-1", "cost=NaN", "cost=Inf", "time=5", "time=-1m", "tokens=5"} {
		if err := l.Set(arg); err == nil {
			t.Errorf("%q was accepted", arg)
		}
	}
}

func TestRepositoriesWhoseSessionsWorkInPlace(t *testing.T) {
	t.Parallel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(home, "notes")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{"~/notes": true, repo: true, repo + "/": true, "~/other": false, home: false, "": false} {
		if got := (config.AgentsConfig{InPlace: []string{dir}}).WorksInPlace(repo, home); got != want {
			t.Errorf("in_place %q: %v, want %v", dir, got, want)
		}
	}
}

func TestSaveAgentsGroupBy(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if saved, err := config.SaveAgentsGroupBy(path, true); saved || err != nil {
		t.Errorf("without a file: %v, %v", saved, err)
	}
	if err := os.WriteFile(path, []byte("# mine\nagents:\n  max_running: 3 # few\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if saved, err := config.SaveAgentsGroupBy(path, true); !saved || err != nil {
		t.Fatalf("%v, %v", saved, err)
	}
	raw, err := os.ReadFile(path)
	if want := "# mine\nagents:\n  max_running: 3 # few\n  group_by: directory\n"; err != nil || string(raw) != want {
		t.Errorf("%v: %s", err, raw)
	}
}

func TestTheViewOfTheTeamBoardIsKept(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("team: {max_members: 3}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for on, want := range map[bool]string{true: config.BoardKanban, false: config.BoardList} {
		if saved, err := config.SaveTeamBoard(path, on); !saved || err != nil {
			t.Fatalf("%v, %v", saved, err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(path))
		if err != nil || cfg.Team.Board != want || cfg.Team.MaxMembers != 3 {
			t.Errorf("team = %+v, %v, want the board as %s", cfg.Team, err, want)
		}
	}
	if _, err := loadWith(t, "team: {board: wall}\n", ""); err == nil || !strings.Contains(err.Error(), "team.board") {
		t.Errorf("a view that is none: %v", err)
	}
}

func TestWorkspaceTrustIsPerProject(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	one, other := config.WorkspacePaths{ProjectStateDir: filepath.Join(home, "one")}, config.WorkspacePaths{ProjectStateDir: filepath.Join(home, "other")}
	if ok, err := config.IsWorkspaceTrusted(one); ok || err != nil {
		t.Errorf("before: %v, %v", ok, err)
	}
	if err := config.SaveWorkspaceTrust(one); err != nil {
		t.Fatal(err)
	}
	if ok, err := config.IsWorkspaceTrusted(one); !ok || err != nil {
		t.Errorf("after: %v, %v", ok, err)
	}
	if ok, _ := config.IsWorkspaceTrusted(other); ok {
		t.Error("another project is trusted too")
	}
}
