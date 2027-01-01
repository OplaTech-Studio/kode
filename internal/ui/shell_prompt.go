package ui

import (
	"fmt"
	"strings"
)

// ShellPrompt describes a pending shell command requiring user review.
type ShellPrompt struct {
	AgentName  string
	IsSubagent bool
	Command    string
	// Reason is the policy's reason for asking, shown as "Asking because: …".
	Reason string
	// Outside says that the command is to run outside the OS sandbox. Only a person can
	// allow that.
	Outside bool
	// Terminal says that the command gets a terminal, whose screen kode reads.
	Terminal bool
	// Background says that the agent goes on while the command runs.
	Background bool
	// Network says that the command gets the network.
	Network bool
	// Into names the program in a terminal that Command is typed into, "" for a command.
	Into string
	// Unheld says that no sandbox will hold the command, for whatever reason, so a yes
	// counts only once all of it has been on the screen.
	Unheld           bool
	PersistPrefixes  []string
	CanPersistPrefix bool
	// GrantScope is what "Yes, and don't ask again for …" covers, worded by the
	// permission policy; empty derives it from PersistPrefixes.
	GrantScope string
	// AllowReadDir is a non-secret external directory that the user may allow
	// reading for this session when auto mode asks for a user-named outside read.
	AllowReadDir string
	// Recheck, when set, asks the permission policy again once the dialog's
	// turn comes: true means an answer given meanwhile ("don't ask again" in a
	// parallel agent's dialog) now allows the command, so it runs without asking.
	Recheck func() bool
}

func (r ShellPrompt) title() string {
	switch {
	case r.Into != "":
		return "Type into " + ClipOneLine(r.Into, 60)
	case r.Terminal && r.Outside:
		return "Program in a terminal, outside the sandbox"
	case r.Terminal:
		return "Program in a terminal"
	case r.Outside:
		return "Bash command outside the sandbox"
	}
	return "Bash command"
}

// asks is the question for a screen that does not show the title.
func (r ShellPrompt) asks() string {
	where := ""
	if r.Outside {
		where = " outside the sandbox"
	}
	switch {
	case r.Into != "":
		return "Type this into " + ClipOneLine(r.Into, 60) + "?"
	case r.Terminal:
		return "Run this program in a terminal" + where + "?"
	}
	return "Run this command" + where + "?"
}

func (r ShellPrompt) about() string {
	if r.Into != "" {
		return "Type(" + r.Command + ")"
	}
	return "Bash(" + r.Command + ")"
}

// Request is what a judge reads of the prompt.
func (r ShellPrompt) Request() Request {
	kind := ShellCommandKind
	if r.Into != "" {
		kind = "input for a program that runs in a terminal"
	}
	return Request{Agent: r.AgentName, Kind: kind, Action: r.Command, Reason: r.Reason, Person: r.Outside, Unheld: r.Unheld,
		How: fmt.Sprintf("terminal %t, background %t", r.Terminal, r.Background), Plain: !r.Terminal && !r.Background && !r.Outside && r.Into == "", Online: r.Network}
}

// shellGrantScope words what "don't ask again" covers for req, empty when
// the answer cannot be offered.
func (p *Prompter) shellGrantScope(req ShellPrompt) string {
	if !req.CanPersistPrefix || len(req.PersistPrefixes) == 0 {
		return ""
	}
	if scope := strings.TrimSpace(req.GrantScope); scope != "" {
		return scope
	}
	quoted := make([]string, len(req.PersistPrefixes))
	for i, pfx := range req.PersistPrefixes {
		quoted[i] = "`" + pfx + "`"
	}
	return strings.Join(quoted, ", ") + " commands" + inThisProject
}
