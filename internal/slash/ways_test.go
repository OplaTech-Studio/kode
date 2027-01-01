package slash

import "testing"

// Every command says how it stands to a turn that runs, and no other name does.
func TestEveryCommandHasItsWay(t *testing.T) {
	t.Parallel()
	commands := NewRouter(Options{}).commands
	for name := range commands {
		if _, ok := ways[name]; !ok {
			t.Errorf("/%s does not say in ways whether it is answered during a turn", name)
		}
	}
	for name := range ways {
		if _, ok := commands[name]; !ok {
			t.Errorf("ways has /%s, which is no command", name)
		}
	}
}
