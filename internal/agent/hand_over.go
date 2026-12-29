package agent

import (
	"encoding/json"
	"path"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// minWork is how many tool calls make a turn work that is handed over, and not a question
// that is answered.
const minWork = 5

// notForTrying are the programs that kode does not run only because its answer names them:
// they show or open something, or change what lies outside the project.
var notForTrying = map[string]bool{
	"cd": true, "export": true, "source": true, ".": true, "echo": true, "cat": true, "ls": true, "less": true, "man": true, "exit": true,
	"open": true, "xdg-open": true, "start": true, "code": true, "vim": true, "nvim": true, "nano": true, "tmux": true, "kode": true,
	"git": true, "gh": true, "ssh": true, "scp": true, "rsync": true, "curl": true, "wget": true,
	"sudo": true, "brew": true, "apt": true, "apt-get": true, "dnf": true, "pip": true, "pip3": true,
	"kubectl": true, "helm": true, "docker": true, "docker-compose": true, "podman": true, "terraform": true,
	"rm": true, "mv": true, "cp": true, "mkdir": true, "chmod": true, "chown": true, "kill": true, "pkill": true,
}

// notForTryingWith are the same for what a package manager is told.
var notForTryingWith = map[string]bool{"install": true, "i": true, "add": true, "publish": true, "login": true, "deploy": true}

// shellCalls are the programs that script starts, each with the first word that is no flag:
// "euporie notebook" and ".venv/bin/python train.py". How the program is named counts, as
// python and .venv/bin/python need not know the same packages.
func shellCalls(script string) (calls []string) {
	prog, err := parseShell(script)
	if err != nil {
		return nil
	}
	syntax.Walk(prog, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		var words []string
		for _, w := range call.Args {
			var b strings.Builder
			_ = syntax.NewPrinter().Print(&b, w)
			if text := strings.Trim(b.String(), `"'`); len(words) == 0 || !strings.HasPrefix(text, "-") {
				words = append(words, strings.TrimPrefix(text, "./"))
			}
			if len(words) == 2 {
				break
			}
		}
		calls = append(calls, strings.Join(words, " "))
		return true
	})
	return calls
}

// untried is the first command that answer tells the user to run and that is in none of the
// commands that ran, or "".
func untried(answer string, ran map[string]bool) string {
	var block strings.Builder
	shell := false
	for line := range strings.Lines(answer) {
		text := strings.TrimSpace(line)
		lang, fence := strings.CutPrefix(text, "```")
		switch {
		case fence && shell:
			for _, call := range shellCalls(block.String()) {
				program, with, _ := strings.Cut(call, " ")
				if !ran[call] && !notForTrying[path.Base(program)] && !notForTryingWith[with] && !strings.ContainsAny(call, "<$") {
					return call
				}
			}
			shell = false
			block.Reset()
		case fence:
			shell = lang == "bash" || lang == "sh" || lang == "zsh" || lang == "shell" || lang == "console"
		case shell:
			block.WriteString(strings.TrimPrefix(text, "$ ") + "\n")
		}
	}
	return ""
}

// noteWork keeps what the turn has done, for tries.
func (r *turnRun) noteWork(calls []llm.ToolCall) {
	r.did += len(calls)
	for _, c := range calls {
		switch c.Name {
		case "edit_file", "write_file":
			r.did += minWork
		case "bash":
			var in struct{ Command string }
			_ = json.Unmarshal([]byte(c.Arguments), &in) // the tool says what is wrong with it
			for _, call := range shellCalls(in.Command) {
				if r.ran == nil {
					r.ran = map[string]bool{}
				}
				r.ran[call] = true
			}
		}
	}
}

// tries has the model run a command first that its answer hands to the user, once in a turn.
// A model that has tested its work another way takes it for done, and the user is the first
// to run it: with another interpreter, from another folder.
func (r *turnRun) tries(step int, reply llm.Message) bool {
	if r.l.isSubagent || r.sentToTry || r.did < minWork || step >= r.l.maxSteps || r.spend.stopNote() != "" {
		return false
	}
	command := untried(reply.Content, r.ran)
	if command == "" {
		return false
	}
	r.handedOver = r.begun + strings.TrimSpace(reply.Content) + "\n\n"
	r.begun, r.sentToTry = "", true
	r.history = append(r.history, reply, llm.Message{Role: llm.RoleUser, Content: ui.SentOnHeader + "tells the user to run `" + command +
		"`, which you have not run that way] Run it now as the user will, with the same program and from the same folder; of one with a screen of its own, or a server, " +
		"start it for a moment or find out which interpreter, packages and files it takes. Repair what goes wrong. Then add to your answer, without repeating it, " +
		"what came of it and the right command if it is another. If it cannot be run here, say that you have not tried it."})
	r.whole = r.history
	return true
}
