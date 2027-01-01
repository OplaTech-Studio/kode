package main

import (
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// backgroundWake is the wakeSource of commands and sub-agents in the background
// that end by themselves while the session waits.
type backgroundWake struct {
	news  func() []string
	pace  *pace
	ready chan struct{}
	later *time.Timer // tells again of news that has to wait
}

func newBackgroundWake(news func() []string, p *pace) *backgroundWake {
	return &backgroundWake{news: news, pace: p, ready: make(chan struct{}, 1)}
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
	if w.later != nil {
		w.later.Stop()
	}
	if wait := w.pace.soonest().Sub(w.pace.now()); wait > 0 {
		w.later = time.AfterFunc(wait, w.changed)
		return sentLine{}, false
	}
	news := w.news()
	if len(news) == 0 {
		return sentLine{}, false
	}
	text := strings.Join(news, "\n\n")
	w.pace.woke(text)
	return sentLine{text: text, fromTeam: true}, true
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
		a.later.ended(c.ID)
		a.diary.note(happened{Kind: diaryCommand, What: c.Line, Bad: c.Failed})
		news = append(news, ui.ContextBlock("background_task", c.Text))
	}
	return news
}
