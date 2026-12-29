package slash

import "testing"

func TestAnUnknownCommandNamesTheOneThatWasMeant(t *testing.T) {
	t.Parallel()
	r := NewRouter(Options{})
	for typed, want := range map[string]string{
		"hlep": "did you mean /help?", "clea": "did you mean /clear?", "mdoel": "did you mean /model?", "quti": "did you mean /quit?",
		"docter": "did you mean /doctor?", "compactt": "did you mean /compact?", "nosuch": "/help lists them", "x": "/help lists them", "deploy": "/help lists them",
	} {
		if got := r.unknownCommand(typed); got != "unknown command /"+typed+" ("+want+")" {
			t.Errorf("/%s: %s", typed, got)
		}
	}
}
