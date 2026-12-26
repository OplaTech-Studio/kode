package teamwork

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Integrity is how strictly the origin of the work is judged.
type Integrity string

const (
	IntegrityDevelopment Integrity = "development"
	IntegrityDemo        Integrity = "demo"
	IntegrityBenchmark   Integrity = "benchmark"
)

// Bounds and defaults of a specification.
const (
	maxSpecBytes    = 64 << 10
	defaultParallel = 3
	// The money is what limits a run. A project of three milestones took 15 million
	// tokens and three hours, so less of these would end one in the middle of the night.
	defaultUSD            = 5
	defaultTokens         = 50_000_000
	defaultMinutes        = 480
	maxParallel           = 5
	defaultRepairRounds   = 5 // one that still found less in each round ended at 2, waiting for the user
	maxRepairRounds       = 10
	defaultMessages       = 200
	smallestMinutes       = 20
	smallestRequirements  = 3
	maxRequirements       = 60
	commandsOnOneLineOnly = "must be one line; join several steps with &&"
)

// Requirement is one thing the result must fulfil.
type Requirement struct {
	ID   string `yaml:"id"`
	Text string `yaml:"text"`
	// Command verifies it by exiting with 0. Check says in words what a
	// reviewer has to look at. At least one of them is set.
	Command string `yaml:"command"`
	Check   string `yaml:"check"`
}

// Budget is what a whole run may use.
type Budget struct {
	USD float64 `yaml:"usd"`
	// Tokens is for what agents read and write together: the output is little
	// next to the input, unless something goes wrong.
	Tokens  int64 `yaml:"tokens"`
	Minutes int   `yaml:"minutes"`
}

// Spec is a specification: the frontmatter of the document, and its text.
type Spec struct {
	Goal            string        `yaml:"goal"`
	Workspace       string        `yaml:"workspace"`
	InScope         []string      `yaml:"in_scope"`
	OutOfScope      []string      `yaml:"out_of_scope"`
	Requirements    []Requirement `yaml:"requirements"`
	ForbiddenPaths  []string      `yaml:"forbidden_paths"`
	Integrity       Integrity     `yaml:"integrity"`
	MaxParallel     int           `yaml:"max_parallel"`
	MaxRepairRounds int           `yaml:"max_repair_rounds"`
	Budget          Budget        `yaml:"budget"`
	AllowNetwork    bool          `yaml:"allow_network"`
	// AllowDependencies also lets workers change the files that declare them.
	AllowDependencies bool     `yaml:"allow_dependencies"`
	StopConditions    []string `yaml:"stop_conditions"`

	// Text is the whole document, which is what agents are given.
	Text string `yaml:"-"`
}

// NeedsUser says what in a specification only the user may approve, "" when a run
// may begin without an answer: they asked for the work, and this is its usual frame.
func (s Spec) NeedsUser() string {
	switch {
	case s.Budget.USD > defaultUSD || s.Budget.Tokens > defaultTokens || s.Budget.Minutes > defaultMinutes:
		return fmt.Sprintf("may use more than $%d, %d tokens or %d minutes", defaultUSD, defaultTokens, defaultMinutes)
	case s.AllowNetwork:
		return "allows the network"
	}
	return ""
}

// SpecTemplate is the skeleton of a specification with the goal filled in.
// Every <...> must be replaced: ParseSpec refuses what is left of them.
func SpecTemplate(goal string) string {
	quoted, _ := json.Marshal(strings.Join(strings.Fields(goal), " ")) // a string always encodes, and YAML reads it
	return `---
goal: ` + string(quoted) + `
workspace: "<repository and branch, and what a reader must know about it>"
in_scope:
  - "<what will be built or changed>"
out_of_scope:
  - "<what must stay as it is>"
requirements:
  # Each one can be checked: by a command that exits with 0, or by a check in
  # words for a reviewer when no command can tell. Quote text that has a colon.
  - id: R1
    text: "<what is true when the work is done>"
    command: "<for example: go test ./internal/shop>"
  - id: R2
    text: "<what is true when the work is done>"
    check: "<what a reviewer has to look at, and what is right>"
# Files and directories no agent may read or write, relative to the repository
# root; * matches within a name, ** spans directories.
forbidden_paths: []
# development: normal work. demo: the core is written here, not copied, and
# nobody reads tests or solutions to learn the answer. benchmark: like demo,
# and never network access or new dependencies.
integrity: development
max_parallel: 3
max_repair_rounds: ` + strconv.Itoa(defaultRepairRounds) + `
budget: # of the whole run; it stops when one of them is used up
  usd: ` + strconv.Itoa(defaultUSD) + `
  tokens: ` + strconv.Itoa(defaultTokens) + ` # input and output together
  minutes: ` + strconv.Itoa(defaultMinutes) + `
# true when a command or a test opens a port or a server, on this machine too.
allow_network: false
# true also lets agents change go.mod, package.json and the like.
allow_dependencies: false
# When one of these holds after a milestone, the run pauses and asks the user.
stop_conditions: []
---

# Background

<What a reader who knows nothing about this conversation has to know: the
present state, decisions already made and why, examples, links to files.>

Nothing is committed, pushed or opened as a pull request. The result is left in
a worktree for the user to look at.
`
}

// ParseSpec reads a specification. The error is Problems and holds everything
// that is wrong with it.
func ParseSpec(text string) (Spec, error) {
	if len(text) > maxSpecBytes {
		return Spec{}, Problems{fmt.Sprintf("the specification is larger than %d KiB: keep to what the agents need", maxSpecBytes>>10)}
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	block, _, err := textutil.CutFrontmatter(text)
	if err != nil {
		return Spec{}, Problems{"the document must start with YAML between two --- lines: " + err.Error()}
	}
	spec := Spec{Integrity: IntegrityDevelopment, MaxParallel: defaultParallel, MaxRepairRounds: defaultRepairRounds}
	problems, ok := decodeSpec(block, &spec)
	for i, line := range strings.Split(text, "\n") {
		problems = append(problems, hidden(fmt.Sprintf("line %d", i+1), line)...)
	}
	if ok {
		spec.tidy()
		spec.Text = text
		problems = append(problems, spec.problems()...)
		for _, left := range placeholder.FindAllString(text, -1) {
			problems = append(problems, "text of the template is left, replace it: "+strings.Join(strings.Fields(left), " "))
		}
	}
	if len(problems) > 0 {
		return Spec{}, problems
	}
	return spec, nil
}

// placeholder matches what SpecTemplate leaves to fill in.
var placeholder = regexp.MustCompile(`<(?:repository and branch|what (?:will|must|is true|a reviewer)|for example:|What a reader)[^>]*>`)

// goTypeName is what yaml adds to an error about an unknown field.
var goTypeName = regexp.MustCompile(` in type \S+`)

// decodeSpec reads the YAML. ok is false when nothing could be read, so that
// more problems would only be consequences of the first.
func decodeSpec(block string, spec *Spec) (problems Problems, ok bool) {
	dec := yaml.NewDecoder(strings.NewReader(block))
	dec.KnownFields(true)
	err := dec.Decode(spec)
	var wrong *yaml.TypeError
	switch {
	case errors.Is(err, io.EOF):
		return Problems{"the frontmatter is empty"}, false
	case errors.As(err, &wrong):
		for _, e := range wrong.Errors {
			problems = append(problems, goTypeName.ReplaceAllString(e, ""))
		}
		return problems, true
	case err != nil:
		return Problems{"the frontmatter is not valid YAML (text with a colon needs quotes): " + strings.TrimPrefix(err.Error(), "yaml: ")}, false
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return Problems{"the frontmatter must be a single YAML document"}, false
	}
	return nil, true
}

func (s *Spec) tidy() {
	s.Goal = strings.TrimSpace(s.Goal)
	for i := range s.Requirements {
		r := &s.Requirements[i]
		r.ID, r.Text = strings.TrimSpace(r.ID), strings.TrimSpace(r.Text)
		r.Command, r.Check = strings.TrimSpace(r.Command), strings.TrimSpace(r.Check)
	}
	s.ForbiddenPaths = tidyPaths(s.ForbiddenPaths)
}

func (s *Spec) problems() Problems {
	var out Problems
	need := func(ok bool, problem string) {
		if !ok {
			out = append(out, problem)
		}
	}
	need(s.Goal != "", "goal is missing")
	need(strings.TrimSpace(s.Workspace) != "", "workspace is missing: name the repository, the branch and what a reader must know")
	need(len(s.InScope) > 0, "in_scope is empty: say what will be built or changed")
	need(len(s.Requirements) > 0, "requirements is empty: without them nothing can be verified")
	need(len(s.Requirements) <= maxRequirements, fmt.Sprintf("there are more than %d requirements: join those that are verified together", maxRequirements))
	out = append(out, s.requirementProblems()...)
	for _, p := range s.ForbiddenPaths {
		problem := pathProblem(p)
		need(problem == "", fmt.Sprintf("forbidden path %q %s", p, problem))
	}
	modes := []Integrity{IntegrityDevelopment, IntegrityDemo, IntegrityBenchmark}
	need(slices.Contains(modes, s.Integrity), fmt.Sprintf("integrity is %q: it must be development, demo or benchmark", s.Integrity))
	if s.Integrity == IntegrityBenchmark {
		need(!s.AllowNetwork, "integrity benchmark does not go with allow_network: true")
		need(!s.AllowDependencies, "integrity benchmark does not go with allow_dependencies: true")
	}
	need(s.MaxParallel >= 1 && s.MaxParallel <= maxParallel, fmt.Sprintf("max_parallel must be 1 to %d", maxParallel))
	need(s.MaxRepairRounds >= 0 && s.MaxRepairRounds <= maxRepairRounds, fmt.Sprintf("max_repair_rounds must be 0 to %d", maxRepairRounds))
	return append(append(out, s.limits().problems("budget.")...), s.hiddenCharacters()...)
}

// hiddenCharacters finds what the user does not see when reading the
// specification: control characters, and those that turn the order of the text
// around. In a command, which is run as it is, nothing may be invisible.
func (s *Spec) hiddenCharacters() Problems {
	out := hidden("goal", s.Goal)
	out = append(out, hidden("workspace", s.Workspace)...)
	for name, items := range map[string][]string{"in_scope": s.InScope, "out_of_scope": s.OutOfScope, "forbidden_paths": s.ForbiddenPaths, "stop_conditions": s.StopConditions} {
		out = append(out, hidden(name, items...)...)
	}
	for _, r := range s.Requirements {
		out = append(out, hidden("the text of requirement "+r.ID, r.Text)...)
		out = append(out, hidden("the check of requirement "+r.ID, r.Check)...)
		out = append(out, hiddenInCommand("the command of requirement "+r.ID, r.Command)...)
	}
	return out
}

func hidden(where string, texts ...string) Problems {
	return findRune(where, texts, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Bidi_Control, r)
	})
}

func hiddenInCommand(where string, commands ...string) Problems {
	return findRune(where, commands, func(r rune) bool { return !unicode.IsPrint(r) && r != '\n' && r != '\t' })
}

func findRune(where string, texts []string, bad func(rune) bool) Problems {
	for _, text := range texts {
		if i := strings.IndexFunc(text, bad); i >= 0 {
			r, _ := utf8.DecodeRuneInString(text[i:])
			return Problems{fmt.Sprintf("%s holds the character %U, which nobody can see: take it out", where, r)}
		}
	}
	return nil
}

func (s *Spec) requirementProblems() Problems {
	out := idProblems("requirement", requirementID, len(s.Requirements), func(i int) string { return s.Requirements[i].ID })
	for i, r := range s.Requirements {
		name := r.ID
		if name == "" {
			name = fmt.Sprintf("number %d", i+1)
		}
		if r.Text == "" {
			out = append(out, fmt.Sprintf("requirement %s has no text", name))
		}
		if r.Command == "" && r.Check == "" {
			out = append(out, fmt.Sprintf("requirement %s cannot be verified: give it a command that exits with 0, or a check in words", name))
		}
		if strings.Contains(r.Command, "\n") {
			out = append(out, fmt.Sprintf("the command of requirement %s %s", name, commandsOnOneLineOnly))
		}
	}
	return out
}

// TooSmall says why the goal is not worth a run with a plan, three reviews of
// each milestone and a final audit, and what to use instead. Both are empty
// when it is.
func (s Spec) TooSmall() (reason, instead string) {
	switch n := len(s.Requirements); {
	case n < smallestRequirements && len(s.InScope) > 1:
		return fmt.Sprintf("it has only %d requirements, which fit into one milestone", n),
			"/swarm if its parts can be done side by side, or else an ordinary session"
	case n < smallestRequirements:
		return "it is one piece of work with little to verify", "an ordinary session, or a sub-agent"
	case s.Budget.Minutes < smallestMinutes:
		return fmt.Sprintf("%d minutes do not pay for the planning and the reviews", s.Budget.Minutes), "an ordinary session"
	}
	return "", ""
}

// requirement finds a requirement by its id.
func (s *Spec) requirement(id string) (Requirement, bool) {
	i := slices.IndexFunc(s.Requirements, func(r Requirement) bool { return r.ID == id })
	if i < 0 {
		return Requirement{}, false
	}
	return s.Requirements[i], true
}

// commands are the verification commands of the requirements with these ids.
func (s *Spec) commands(ids []string) []string {
	var out []string
	for _, id := range ids {
		if r, ok := s.requirement(id); ok && r.Command != "" {
			out = appendNew(out, r.Command)
		}
	}
	return out
}

// check is command as the run may use it.
func (s *Spec) check(command string) Check {
	approved := slices.ContainsFunc(s.Requirements, func(r Requirement) bool { return r.Command == command })
	return Check{Command: command, Network: s.AllowNetwork, Forbidden: s.ForbiddenPaths, Approved: approved}
}

func appendNew(to []string, items ...string) []string {
	for _, item := range items {
		if !slices.Contains(to, item) {
			to = append(to, item)
		}
	}
	return to
}
