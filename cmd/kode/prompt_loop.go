package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	loopUsage = "usage: /loop <interval> [x<runs>] <prompt>, for example /loop 10m x6 is the build green? · /loop stop"
	// Every run costs money and nobody may be watching, so a loop always ends.
	defaultLoopRuns = 10
	maxLoopRuns     = 1000
	minLoopEvery    = time.Second
	maxLoopEvery    = 24 * time.Hour
)

// promptLoop is /loop: a prompt that is sent again and again while the session
// is open. A run is a line like one the user typed, read when the turn before
// it is over, so runs never overlap and what the user typed goes first. Only
// the goroutine of the REPL uses it.
type promptLoop struct {
	app      *app
	editor   *ui.Editor
	renderer *ui.Renderer
	active   *activeSession
	terminal bool // whether the user can stop a loop with ctrl+c

	prompt     string // "" when there is no loop
	every      time.Duration
	runs, done int
	next       time.Time // zero until the run before is over
	sessionID  string
}

func (l *promptLoop) command(_ context.Context, args string) (string, error) {
	if args == "" || args == "stop" {
		switch {
		case l.prompt == "":
			return "", errors.New("no loop is running · " + loopUsage)
		case args == "":
			return fmt.Sprintf("run %d of %d is next, every %s: %s", l.done+1, l.runs, l.every, ui.TermSafe(l.prompt)), nil
		}
		return l.end("stopped"), nil
	}
	every, runs, prompt, err := parseLoop(args)
	if err != nil {
		return "", err
	}
	if !l.terminal {
		return "", errors.New("/loop needs a terminal, where ctrl+c can stop it")
	}
	l.prompt, l.every, l.runs, l.done = prompt, every, runs, 0
	l.next, l.sessionID = time.Now(), l.active.currentID()
	return fmt.Sprintf("%d runs, %s apart · ctrl+c stops the loop", runs, every), nil
}

func parseLoop(args string) (every time.Duration, runs int, prompt string, err error) {
	first, prompt, _ := strings.Cut(args, " ")
	if every, err = time.ParseDuration(first); err != nil {
		return 0, 0, "", errors.New(loopUsage)
	}
	if every < minLoopEvery || every > maxLoopEvery {
		return 0, 0, "", fmt.Errorf("the interval has to be between %s and %s", minLoopEvery, maxLoopEvery)
	}
	prompt, runs = strings.TrimSpace(prompt), defaultLoopRuns
	if word, rest, _ := strings.Cut(prompt, " "); strings.HasPrefix(word, "x") {
		if n, notRuns := strconv.Atoi(word[1:]); notRuns == nil {
			if n < 1 || n > maxLoopRuns {
				return 0, 0, "", fmt.Errorf("a loop has between 1 and %d runs", maxLoopRuns)
			}
			prompt, runs = strings.TrimSpace(rest), n
		}
	}
	if prompt == "" {
		return 0, 0, "", errors.New(loopUsage)
	}
	if name, _, ok := slash.ParseSlash(prompt); ok && name == "loop" {
		return 0, 0, "", errors.New("a loop cannot start another one")
	}
	return every, runs, prompt, nil
}

// readLine reads the next line for the REPL: what the user sends, or the
// prompt of the loop when its time has come. What is in the input box then
// stays in it.
func (l *promptLoop) readLine(ctx context.Context, prompt string) (string, error) {
	for {
		switch {
		case l.prompt == "":
			return l.editor.ReadLine(ctx, prompt)
		case l.sessionID != l.active.currentID():
			l.say(l.end("stopped, as its conversation is closed"))
			continue
		case l.done == l.runs:
			l.say(l.end("finished"))
			continue
		case l.next.IsZero():
			l.next = time.Now().Add(l.every)
		}
		l.showStatus(", next " + l.next.Format("15:04"))
		wait, cancel := context.WithDeadline(ctx, l.next)
		line, err := l.editor.ReadLine(wait, prompt)
		cancel()
		switch {
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			l.done, l.next = l.done+1, time.Time{}
			l.showStatus("")
			l.editor.Submit(prompt, l.prompt)
			return l.prompt, nil
		case errors.Is(err, ui.ErrInputInterrupted):
			l.say(l.end("stopped"))
		default:
			return line, err
		}
	}
}

// turnFailed stops the loop after a turn that the user interrupted or that
// ended in an error, such as a spent budget.
func (l *promptLoop) turnFailed() {
	if l.prompt != "" {
		l.say(l.end("stopped"))
	}
}

func (l *promptLoop) end(how string) string {
	l.prompt = ""
	l.app.loopStatus.Store(nil)
	return fmt.Sprintf("loop %s after %d of %d runs", how, l.done, l.runs)
}

func (l *promptLoop) say(text string) {
	l.renderer.Info(text)
	l.renderer.BlankLine()
}

// showStatus puts the loop in the footer.
func (l *promptLoop) showStatus(more string) {
	status := fmt.Sprintf("loop %d/%d%s", l.done, l.runs, more)
	l.app.loopStatus.Store(&status)
}
