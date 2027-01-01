package agent

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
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
// python and .venv/bin/python need not know the same packages. A call for help is none.
func shellCalls(script string) (calls []string) {
	prog, err := parseShell(script)
	if err != nil {
		return nil
	}
	syntax.Walk(prog, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 || slices.ContainsFunc(call.Args, asksForHelp) {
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

// asksForHelp reports whether w makes a program only tell about itself, which is no try of it.
func asksForHelp(w *syntax.Word) bool {
	switch w.Lit() {
	case "--help", "-h", "-help", "--version", "-V":
		return true
	}
	return false
}

// newCall is the first program that script starts and that is worth trying, unless it ran.
func newCall(script string, ran map[string]bool) string {
	for _, call := range shellCalls(script) {
		program, with, _ := strings.Cut(call, " ")
		if !ran[call] && !notForTrying[path.Base(program)] && !notForTryingWith[with] && !strings.ContainsAny(call, "<$") {
			return call
		}
	}
	return ""
}

// inlineCommand is the first of the commands between backticks in a line of text that newCall
// finds. Most of what stands there is a name or a formula: it is a command when it gives a
// program a file that is in root.
func inlineCommand(line, root string, ran map[string]bool) string {
	for i, span := range strings.Split(line, "`") {
		words := strings.Fields(span)
		if i%2 == 0 || len(words) < 2 {
			continue
		}
		for _, w := range words[1:] {
			w = strings.Trim(w, `"'`)
			if info, err := os.Stat(filepath.Join(root, w)); path.Ext(w) == "" || err != nil || info.IsDir() {
				continue
			}
			if call := newCall(span, ran); call != "" {
				return call
			}
		}
	}
	return ""
}

// untried is the first command that answer tells the user to run and that is in none of the
// commands that ran, or "". Files are looked up in root.
func untried(answer, root string, ran map[string]bool) string {
	var block strings.Builder
	fenced, shell := false, false
	for line := range strings.Lines(answer) {
		text := strings.TrimSpace(line)
		lang, fence := strings.CutPrefix(text, "```")
		switch {
		case fence && shell:
			if call := newCall(block.String(), ran); call != "" {
				return call
			}
			shell, fenced = false, false
			block.Reset()
		case fence:
			fenced = !fenced
			shell = fenced && (lang == "bash" || lang == "sh" || lang == "zsh" || lang == "shell" || lang == "console")
		case shell:
			block.WriteString(strings.TrimPrefix(text, "$ ") + "\n")
		case !fenced:
			if call := inlineCommand(text, root, ran); call != "" {
				return call
			}
		}
	}
	return ""
}

var notebookName = regexp.MustCompile("[^\\s`\"'()\\[\\]*]+\\.ipynb\\b")

// unopened is the first notebook in root that answer hands over although no program that
// shows notebooks was started. That program picks the interpreter, and one that ran the
// cells another way knows nothing about it.
func unopened(answer, root string, ran map[string]bool) string {
	for call := range ran {
		program, with, _ := strings.Cut(call, " ")
		program = path.Base(program)
		if strings.HasPrefix(program, "euporie") || strings.HasPrefix(program, "jupyter-") || program == "jupyter" && (with == "lab" || with == "notebook") {
			return ""
		}
	}
	for _, name := range notebookName.FindAllString(answer, -1) {
		if info, err := os.Stat(filepath.Join(root, name)); err == nil && !info.IsDir() {
			return name
		}
	}
	return ""
}

// noteWork keeps what the turn has done, for tries.
func (r *turnRun) noteWork(calls []llm.ToolCall) {
	r.did += len(calls)
	for _, c := range calls {
		switch c.Name {
		case "edit_file", "write_file", "notebook_edit":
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
// to run it: with another interpreter, from another folder. Of a notebook that it made it
// hears what is missing in the run, and whether one is worth its time the model decides.
func (r *turnRun) tries(step int, reply llm.Message) bool {
	if r.l.isSubagent || r.sentToTry || r.did < minWork || step >= r.l.stepLimit() || r.spend.stopNote() != "" {
		return false
	}
	root := r.l.session.prefixOpts.WorktreeRoot
	var why, unrun string
	then := " Repair what goes wrong. Then add to your answer, without repeating it, what came of it and the right command, the whole line. " +
		"If it cannot be run here, say that you have not tried it."
	if r.l.unrun != nil {
		unrun = r.l.unrun(r.ctx, reply.Content)
	}
	if command := untried(reply.Content, root, r.ran); command != "" {
		why = "tells the user to run `" + command + "`, which you have not run that way] Run it now as the user will, with the same program and from the same folder; " +
			"of one with a screen of its own, or a server, start it for a moment or find out which interpreter, packages and files it takes."
	} else if notebook := unopened(reply.Content, root, r.ran); notebook != "" {
		why = "hands over " + notebook + ", which you have not opened as the user will] The program that shows a notebook picks the interpreter, and that one may lack the packages. " +
			"Take the program that the user named, or the one that is installed, start it with the notebook for a moment and see which interpreter its kernel runs."
	} else if unrun != "" {
		why = "hands over a notebook of yours]"
		then = " Whether it should be run now is yours to decide. Add to your answer, without repeating it, what came of a run, or in one sentence that it has not been run."
	} else {
		return false
	}
	if unrun != "" {
		why += " " + unrun
	}
	r.handedOver = r.begun + strings.TrimSpace(reply.Content) + "\n\n"
	r.begun, r.sentToTry = "", true
	r.history = append(r.history, reply, llm.Message{Role: llm.RoleUser, Content: ui.SentOnHeader + why + then + usersLanguage})
	r.whole = r.history
	return true
}
