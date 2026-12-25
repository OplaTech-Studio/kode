package agent

import "testing"

// The cap on max_steps is for agent files. A member of a team, whose steps kode
// sets itself, was cut off by it in the middle of its task.
func TestStepsThatKodeSetsAreNotCapped(t *testing.T) {
	t.Parallel()
	s := &SubagentExecutor{opts: SubagentOptions{TaskMaxSteps: 25}}
	place := taskPlace{tools: &fakeDebugBaseExecutor{}}
	for steps, want := range map[int]int{0: 25, 7: 7, 3 * MaxCustomAgentSteps: 3 * MaxCustomAgentSteps} {
		setup, refused := s.setUpTask(&CustomAgent{Name: "ann", Body: "x", MaxSteps: steps}, place, false, nil)
		if refused != "" || setup.steps != want {
			t.Errorf("max steps %d: %d, %q; want %d", steps, setup.steps, refused, want)
		}
	}
	files, _ := normalizeFrozenAgents([]CustomAgent{{Name: "file", Description: "d", Body: "x", MaxSteps: 9999}})
	if len(files) != 1 || files[0].MaxSteps != MaxCustomAgentSteps {
		t.Errorf("an agent file gets %+v", files)
	}
}
