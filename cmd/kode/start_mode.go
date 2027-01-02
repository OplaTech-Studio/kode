package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// startModeTool is start_mode: the commands that begin work, for the model. Without it a
// model that was asked for a swarm took sub-agents and told the user that kode has none.
//
// The words of its description count. As long as it wanted a goal "with paths and what is done
// already", two cheap models looked at the files first and then did the work themselves. Asked
// for a mode in the words of a user, they started a swarm in 15 of 28 trials, a goal in 3 of 18
// and teamwork in none of 12: each sentence once, and what had failed twice more. Since the call
// comes first, with what the user said, it is 34 of 36, 17 of 18 and 9 of 12, each sentence
// three times.
type startModeTool struct{ app *app }

// The modes are the names of the commands.
var startModes = []string{"swarm", "teamwork", "goal", "loop", "challenge", "study"}

// offerStartMode registers it, kode_info and wake_me, where somebody can watch the work.
func (a *app) offerStartMode(reg *tools.Registry, approver tools.Approver) error {
	prompter, somebody := approver.(*ui.Prompter)
	if !somebody {
		return nil
	}
	return errors.Join(reg.Register(startModeTool{a}), reg.Register(kodeInfoTool{a, prompter}), reg.Register(wakeTool{a}))
}

func (startModeTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: "start_mode",
		Description: `Work in one of kode's own modes, which the user may ask for without its name. Make this your first call, with what the user said: the mode itself looks at the files and asks what is open. It begins once your turn has ended, so end the turn.
swarm: a team of agents side by side who write to each other, on a board that the user sees (/swarm board). Always when the user wants a swarm, a team or several agents to do the work; task is for a part that you need yourself.
teamwork: a long project in milestones, each reviewed by somebody else, at four to six times the time.
goal: turn after turn until check passes, or all of the goal holds. Whenever the user says until when to go on, also when that looks quick: "keep going until the tests pass", "fix it until the linter is clean".
loop: the same message again and again: "every hour, look at ...".
challenge: somebody else tries to break what was changed.
study: you teach the user something until they can do it alone. When they want to be taught ("teach me ..."), not for a single question. goal is only the topic, in two or three words, or the name of its file in study/.`,
		Parameters: json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["swarm","teamwork","goal","loop","challenge","study"]},` +
			`"goal":{"type":"string","description":"All that the user wants, in their words, with what was said before that belongs to it"},` +
			`"check":{"type":"string","description":"goal: a shell command"},"every":{"type":"string","description":"loop: such as 10m"}},"required":["mode","goal"]}`),
	}
}

func (startModeTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var in struct{ Mode, Goal string }
	_ = json.Unmarshal(raw, &in) // Execute says what is wrong with it
	// The user is asked once the turn has ended.
	return tools.RiskReadOnly, strings.TrimSpace("start_mode " + strings.Trim(in.Mode+": "+ui.ClipOneLine(in.Goal, 60), ": "))
}

func (t startModeTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	line, refused := t.command(ctx, raw)
	if refused != "" {
		return tools.CallOutput{Content: refused, IsError: true}, nil
	}
	t.app.modeWish.Store(&line)
	return tools.CallOutput{Content: "It begins as soon as your turn has ended. End it now with one sentence, and leave the work to that mode."}, nil
}

// command is the line that the user would type, or why it cannot be.
func (t startModeTool) command(ctx context.Context, raw json.RawMessage) (line, refused string) {
	var in struct{ Mode, Goal, Check, Every string }
	if err := json.Unmarshal(raw, &in); err != nil || !slices.Contains(startModes, in.Mode) || strings.TrimSpace(in.Goal) == "" {
		return "", "start_mode needs a mode, one of " + strings.Join(startModes, ", ") + ", and a goal"
	}
	crew := t.app.swarm().Crew()
	switch {
	case tools.AgentFromContext(ctx, nil, nil).IsSubagent:
		return "", "only the main agent changes the mode"
	case t.app.modeStarted.Load():
		return "", "you have started a mode for this message already; for another one ask the user"
	case crew != nil && !crew.Ended():
		return "", "this session has a team already: team_spawn adds a member"
	case t.app.commandWish.Load() != nil:
		return "", "a command waits for the end of this turn: start the mode in the next one"
	case t.app.loopStatus.Load() != nil:
		return "", "a goal or a loop is at work: go on with it, and give parts of it to sub-agents with task"
	}
	// A goal that begins like a sub-command, such as "stop ...", is still a goal.
	goal := strings.TrimSpace(in.Goal)
	first, n := utf8.DecodeRuneInString(goal)
	goal = string(unicode.ToUpper(first)) + goal[n:]
	switch {
	case in.Mode == "goal" && in.Check != "":
		// kode runs it by itself in the sandbox, where only a rule against it is left to ask.
		if plan := t.app.Authorizer.EvaluateShell(in.Check); plan.Decision == agent.DecisionDeny {
			return "", "the check is denied by policy: " + plan.Reason
		}
		goal = `check="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(in.Check) + `" ` + goal
	case in.Mode == "loop":
		goal = cmp.Or(in.Every, "10m") + " " + goal
		_, _, message, err := parseLoop(goal)
		if err != nil {
			return "", err.Error()
		}
		if _, _, isCommand := slash.ParseSlash(message); isCommand {
			return "", "a loop that you start sends a message: only the user gives commands, such as /config, that change what you may do"
		}
	}
	return "/" + in.Mode + " " + goal, ""
}

// startWishedMode has the next line be the command that the model has asked for, once
// the user agrees; in auto mode nobody is asked.
func (r *repl) startWishedMode(ctx context.Context) {
	wish := r.app.modeWish.Swap(nil)
	if wish == nil {
		return
	}
	if !r.app.autoMode() {
		name, goal, _ := strings.Cut(*wish, " ")
		// As a permission, which the page shows, too.
		yes, err := r.prompter.ConfirmText(ctx, "Start "+name, fmt.Sprintf("Start %s for this?", name), goal) // all of it: there may be a command that kode runs as its check
		if err != nil {
			return
		}
		if !yes {
			r.pending = "Not with " + name + ", please. Go on without it."
			return
		}
	}
	r.app.modeStarted.Store(true)
	r.pending = *wish
}
