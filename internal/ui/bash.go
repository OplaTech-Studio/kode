package ui

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// BashRun is a command the user ran in bash mode ("!" on an empty input)
// and what it printed. It reaches the model as a context block at the head
// of the next user message.
type BashRun struct {
	Command  string
	Stdout   string
	Stderr   string
	ExitCode int
}

// BashPrefix starts a line sent from bash mode: the input box shows it as
// the mode's marker, and history keeps it, so a recalled command comes back
// in bash mode.
const BashPrefix = "!"

// bashPlaceholder is drawn dim in an empty bash-mode box, after its "! ".
const bashPlaceholder = "run a shell command"

const (
	bashInputTag    = "bash-input"
	bashStdoutTag   = "bash-stdout"
	bashStderrTag   = "bash-stderr"
	bashExitCodeTag = "bash-exit-code"
)

// bashCloseEscaper keeps command text and output from closing a block early:
// a printed "</bash-stdout>" would otherwise end the output there, and what
// follows would read as text the user typed.
var bashCloseEscaper = strings.NewReplacer("</bash-", "&lt;/bash-")

// ContextBlock is the run as the model sees it:
// <bash-input>…</bash-input>, <bash-stdout>…</bash-stdout> and
// <bash-stderr>…</bash-stderr> on their own lines, plus
// <bash-exit-code>N</bash-exit-code> when the command failed.
func (b BashRun) ContextBlock() string {
	var sb strings.Builder
	tag := func(name, text string) {
		sb.WriteString("<" + name + ">" + bashCloseEscaper.Replace(text) + "</" + name + ">\n")
	}
	tag(bashInputTag, b.Command)
	tag(bashStdoutTag, b.Stdout)
	tag(bashStderrTag, b.Stderr)
	if b.ExitCode != 0 {
		tag(bashExitCodeTag, strconv.Itoa(b.ExitCode))
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

// SplitBashContext takes the bash-mode blocks off the head of a user
// message and returns them with the rest of the message: what the user typed
// after running them, if anything.
func SplitBashContext(content string) (runs []BashRun, rest string) {
	rest = content
	for {
		trimmed := strings.TrimLeft(rest, "\n")
		cmd, after, ok := cutTag(trimmed, bashInputTag)
		if !ok {
			return runs, rest
		}
		run := BashRun{Command: cmd}
		if run.Stdout, after, ok = cutTag(strings.TrimLeft(after, "\n"), bashStdoutTag); !ok {
			return runs, rest
		}
		if run.Stderr, after, ok = cutTag(strings.TrimLeft(after, "\n"), bashStderrTag); !ok {
			return runs, rest
		}
		if code, more, found := cutTag(strings.TrimLeft(after, "\n"), bashExitCodeTag); found {
			run.ExitCode, _ = strconv.Atoi(code)
			after = more
		}
		runs = append(runs, run)
		rest = after
	}
}

// cutTag reads "<name>text</name>" at the start of s.
func cutTag(s, name string) (text, rest string, ok bool) {
	body, found := strings.CutPrefix(s, "<"+name+">")
	if !found {
		return "", s, false
	}
	text, rest, found = strings.Cut(body, "</"+name+">")
	if !found {
		return "", s, false
	}
	return text, rest, true
}

// BashOutput prints what a bash-mode command printed under its "! command"
// line: stdout as is, stderr in red, then "exit code N" in red when it
// failed, after a "└" like a slash command's result.
func (r *Renderer) BashOutput(run BashRun) {
	markBlock(r.rows.w, false)
	var b strings.Builder
	r.writeBashOutput(&b, run, 0)
	_, _ = io.WriteString(r.out, b.String())
}

// writeBashOutput lays out run's output; maxLines > 0 caps each stream for
// the /resume transcript.
func (r *Renderer) writeBashOutput(b *strings.Builder, run BashRun, maxLines int) {
	var rows []string
	add := func(text string, style func(string) string) {
		text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
		if strings.TrimSpace(text) == "" {
			return
		}
		more := 0
		if lines := strings.Split(text, "\n"); maxLines > 0 && len(lines) > maxLines {
			text, more = strings.Join(lines[:maxLines], "\n"), len(lines)-maxLines
		}
		for _, ln := range strings.Split(TermSafe(text), "\n") {
			wrapped := []string{ln}
			if r.interactive {
				wrapped = wrapPlainLine(ln, CommandResultWidth(r.cols()), 0)
			}
			for _, w := range wrapped {
				rows = append(rows, style(w))
			}
		}
		if more > 0 {
			rows = append(rows, r.styles.Dim(fmt.Sprintf("… %d more lines", more)))
		}
	}
	add(run.Stdout, func(s string) string { return s })
	add(run.Stderr, r.styles.DiffDel)
	if run.ExitCode != 0 {
		rows = append(rows, r.styles.DiffDel(fmt.Sprintf("exit code %d", run.ExitCode)))
	}
	if len(rows) == 0 {
		rows = append(rows, r.styles.Dim("(no output)"))
	}
	for i, row := range rows {
		if i == 0 {
			b.WriteString("  " + r.styles.Dim("└") + " " + row + "\n")
			continue
		}
		b.WriteString(strings.Repeat(" ", commandResultIndent) + row + "\n")
	}
}
