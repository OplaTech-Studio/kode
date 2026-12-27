package agent

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	maxLessonBytes = 240
	maxNewLessons  = 4

	lessonsPrompt = `[This is kode, not the user.] The next session in this project begins without this conversation. What about this machine and this project cost you steps here that you would have saved, had you known it at the start? A command that does not work here and what does instead; what fails here whatever one changes; how this is built, run and checked, and how long that takes; what took long to find.
Answer with at most 4 lines and nothing else. Each begins with "+ " and says one fact that will still be true next week, with the exact command or path, in under 200 characters. Leave out the task itself and what was changed for it, what the instructions or the memory of the project say already, what holds in any project, and secrets. When a line of the list below has turned out wrong, give it again word for word after "- ". Answer NONE when there is nothing of that kind; that is usual.
Call no tool. The list so far:
`
)

// Lessons asks the model what the next session in this project should know from the
// start, given what is known already: lines to add and lines of known to take back.
// Asked right after a turn nearly all of the request comes from the prompt cache.
// Nothing of it enters the conversation.
func (l *Loop) Lessons(ctx context.Context, known []string) (add, gone []string, err error) {
	resp, err := l.askBeside(ctx, lessonsPrompt+strings.Join(known, "\n"), func(llm.StreamEvent) error { return nil })
	if err != nil || resp.FinishReason == "length" || len(resp.Message.ToolCalls) > 0 {
		return nil, nil, err
	}
	for line := range strings.SplitSeq(resp.Message.Content, "\n") {
		sign, text, _ := strings.Cut(strings.TrimSpace(line), " ")
		text = strings.TrimSpace(text)
		switch {
		case text == "" || len(text) > maxLessonBytes || strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }):
		case sign == "+" && len(add) < maxNewLessons && !slices.Contains(known, text) && !slices.Contains(add, text):
			add = append(add, text)
		case sign == "-" && slices.Contains(known, text):
			gone = append(gone, text)
		}
	}
	return add, gone, nil
}
