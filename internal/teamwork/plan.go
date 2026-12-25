package teamwork

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Bounds of a plan. A model that needs more is splitting too finely.
const (
	maxMilestones = 20
	maxTasks      = 12
)

// milestonePlan is one step towards the goal that can be verified by itself.
type milestonePlan struct {
	ID           string   `json:"id" jsonschema:"short, letters and digits, for example M1"`
	Goal         string   `json:"goal" jsonschema:"what is true when the milestone is done"`
	DependsOn    []string `json:"depends_on" jsonschema:"ids of milestones that must be finished first"`
	Requirements []string `json:"requirements" jsonschema:"ids of the requirements this milestone works on"`
	Commands     []string `json:"commands" jsonschema:"shell commands that exit with 0 when the milestone is done"`
}

type planAnswer struct {
	Milestones []milestonePlan `json:"milestones"`
	Decisions  []string        `json:"decisions" jsonschema:"important choices made in the plan, with the reason; may be empty"`
}

// taskPlan is work for one worker.
type taskPlan struct {
	ID           string   `json:"id" jsonschema:"short, letters and digits, for example T1"`
	Title        string   `json:"title"`
	Instructions string   `json:"instructions" jsonschema:"everything the worker has to know: what to change, where, and how to tell it works"`
	Owned        []string `json:"owned_paths" jsonschema:"files, directories or simple globs the worker may write, relative to the repository root"`
	DependsOn    []string `json:"depends_on" jsonschema:"ids of tasks that must be finished first"`
	Question     string   `json:"explore" jsonschema:"what an explorer has to find out before the work starts, or empty"`
}

type tasksAnswer struct {
	Tasks     []taskPlan `json:"tasks"`
	Decisions []string   `json:"decisions" jsonschema:"important choices, with the reason; may be empty"`
}

// idRule is what an id may be made of.
type idRule struct {
	pattern *regexp.Regexp
	words   string
}

// The ids of milestones and tasks become names of files, agents and worktrees,
// where signs and letter case may be lost. Those of requirements do not.
var (
	planID        = idRule{regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`), "letters and digits"}
	requirementID = idRule{regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`), "letters, digits, - or _"}
)

func idProblems(kind string, rule idRule, n int, id func(int) string) Problems {
	var out Problems
	seen := map[string]bool{}
	for i := range n {
		switch key := strings.ToLower(id(i)); {
		case !rule.pattern.MatchString(id(i)):
			out = append(out, fmt.Sprintf("%s number %d has the id %q: use 1 to 32 %s", kind, i+1, id(i), rule.words))
		case seen[key]:
			out = append(out, fmt.Sprintf("the %s id %s is used twice", kind, id(i)))
		default:
			seen[key] = true
		}
	}
	return out
}

// graph is what depends on what, in the order the model wrote it.
type graph struct {
	ids  []string
	deps map[string][]string
}

func (g *graph) add(id string, deps []string) {
	if g.deps == nil {
		g.deps = map[string][]string{}
	}
	g.ids = append(g.ids, id)
	g.deps[id] = deps
}

// order puts every node behind what it depends on and otherwise keeps the
// order of g. Nodes that cannot be placed are part of a cycle or behind one.
func (g *graph) order() (sorted, cycle []string) {
	placed := map[string]bool{}
	for left := slices.Clone(g.ids); len(left) > 0; {
		next := slices.IndexFunc(left, func(id string) bool {
			return !slices.ContainsFunc(g.deps[id], func(dep string) bool { return !placed[dep] })
		})
		if next < 0 {
			return sorted, left
		}
		placed[left[next]] = true
		sorted = append(sorted, left[next])
		left = slices.Delete(left, next, next+1)
	}
	return sorted, nil
}

// after reports whether id waits for other, directly or through others.
func (g *graph) after(id, other string) bool {
	return slices.ContainsFunc(g.deps[id], func(dep string) bool { return dep == other || g.after(dep, other) })
}

// problems checks the dependencies. known are nodes outside of the graph that
// may be named and are done.
func (g *graph) problems(kind string, known []string) Problems {
	var out Problems
	inside := graph{}
	for _, id := range g.ids {
		var deps []string
		for _, dep := range g.deps[id] {
			switch {
			case slices.Contains(known, dep):
			case !slices.Contains(g.ids, dep):
				out = append(out, fmt.Sprintf("%s %s depends on %q, which does not exist", kind, id, dep))
			default:
				deps = append(deps, dep)
			}
		}
		inside.add(id, deps)
	}
	if _, cycle := inside.order(); len(cycle) > 0 {
		out = append(out, fmt.Sprintf("these %ss wait for each other and could never start: %s", kind, strings.Join(cycle, ", ")))
	}
	return out
}

// renumber gives a new id to each milestone that has one of an earlier plan, for
// a planner numbers from M1 again. Within a plan a dependency on such an id means
// the milestone of that plan.
func (p *planAnswer) renumber(used []string) {
	taken := map[string]bool{}
	for _, id := range used {
		taken[strings.ToUpper(id)] = true
	}
	for _, m := range p.Milestones {
		taken[strings.ToUpper(m.ID)] = true
	}
	fresh, next := map[string]string{}, 1
	for i, m := range p.Milestones {
		if !slices.ContainsFunc(used, func(id string) bool { return strings.EqualFold(id, m.ID) }) || fresh[m.ID] != "" {
			continue // two with one id are the planner's to tell apart
		}
		for taken[fmt.Sprintf("M%d", next)] {
			next++
		}
		fresh[m.ID] = fmt.Sprintf("M%d", next)
		taken[fresh[m.ID]] = true
		p.Milestones[i].ID = fresh[m.ID]
	}
	for i := range p.Milestones {
		for j, dep := range p.Milestones[i].DependsOn {
			p.Milestones[i].DependsOn[j] = cmp.Or(fresh[dep], dep)
		}
	}
}

// check validates the plan of the milestones still to do. passed are the ids
// of milestones that stay, used those that may not be used again, and open the
// requirements no passed milestone has settled.
func (p *planAnswer) check(spec *Spec, passed, used, open []string) Problems {
	var out Problems
	p.renumber(used)
	if n := len(p.Milestones); n == 0 || n > maxMilestones {
		return Problems{fmt.Sprintf("milestones must have 1 to %d entries, not %d", maxMilestones, n)}
	}
	out = append(out, idProblems("milestone", planID, len(p.Milestones), func(i int) string { return p.Milestones[i].ID })...)
	var g graph
	var covered []string
	for _, m := range p.Milestones {
		g.add(m.ID, m.DependsOn)
		for i := range m.Commands {
			m.Commands[i] = strings.TrimSpace(m.Commands[i])
		}
		if strings.TrimSpace(m.Goal) == "" {
			out = append(out, fmt.Sprintf("milestone %s has no goal", m.ID))
		}
		if len(m.Requirements) == 0 {
			out = append(out, fmt.Sprintf("milestone %s names no requirement it works on", m.ID))
		}
		for _, id := range m.Requirements {
			if _, ok := spec.requirement(id); !ok {
				out = append(out, fmt.Sprintf("milestone %s names the requirement %q, which is not in the specification", m.ID, id))
			}
		}
		if len(m.Commands) == 0 && len(spec.commands(m.Requirements)) > 0 {
			out = append(out, fmt.Sprintf("milestone %s has no commands, but its requirements are verified by some", m.ID))
		}
		if slices.ContainsFunc(m.Commands, func(c string) bool { return c == "" || strings.Contains(c, "\n") }) {
			out = append(out, fmt.Sprintf("a command of milestone %s is empty or %s", m.ID, commandsOnOneLineOnly))
		}
		out = append(out, hiddenInCommand("a command of milestone "+m.ID, m.Commands...)...)
		covered = append(covered, m.Requirements...)
	}
	for _, id := range open {
		if !slices.Contains(covered, id) {
			out = append(out, fmt.Sprintf("requirement %s is in no milestone", id))
		}
	}
	return append(out, g.problems("milestone", passed)...)
}

// sorted returns the milestones in the order they will be done.
func (p *planAnswer) sorted(passed []string) []milestonePlan {
	var g graph
	byID := map[string]milestonePlan{}
	for _, m := range p.Milestones {
		byID[m.ID] = m
		g.add(m.ID, slices.DeleteFunc(slices.Clone(m.DependsOn), func(dep string) bool { return slices.Contains(passed, dep) }))
	}
	ids, _ := g.order()
	out := make([]milestonePlan, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out
}

func (a *tasksAnswer) check(access Access) Problems { return taskProblems(a.Tasks, nil, nil, access) }

// taskProblems validates new tasks, together with those beside them that are
// still to do; done are the ids of tasks that need not be waited for.
func taskProblems(tasks, beside []taskPlan, done []string, access Access) Problems {
	if n := len(tasks); n == 0 || n > maxTasks {
		return Problems{fmt.Sprintf("tasks must have 1 to %d entries, not %d", maxTasks, n)}
	}
	out := idProblems("task", planID, len(tasks), func(i int) string { return tasks[i].ID })
	anywhere := Access{Owned: []string{"."}, Forbidden: access.Forbidden, Frozen: access.Frozen}
	for i := range tasks {
		t := &tasks[i]
		t.Owned = tidyPaths(t.Owned)
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Instructions) == "" {
			out = append(out, fmt.Sprintf("task %s needs a title and instructions", t.ID))
		}
		if len(t.Owned) == 0 {
			out = append(out, fmt.Sprintf("task %s has no owned_paths, so its worker could write nothing", t.ID))
		}
		for _, p := range t.Owned {
			if err := anywhere.MayWrite(p); err != nil {
				out = append(out, fmt.Sprintf("an owned path of task %s cannot be given to it: %v", t.ID, err))
			}
		}
	}
	all := slices.Concat(tasks, beside)
	var g graph
	for _, t := range all {
		g.add(t.ID, t.DependsOn)
	}
	deps := g.problems("task", done)
	if out = append(out, deps...); len(deps) > 0 {
		return out // which tasks run at the same time is not known
	}
	for i, a := range tasks {
		for _, b := range all[i+1:] {
			if g.after(a.ID, b.ID) || g.after(b.ID, a.ID) {
				continue
			}
			if p, q, both := sharedPath(a.Owned, b.Owned); both {
				out = append(out, fmt.Sprintf("tasks %s and %s can run at the same time and both own files of %q and %q: "+
					"split the files between them, or let one depend on the other", a.ID, b.ID, p, q))
			}
		}
	}
	return out
}

// sharedPath finds a pattern of each list that can cover the same file.
func sharedPath(a, b []string) (p, q string, found bool) {
	for _, p := range a {
		for _, q := range b {
			if overlap(p, q) {
				return p, q, true
			}
		}
	}
	return "", "", false
}
