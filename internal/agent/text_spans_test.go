package agent_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
)

func TestWhatACommandTakesForText(t *testing.T) {
	t.Parallel()
	for command, want := range map[string][]string{
		"echo a /x > b":                            {"/x", "a"},
		"echo \"$(cat /x)\" y":                     {"y"},
		"grep -rn '/x' /y":                         {"'/x'"},
		"sed -i 's,/x,/y,' /z":                     {"'s,/x,/y,'"},
		"git commit -am 'see /x' && cp /x /y":      {"'see /x'"},
		"gh pr create --title /x --body=/y":        {"--body=/y", "/x"},
		"git -C /r -c a=b --no-pager commit -m /x": {"/x"},
		"docker commit -m /x img":                  {"/x"},
		"grep '/x' f > /tmp/out":                   {"'/x'"},
		"wc -m /x; sort -m /x /y":                  nil,
		"rg --files /x":                            nil,
		"git commit -F - <<'E'\n/x\nE":             {"/x\nE"},
		"printf 'cat /x' > /tmp/s && sh /tmp/s":    nil,
		"printf 'cat /x' > s":                      {"'cat /x'"},
		"awk '{print > \"/x\"}' /y":                nil,
		"cat > notes <<'E'\n/x\nE":                 {"/x\nE"},
		"tee notes <<'E'\n/x\nE":                   {"/x\nE"},
		"tee notes /tmp/s <<'E'\n/x\nE":            nil,
		"cat > /tmp/s <<'E'\n/x\nE":                nil, // a script, as its own lines go to /tmp
		"cat > \"$F\" <<'E'\n/x\nE":                nil,
		"cat <<'E' | sh\n/x\nE":                    nil,
		"python3 - > out <<'E'\nopen('/x')\nE":     nil,
		"cat > notes <<E\n$(cat /x)\nE":            nil,
		"cp /x /y; ls /z":                          nil,
		"echo 'no end":                             nil,
	} {
		var got []string
		for _, s := range agent.TextSpans(command, func(file string) bool { return strings.HasPrefix(file, "/tmp/") }) {
			got = append(got, command[s[0]:s[1]])
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", command, got, want)
		}
	}
}
