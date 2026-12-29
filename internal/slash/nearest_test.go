package slash

import (
	"strings"
	"testing"
)

func TestAnUnknownCommandNamesTheOneThatWasMeant(t *testing.T) {
	t.Parallel()
	r := NewRouter(Options{})
	for name, here := range elsewhere {
		if command, isCommand := strings.CutPrefix(here, "/"); isCommand && r.commands[command].handler == nil && r.commands[command].turn == nil {
			t.Errorf("/%s is said to be %s, which does not exist", name, here)
		}
		if IsBuiltin(name) {
			t.Errorf("/%s is a command of kode", name)
		}
	}
	for typed, want := range map[string]string{
		"hlep": "did you mean /help?", "clea": "did you mean /clear?", "mdoel": "did you mean /model?", "quti": "did you mean /quit?",
		"docter": "did you mean /doctor?", "usage": "here it is /cost", "btwhoi": "did you mean /btw hoi?", "compactt": "did you mean /compact?", "nosuch": "/help lists them", "x": "/help lists them", "deploy": "/help lists them",
	} {
		if got := r.unknownCommand(typed); got != "unknown command /"+typed+" ("+want+")" {
			t.Errorf("/%s: %s", typed, got)
		}
	}
}
