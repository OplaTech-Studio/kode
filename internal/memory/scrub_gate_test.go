package memory

import (
	"slices"
	"strings"
	"testing"
)

func TestNoPatternIsSkippedForTextItMatches(t *testing.T) {
	examples := []string{
		"- name: DB_PASSWORD\n  value: zebra-pass1",
		"password =\n\t\"zebra-pass1\"",
		"secret: str = \\\n    'zebra-pass1'",
		"'api_key' =>\n'zebra-pass1'",
		"pw := os.Getenv(\"DB_PASSWORD\") ||\n  \"zebra-pass1\"",
		"const token = env.API_TOKEN ??\n  'zebra-pass1';",
		"INSERT INTO users (name, password)\nVALUES ('admin', 'zebra-pass1')",
		"password:\n  \"zebra-pass1\"",
		"os.Setenv(\"DB_PASSWORD\",\n\t\"zebra-pass1\")",
		"client.WithPassword(\n\t\"zebra-pass1\")",
		"password: # rotated\n  zebra-pass1",
		"requirepass zebra-pass1",
		"docker   login -u ci -p zebra-pass1",
		"tool login --api-token zebra-pass123",
		"curl -u ci:zebra-pass1 https://example.org",
		"sshpass -p zebra-pass1 ssh host",
		"mysqldump -u root -pzebra-pass1 db",
		"ALTER USER app IDENTIFIED BY 'zebra-pass1';",
		"root:zebra-pass1@tcp(db:3306)/main",
		"req.SetBasicAuth(user, \"zebra-pass1\")",
		"- **Password**: zebra-pass1",
	}
	for name, rules := range map[string][]gatedRe{"later line": valueBelowRes, "command": commandSecretRes} {
		matched := make([]bool, len(rules))
		for _, example := range examples {
			for _, text := range []string{example, strings.ReplaceAll(example, "\n", " \t\r\n")} {
				for i, r := range rules {
					if !r.re.Get().MatchString(text) {
						continue
					}
					matched[i] = true
					if !slices.Contains(applicable(rules, text), r.re) {
						t.Errorf("%s pattern %d matches %q but holds none of %q", name, i, text, r.words)
					}
				}
			}
		}
		for i, ok := range matched {
			if !ok {
				t.Errorf("%s pattern %d (%q) has no example", name, i, rules[i].words)
			}
		}
	}
}
