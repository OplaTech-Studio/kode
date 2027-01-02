package main

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

const (
	lessonMark = "- (kode) " // begins each note of its own in MEMORY.md
	maxLessons = 12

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
	add, gone, err := l.loop.Lessons(llm.ForPart(ctx, "what it learns for later"), lessonsIn(strings.Split(text, "\n")))
	if err != nil || len(add)+len(gone) == 0 {
		return // it was worth one try
	}
	for i := range add {
		add[i] = memory.PinnedLine(scrubSecretsOnly(add[i]))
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

// lessonsIn are the notes of kode among the lines of MEMORY.md, without their mark.
// Every other line belongs to the user or to a fact that was pinned.
func lessonsIn(lines []string) (lessons []string) {
	for _, line := range lines {
		if text, ok := strings.CutPrefix(line, lessonMark); ok {
			lessons = append(lessons, text)
		}
	}
	return lessons
}

// withLessons is lines with the notes add, each once, and without gone. The oldest
// notes make room.
func withLessons(lines, add, gone []string) []string {
	lines = slices.Clone(lines)
	for _, text := range add {
		if line := lessonMark + text; !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	over := len(lessonsIn(lines)) - maxLessons
	return slices.DeleteFunc(lines, func(line string) bool {
		text, ok := strings.CutPrefix(line, lessonMark)
		if !ok {
			return false
		}
		over--
		return over >= 0 || slices.Contains(gone, text)
	})
}
