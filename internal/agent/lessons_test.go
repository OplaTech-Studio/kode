package agent_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

func TestLessonsTakesOnlyShortLinesOfTheFormAskedFor(t *testing.T) {
	t.Parallel()
	known := []string{"python3 is missing", "make check takes 12 min"}
	long := strings.Repeat("x", 300)
	for name, tc := range map[string]struct {
		answer, finish string
		add, gone      []string
	}{
		"none":       {"NONE", "stop", nil, nil},
		"both":       {"+ use `make test`\n- python3 is missing\n", "stop", []string{"use `make test`"}, []string{"python3 is missing"}},
		"twice":      {"+ a\n+ a", "stop", []string{"a"}, nil},
		"known":      {"+ python3 is missing\n- never noted", "stop", nil, nil},
		"chatter":    {"Here they are:\n\n+ a\n* b\n+\n+ " + long + "\n+ bad\x1b[31m", "stop", []string{"a"}, nil},
		"too many":   {"+ a\n+ b\n+ c\n+ d\n+ e", "stop", []string{"a", "b", "c", "d"}, nil},
		"broken off": {"+ a\n+ half of", "length", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answer := textResp(tc.answer)
			answer.resp.FinishReason = tc.finish
			client := &scriptedLoopClient{steps: []scriptedStep{textResp("done"), answer}}
			sess, loop := newTestLoop(t, client, &fakeToolExecutor{}, agent.LoopOptions{})
			if _, err := loop.RunTurn(t.Context(), "do it", agent.TurnHooks{}); err != nil {
				t.Fatal(err)
			}
			before := fmt.Sprint(sess.History())
			add, gone, err := loop.Lessons(t.Context(), known)
			if err != nil || !slices.Equal(add, tc.add) || !slices.Equal(gone, tc.gone) {
				t.Errorf("add %q, gone %q, %v", add, gone, err)
			}
			if fmt.Sprint(sess.History()) != before {
				t.Error("the conversation changed")
			}
			if asked := client.reqs[1].Messages; !strings.HasSuffix(asked[len(asked)-1].Content, strings.Join(known, "\n")) {
				t.Error("the model is not told what is known")
			}
		})
	}
}
