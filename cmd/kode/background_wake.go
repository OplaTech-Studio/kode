package main

import (
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// maxWakes is how often in a row what ends in the background begins a turn that
// nobody asked for: a server that dies again and again must not talk to the model
// all night.
const maxWakes = 5

// maxTaskWakes is the same for the results of sub-agents, which the model was promised.
const maxTaskWakes = 100

// backgroundWake is the wakeSource of commands and sub-agents in the background
// that end by themselves while the session waits.
type backgroundWake struct {
	news  func() []string
	owed  func() bool // a sub-agent has a result for the model
	tell  func(string)
	ready chan struct{}
	inRow int
}

func newBackgroundWake(news func() []string, owed func() bool, tell func(string)) *backgroundWake {
	return &backgroundWake{news: news, owed: owed, tell: tell, ready: make(chan struct{}, 1)}
}

// changed has Take asked: something in the background began or ended.
func (w *backgroundWake) changed() {
	if w == nil {
		return
	}
	select {
	case w.ready <- struct{}{}:
	default:
	}
}

// Ready implements wakeSource.
func (w *backgroundWake) Ready() <-chan struct{} { return w.ready }

// Take implements wakeSource.
func (w *backgroundWake) Take() (sentLine, bool) {
	if w.inRow >= maxWakes && (!w.owed() || w.inRow >= maxTaskWakes) {
		if w.inRow < maxTaskWakes {
			w.inRow = maxTaskWakes // told once
			w.tell("what ends in the background waits for your next message now: it has begun " + strconv.Itoa(maxWakes) + " turns in a row")
		}
		return sentLine{}, false
	}
	news := w.news()
	if len(news) == 0 {
		return sentLine{}, false
	}
	w.inRow++
	return sentLine{text: strings.Join(news, "\n\n"), fromTeam: true}, true
}

// backgroundNews is what ended by itself in the background. What the user stopped
// waits for their next message.
func (a *app) backgroundNews() []string {
	news := a.endedCommands()
	if a.taskEnded.Swap(false) {
		news = append(a.Subagents.TakeBackgroundResults(), news...)
	}
	return news
}

// endedCommands is what the model has to know of commands that ended in the
// background; the user is told too.
func (a *app) endedCommands() []string {
	var news []string
	for _, c := range a.Tools.TakeEndedCommands() {
		a.notice(c.Line)
		news = append(news, ui.ContextBlock("background_task", c.Text))
	}
	return news
}
