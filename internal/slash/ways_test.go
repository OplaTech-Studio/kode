package slash

import "testing"

// Every command says how it stands to a turn that runs, and no other name does.
func TestEveryCommandHasItsWay(t *testing.T) {
	t.Parallel()
	commands := NewRouter(Options{}).commands
	for name := range commands {
		w, ok := ways[name]
		if !ok {
			t.Errorf("/%s does not say in ways whether it is answered during a turn", name)
		}
		if w.model == nil {
			t.Errorf("/%s does not say in ways whether the model may give it", name)
		}
	}
	for name := range ways {
		if _, ok := commands[name]; !ok {
			t.Errorf("ways has /%s, which is no command", name)
		}
	}
}

// What is said after a command that waits goes to the model before it, unless the command changes
// what the work is done with: who turns the sandbox on and then names a script means it for that.
func TestWhatIsSaidKeepsItsPlaceBehindAChange(t *testing.T) {
	t.Parallel()
	for line, apart := range map[string]bool{
		"/provider": true, "/setup": true, "/tui classic": true, "/memory connect https://memory.example": true, "/memory disconnect": true,
		"/config sandbox=on": false, "/agents create reviewer": false, "/agents untrust": false, "/import": false,
		"/memory add the port is 7717": false, "/memory clear": false, "/clear": false, "/compact": false, "hello": false,
	} {
		if got := IsApart(line); got != apart {
			t.Errorf("a message overtakes %q: %v", line, got)
		}
	}
}
