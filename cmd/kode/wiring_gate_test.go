package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Gate wiring: a check only counts while make and CI still run it, and still
// run it against the configuration the ratchet compares.
//
// make has too many ways to skip or mute a recipe to match them one by one
// (SHELL, .IGNORE, MAKEFLAGS, a comment inside a continued line), so the two
// files are pinned as a whole. What must survive an update of the pin is
// checked on top of it.

const ciWorkflowPath = ".github/workflows/ci.yml"

// pinnedWiringSums is the SHA-256 of the files that decide which checks run and
// whether a failure is one. Change a sum only after reading the whole diff of
// its file: every target still runs, a failure still fails make, and no check
// step is conditional or allowed to fail.
var pinnedWiringSums = map[string]string{
	"Makefile":     "e572c32384b04270f2789892ecb2bc1e92a0b33dc7e1d47b68ed350702644890",
	ciWorkflowPath: "30ed61d93890f728b2eda94a70f8d2da4d38dd1d21c26ccdd846f85f309a500a",
}

// checkPrerequisites is everything `make check` runs.
var checkPrerequisites = []string{"fmt", "lint", "packages", "deadcode", "binary-budget", "ratchet", "test", "vuln"}

// checkGatesPrerequisites is everything `make check-gates` runs in CI beside
// the parallel test-integration job.
var checkGatesPrerequisites = []string{"fmt", "lint", "packages", "deadcode", "binary-budget", "ratchet", "vuln"}

// ciBase is what CI compares a change with: the tip a push replaced, so that
// every commit of the push is compared, and the base branch tip of a pull
// request.
const ciBase = "${{ github.event_name == 'push' && github.event.before || 'HEAD^1' }}"

// gatingJobNames are the CI jobs that must run on every OS in the matrix.
var gatingJobNames = []string{"gates", "test"}

// gatingRuns maps each gating CI job to the steps that fail a change. -f keeps
// a GNUmakefile from taking over.
var gatingRuns = map[string][]string{
	"gates": {"make -f Makefile check-gates BASE=" + ciBase, "git diff --exit-code"},
	"test":  {"make -f Makefile test-integration"},
}

var (
	checkRule      = regexp.MustCompile(`(?m)^check\s*:(.*)$`)
	checkGatesRule = regexp.MustCompile(`(?m)^check-gates\s*:(.*)$`)
)

// checkCheckTarget requires one check rule and one check-gates rule with
// exactly their prerequisites.
func checkCheckTarget(makefile string) []string {
	var out []string
	for _, spec := range []struct {
		name  string
		rule  *regexp.Regexp
		wants []string
	}{
		{"check", checkRule, checkPrerequisites},
		{"check-gates", checkGatesRule, checkGatesPrerequisites},
	} {
		rules := spec.rule.FindAllStringSubmatch(makefile, -1)
		if len(rules) != 1 || !slices.Equal(strings.Fields(rules[0][1]), spec.wants) {
			out = append(out, fmt.Sprintf("Makefile: want the single rule \"%s: %s\", got %q", spec.name, strings.Join(spec.wants, " "), rules))
		}
	}
	return out
}

// ciTriggers is when CI runs: every pull request, and every push to main.
var ciTriggers = map[string]any{"push": map[string]any{"branches": []any{"main"}}, "pull_request": nil}

// ciRunners are the systems each gating job runs on, each through the matrix.
var ciRunners = map[string]any{"os": []any{"macos-latest", "ubuntu-latest"}}

type ciWorkflow struct {
	On       map[string]any            `yaml:"on"`
	Env      any                       `yaml:"env"`
	Defaults any                       `yaml:"defaults"`
	Jobs     map[string]map[string]any `yaml:"jobs"`
}

// checkCIRuns requires the workflow to run on every change and on both
// systems, and nothing outside a step to change what its commands do.
func checkCIRuns(workflow ciWorkflow) []string {
	var out []string
	if !reflect.DeepEqual(workflow.On, ciTriggers) {
		out = append(out, ciWorkflowPath+": run on every pull_request and on a push to main, unfiltered")
	}
	// MAKEFLAGS=-i or a shell that runs nothing would pass every step.
	if workflow.Env != nil || workflow.Defaults != nil {
		out = append(out, ciWorkflowPath+": the workflow must not set env or defaults")
	}
	for _, name := range gatingJobNames {
		job := workflow.Jobs[name]
		strategy, _ := job["strategy"].(map[string]any)
		if !reflect.DeepEqual(strategy["matrix"], ciRunners) || job["runs-on"] != "${{ matrix.os }}" {
			out = append(out, ciWorkflowPath+": the "+name+" job runs on each of macos-latest and ubuntu-latest, through the matrix")
		}
		for _, key := range []string{"if", "continue-on-error", "env", "defaults"} {
			if _, set := job[key]; set {
				out = append(out, ciWorkflowPath+": the "+name+" job must not set "+key)
			}
		}
	}
	return out
}

// checkJobSteps checks one CI job's steps for GITHUB_ENV, explicit make -f,
// and unconditional gating runs.
func checkJobSteps(jobName string, job map[string]any, required []string) []string {
	var out []string
	steps, _ := job["steps"].([]any)
	found := map[string]bool{}
	for _, s := range steps {
		step, _ := s.(map[string]any)
		run, _ := step["run"].(string)
		if strings.Contains(run, "GITHUB_ENV") {
			out = append(out, ciWorkflowPath+": no step may set the environment of the later ones (GITHUB_ENV)")
		}
		for line := range strings.SplitSeq(run, "\n") {
			if f := strings.Fields(line); len(f) > 1 && f[0] == "make" && !strings.HasPrefix(line, "make -f Makefile ") {
				out = append(out, ciWorkflowPath+": name the file, make -f Makefile: "+line)
			}
		}
		if !slices.Contains(required, run) {
			continue
		}
		found[run] = true
		for key := range step {
			if key != "name" && key != "run" {
				out = append(out, fmt.Sprintf("%s: the step running %q may hold only name and run, not %s", ciWorkflowPath, run, key))
			}
		}
	}
	for _, run := range required {
		if !found[run] {
			out = append(out, fmt.Sprintf("%s: no step of the %s job runs exactly %q", ciWorkflowPath, jobName, run))
		}
	}
	return out
}

// checkGatingSteps requires the CI jobs and their gating steps to be
// unconditional and unable to pass when they fail.
func checkGatingSteps(ci string) []string {
	var workflow ciWorkflow
	if err := yaml.Unmarshal([]byte(ci), &workflow); err != nil {
		return []string{ciWorkflowPath + ": " + err.Error()}
	}
	out := checkCIRuns(workflow)
	seen := map[string]bool{}
	for _, name := range gatingJobNames {
		seen[name] = true
		out = append(out, checkJobSteps(name, workflow.Jobs[name], gatingRuns[name])...)
	}
	for name, job := range workflow.Jobs {
		if !seen[name] {
			out = append(out, checkJobSteps(name, job, nil)...)
		}
	}
	return out
}

// checkGateWiring reports how the Makefile and the CI workflow stopped running
// the gates, or may have.
func checkGateWiring(makefile, ci string, sums map[string]string) []string {
	var out []string
	for _, f := range []struct{ name, content string }{{"Makefile", makefile}, {ciWorkflowPath, ci}} {
		if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(f.content))); sum != sums[f.name] {
			out = append(out, fmt.Sprintf("%s changed (sha256 %s): read the whole diff, then update pinnedWiringSums only if every target still runs, "+
				"a failure still fails make, and no check step is conditional or may fail", f.name, sum))
		}
	}
	return slices.Concat(out, checkCheckTarget(makefile), lintCallsWithoutConfig(makefile), checkGatingSteps(ci))
}

func TestGateWiringOnRepository(t *testing.T) {
	t.Parallel()

	for _, problem := range checkGateWiring(readRepoFile(t, "Makefile"), readRepoFile(t, ciWorkflowPath), pinnedWiringSums) {
		t.Error(problem)
	}
}

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootDir(t), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// lintCallsWithoutConfig lists the golangci-lint recipe lines that leave the
// config to be looked up: a .golangci.json, .toml or .yaml is found before the
// .yml and silently replaces it. It also reports a Makefile that runs none.
func lintCallsWithoutConfig(makefile string) []string {
	var out []string
	calls := 0
	for line := range strings.SplitSeq(makefile, "\n") {
		if !strings.HasPrefix(line, "\t") || !strings.Contains(line, "golangci-lint") {
			continue
		}
		calls++
		if !strings.Contains(line, " --config "+golangciConfigPath+" ") && !strings.HasSuffix(line, " --config "+golangciConfigPath) {
			out = append(out, "Makefile: golangci-lint must be told --config "+golangciConfigPath+": "+strings.TrimSpace(line))
		}
	}
	if calls == 0 {
		out = append(out, "Makefile: no recipe runs golangci-lint")
	}
	return out
}

// wiringSums are the sums that would pin exactly these contents.
func wiringSums(makefile, ci string) map[string]string {
	return map[string]string{
		"Makefile":     fmt.Sprintf("%x", sha256.Sum256([]byte(makefile))),
		ciWorkflowPath: fmt.Sprintf("%x", sha256.Sum256([]byte(ci))),
	}
}

func TestGateWiringRejectsEdits(t *testing.T) {
	t.Parallel()

	makefile, ci := readRepoFile(t, "Makefile"), readRepoFile(t, ciWorkflowPath)
	pinned := wiringSums(makefile, ci)
	if got := checkGateWiring(makefile, ci, pinned); len(got) != 0 {
		t.Fatalf("the files as they are: %q", got)
	}

	const (
		inMakefile = "Makefile"
		inCI       = "ci.yml"
		// structural edits are caught even after the pin is updated to them.
		structural = true
		pinOnly    = false
		checkStep  = "        run: make -f Makefile check-gates BASE=" + ciBase + "\n"
		diffStep   = "        run: git diff --exit-code\n"
		testStep   = "        run: make -f Makefile test-integration\n"
	)
	for _, tc := range []struct {
		name, file, old, new string
		structural           bool
	}{
		{"lint dropped from check", inMakefile, "check: fmt lint ", "check: fmt ", structural},
		{"lint dropped from check-gates", inMakefile, "check-gates: fmt lint ", "check-gates: fmt ", structural},
		{"second check rule", inMakefile, "\ncheck: fmt", "\ncheck: fmt\ncheck: fmt", structural},
		{"failure ignored", inMakefile, "exit $$fail\n", "exit 0\n", pinOnly},
		{"recipe line that may fail", inMakefile, "\tgo tool govulncheck ./...\n", "\t-go tool govulncheck ./...\n", pinOnly},
		{"shell replaced", inMakefile, "\nrun:\n", "\nSHELL = /usr/bin/true\nrun:\n", pinOnly},
		{"errors ignored", inMakefile, "\nrun:\n", "\n.IGNORE:\nrun:\n", pinOnly},
		{"base overridden", inMakefile, "BASE ?= origin/main", "override BASE = HEAD", pinOnly},
		{"linter config left to be found", inMakefile, "fmt --config .golangci.yml", "fmt", structural},
		{"check may fail in CI", inCI, checkStep, "        continue-on-error: true\n" + checkStep, structural},
		{"diff step made conditional", inCI, diffStep, "        if: github.event_name == 'push'\n" + diffStep, structural},
		{"test step removed", inCI, testStep, "        run: echo skipped\n", structural},
		{"job may fail", inCI, "    runs-on:", "    continue-on-error: true\n    runs-on:", structural},
		{"job made conditional", inCI, "    runs-on:", "    if: github.event_name == 'push'\n    runs-on:", structural},
		{"test job may fail", inCI, "  test:\n    name: test (${{ matrix.os }})\n", "  test:\n    name: test (${{ matrix.os }})\n    continue-on-error: true\n", structural},
		{"check step removed", inCI, checkStep, "        run: echo skipped\n", structural},
		{"a push compared with its last commit", inCI, checkStep, "        run: make -f Makefile check-gates BASE=HEAD^1\n", structural},
		{"make found by name", inCI, "make -f Makefile touched-coverage", "make touched-coverage", structural},
		{"pull requests not checked", inCI, "  pull_request:\n", "", structural},
		{"pull requests filtered", inCI, "  pull_request:\n", "  pull_request:\n    paths: [docs/**]\n", structural},
		{"main not checked after a push", inCI, "branches: [main]", "branches: [release]", structural},
		{"one runner left", inCI, "os: [macos-latest, ubuntu-latest]", "os: [ubuntu-latest]", structural},
		{"a runner excluded", inCI, "      matrix:\n", "      matrix:\n        exclude: [{os: macos-latest}]\n", structural},
		{"matrix left unused", inCI, "runs-on: ${{ matrix.os }}", "runs-on: ubuntu-latest", structural},
		{"make told to ignore errors", inCI, "\njobs:\n", "\nenv:\n  MAKEFLAGS: -i\njobs:\n", structural},
		{"a shell for every step", inCI, "\njobs:\n", "\ndefaults:\n  run:\n    shell: true {0}\njobs:\n", structural},
		{"job environment", inCI, "    runs-on:", "    env:\n      MAKEFLAGS: -i\n    runs-on:", structural},
		{"job shell", inCI, "    runs-on:", "    defaults:\n      run:\n        shell: true {0}\n    runs-on:", structural},
		{"environment set by a step", inCI, ">> \"$GITHUB_PATH\"", ">> \"$GITHUB_PATH\"\n          echo MAKEFLAGS=-i >> \"$GITHUB_ENV\"", structural},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, c := makefile, ci
			edited := &m
			if tc.file == inCI {
				edited = &c
			}
			if !strings.Contains(*edited, tc.old) {
				t.Fatalf("%s has no %q", tc.file, tc.old)
			}
			*edited = strings.Replace(*edited, tc.old, tc.new, 1)
			if len(checkGateWiring(m, c, pinned)) == 0 {
				t.Error("passed against the pin")
			}
			if tc.structural && len(checkGateWiring(m, c, wiringSums(m, c))) == 0 {
				t.Error("passed once the pin was updated to it")
			}
		})
	}
}
