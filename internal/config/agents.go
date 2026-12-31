package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// AgentsConfig is about the background sessions of `kode agents`. Only
// ~/.kode/config.yaml sets it: a repository must not decide how many sessions
// spend the user's money at once, or how much.
type AgentsConfig struct {
	// MaxRunning is how many sessions are in a turn at the same time. The others
	// wait in a queue.
	MaxRunning int `yaml:"max_running"`
	// Limits end a turn of a session that was started without limits of its own.
	Limits AgentLimits `yaml:"limits"`
	// InPlace are repositories, or directories of them, whose sessions work in the
	// checkout itself instead of a worktree of their own.
	InPlace []string `yaml:"in_place"`
	// IdleExit is how long the process of a session that waits for its next
	// message stays; 0 is for ever. The session itself stays either way.
	IdleExit Duration `yaml:"idle_exit"`
	// Bell rings the terminal of the agent view when a session needs the user or
	// is done.
	Bell bool `yaml:"bell"`
	// GroupBy is how the view groups the sessions, state or directory.
	GroupBy string `yaml:"group_by"`
	// OpenByDefault has kode without a prompt open the agent view.
	OpenByDefault bool `yaml:"open_by_default"`
}

// AgentLimits is how much a background session may use; 0 is no limit. Steps and
// Time are for one turn, the others for the whole session.
type AgentLimits struct {
	Steps        int      `yaml:"steps"`
	InputTokens  int      `yaml:"input_tokens"`
	OutputTokens int      `yaml:"output_tokens"`
	CostUSD      float64  `yaml:"cost_usd"`
	Time         Duration `yaml:"time"`
}

// Values of agents.group_by.
const (
	GroupByState     = "state"
	GroupByDirectory = "directory"
)

func defaultAgentsConfig() AgentsConfig {
	return AgentsConfig{MaxRunning: 4, IdleExit: Duration(time.Hour), Bell: true, GroupBy: GroupByState}
}

// UserAgents reads the agents section of the config.yaml in the kode home alone,
// for what is not about one project.
func UserAgents(home string) (AgentsConfig, error) {
	cfg, err := Load(WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	return cfg.Agents, err
}

// UserWeb is UserAgents for the web section.
func UserWeb(home string) (WebConfig, error) {
	cfg, err := Load(WithGlobalConfigPath(filepath.Join(home, "config.yaml")))
	return cfg.Web, err
}

func (a AgentsConfig) validate() []error {
	var errs []error
	if a.MaxRunning < 1 {
		errs = append(errs, errors.New("agents.max_running must be 1 or more"))
	}
	if a.IdleExit < 0 {
		errs = append(errs, errors.New("agents.idle_exit must be 0 or more"))
	}
	l := a.Limits
	if l.Steps < 0 || l.InputTokens < 0 || l.OutputTokens < 0 || l.Time < 0 || !(l.CostUSD >= 0) {
		errs = append(errs, errors.New("agents.limits must be 0 (no limit) or more"))
	}
	if a.GroupBy != GroupByState && a.GroupBy != GroupByDirectory {
		errs = append(errs, fmt.Errorf("agents.group_by %q: want state or directory", a.GroupBy))
	}
	return errs
}

// WorksInPlace reports whether the sessions of the repository at root work in
// the checkout itself.
func (a AgentsConfig) WorksInPlace(root, userHome string) bool {
	return slices.ContainsFunc(a.InPlace, func(dir string) bool {
		if rest, ok := strings.CutPrefix(dir, "~/"); ok {
			dir = filepath.Join(userHome, rest)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		return err == nil && resolved == root
	})
}

// SaveAgentsGroupBy sets agents.group_by like SaveTUI does ui.tui.
func SaveAgentsGroupBy(path string, byDirectory bool) (saved bool, err error) {
	value := GroupByState
	if byDirectory {
		value = GroupByDirectory
	}
	return saveChoice(path, "agents", "group_by", value)
}

// saveChoice sets one word in a section of the user's config.
func saveChoice(path, section, key, value string) (saved bool, err error) {
	return saveScalar(path, section, key, yamlStrTag, value)
}

// saveScalar is saveChoice for a value of any YAML tag.
func saveScalar(path, section, key, tag, value string) (saved bool, err error) {
	return editConfigRoot(path, "setting "+section+"."+key, func(root *yaml.Node, _ Config) error {
		node, err := mappingSection(root, section, path)
		if err != nil {
			return err
		}
		setScalar(node, key, tag, value)
		return nil
	}, nil)
}

// Set changes one limit, given as steps=50, input=200000,
// output=20000, cost=1.5 or time=30m; 0 takes it away.
func (l *AgentLimits) Set(arg string) error {
	key, value, _ := strings.Cut(arg, "=")
	want := func(ok bool, what string) error {
		if ok {
			return nil
		}
		return fmt.Errorf("%s=%s: want %s, or 0 for no limit", key, value, what)
	}
	n, notInt := strconv.Atoi(strings.ReplaceAll(value, ",", ""))
	switch key {
	case "steps":
		l.Steps = n
	case "input":
		l.InputTokens = n
	case "output":
		l.OutputTokens = n
	case "cost":
		usd, err := strconv.ParseFloat(strings.TrimPrefix(value, "$"), 64)
		l.CostUSD = usd
		return want(err == nil && usd >= 0 && usd < 1e9, "an amount in US dollars")
	case "time":
		d, err := time.ParseDuration(value)
		if value == "0" {
			d, err = 0, nil
		}
		l.Time = Duration(d)
		return want(err == nil && d >= 0, "a duration such as 30m")
	default:
		return fmt.Errorf("%q is no limit; there are steps, input, output, cost and time", key)
	}
	return want(notInt == nil && n >= 0, "a whole number")
}
