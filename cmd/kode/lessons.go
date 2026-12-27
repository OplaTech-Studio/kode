package main

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	lessonsHead = "Found out while working here, by kode itself (/memory changes it):"
	maxLessons  = 12

	// Short work finds out nothing that is worth a line in every session after it.
	lessonCalls    = 25
	lessonFailures = 3
	lessonsTimeout = time.Minute
)

// learner keeps for the next session what this one had to find out: that a program is
// missing here, how long the tests take, which fail anyway. In measured runs such
// notes saved a fifth to a half of what the same work cost.
type learner struct {
	app  *app
	loop *agent.Loop
	// calls of the main agent since it was asked, also in turns that were stopped
	calls, failed atomic.Int32
	asking        atomic.Bool
}

// watch counts the calls and those that fail.
func (l *learner) watch(hooks *agent.TurnHooks) {
	done := hooks.OnToolDone
	hooks.OnToolDone = func(ev agent.ToolEvent, res agent.ToolResult) {
		l.calls.Add(1)
		if res.IsError && !res.UserRejected {
			l.failed.Add(1)
		}
		done(ev, res)
	}
}

// afterTurn asks the model once enough has gone wrong, while its prompt is cached. As
// with any line that the model pins, nobody is asked only in auto mode.
func (l *learner) afterTurn(ctx context.Context, outcome agent.TurnOutcome) {
	cached := outcome.HasUsage && 2*outcome.LastUsage.CachedInputTokens > outcome.LastUsage.InputTokens
	if !l.app.Config.Memory.Learn || !l.app.autoMode() || outcome.StoppedByUser || !cached ||
		l.calls.Load() < lessonCalls || l.failed.Load() < lessonFailures || !l.asking.CompareAndSwap(false, true) {
		return
	}
	l.calls.Store(0)
	l.failed.Store(0)
	go func() {
		defer crash.Recover()
		defer l.asking.Store(false)
		ctx, cancel := context.WithTimeout(ctx, lessonsTimeout)
		defer cancel()
		l.learn(ctx)
	}()
}

func (l *learner) learn(ctx context.Context) {
	text, _, err := l.app.PinnedMemory.Load()
	if err != nil {
		return
	}
	_, known, _ := splitLessons(strings.Split(text, "\n"))
	add, gone, err := l.loop.Lessons(ctx, known)
	if err != nil || len(add)+len(gone) == 0 {
		return // it was worth one try
	}
	for i := range add {
		add[i] = scrubSecretsOnly(add[i])
	}
	if _, err := l.app.PinnedMemory.Update(func(lines []string) []string { return withLessons(lines, add, gone) }); err != nil {
		l.app.warnOnce("not noted for the next session: " + err.Error())
		return
	}
	var said []string
	for _, line := range add {
		said = append(said, "noted for the next session: "+line)
	}
	for _, line := range gone {
		said = append(said, "no longer noted: "+line)
	}
	l.app.activity.Beside(strings.Join(said, "\n"))
}

// splitLessons finds the lessons in the lines of MEMORY.md, without their dash.
func splitLessons(lines []string) (before, lessons, after []string) {
	at := slices.Index(lines, lessonsHead)
	if at < 0 {
		return lines, nil, nil
	}
	end := at + 1
	for ; end < len(lines) && strings.HasPrefix(lines[end], "- "); end++ {
		lessons = append(lessons, lines[end][2:])
	}
	return lines[:at], lessons, lines[end:]
}

// withLessons is lines with add in the list and without gone. The oldest make room.
func withLessons(lines, add, gone []string) []string {
	before, lessons, after := splitLessons(lines)
	lessons = slices.DeleteFunc(append(lessons, add...), func(l string) bool { return slices.Contains(gone, l) })
	out := slices.Clone(before)
	if len(lessons) > 0 {
		out = append(out, lessonsHead)
	}
	for _, l := range lessons[max(0, len(lessons)-maxLessons):] {
		out = append(out, "- "+l)
	}
	return append(out, after...)
}
