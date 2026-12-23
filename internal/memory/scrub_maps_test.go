package memory_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Secrets held in a map, or in a block below another secret-named key. Every
// value is fake; ZEBRA marks the part that must not survive. The keys stay.
var secretsInMaps = map[string]string{
	"auth:\n  passwords:\n    admin: ZEBRA-pass1": "auth:\n  passwords:\n    admin: [redacted]",
	"secrets:\n  stripe: ZEBRA-pass1\n  mailgun: 'ZEBRA-pass2' # eu\nuser: app-1": "secrets:\n  stripe: [redacted]\n" +
		"  mailgun: [redacted] # eu\nuser: app-1",
	"const secrets = {\n  stripe: \"ZEBRA-pass1\",\n};":                 "const secrets = {\n  stripe: [redacted],\n};",
	"var apiTokens = map[string]string{\n\t\"ci\": \"ZEBRA-pass1\",\n}": "var apiTokens = map[string]string{\n\t\"ci\": [redacted],\n}",
	"db_passwords = {\n  admin = \"ZEBRA-pass1\"\n}":                    "db_passwords = {\n  admin = [redacted]\n}",
	"$passwords = [\n    'admin' => 'ZEBRA-pass1',\n];":                 "$passwords = [\n    'admin' => [redacted],\n];",
	"\"credentials\": {\n  \"admin\": \"ZEBRA-pass1\"\n}":               "\"credentials\": {\n  \"admin\": [redacted]\n}",
	"secret:\n  create: true\n  password: |\n    ZEBRA-pass1\n  user: app": "secret:\n  create: true\n  password: |\n" +
		"    [redacted]\n  user: app",
	"secret:\n  passwords:\n    - ZEBRA-pass1": "secret:\n  passwords:\n    - [redacted]",
	"secrets = {\n  password = <<EOT\nZEBRA-pass1\nEOT\n  admin = \"ZEBRA-pass2\"\n}": "secrets = {\n" +
		"  password = <<EOT\n[redacted]\nEOT\n  admin = [redacted]\n}",
	"secrets:\n  db:\n    admin: ZEBRA-pass1": "secrets:\n  db:\n    admin: [redacted]",
}

func TestScrubCodeRedactsSecretsInMapsAndNestedBlocks(t *testing.T) {
	t.Parallel()
	for in, want := range secretsInMaps {
		if got := memory.ScrubCode(in); got != want {
			t.Errorf("ScrubCode(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// Maps and blocks under secret-sounding names also hold names, places and
// settings, and the key on the next line is not the value of the one above.
func TestScrubCodeKeepsNamesAndSettingsInSecretMaps(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"secrets:\n  db_password:\n    file: ./db_password.txt\n    name: prod-db-secret",
		"secrets:\n  - source: db_v2\n    target: redis-secret-1\n    uid: '103'\n    mode: 0440",
		"volumes:\n  - name: certs\n    secret:\n      optional: false\n      defaultMode: 0400\n      mountPath: /etc/tls-1",
		"password: {\n  minLength: 8,\n  pattern: \"^[a-z0-9]+$\",\n  autocomplete: \"new-password\",\n}",
		"const secrets = {\n  provider: \"vault\",\n  ttl: \"15m\",\n  region: \"us-east-1\",\n  length: 32,\n};",
		"const secrets = {\n  stripe: process.env.STRIPE_2,\n  region: currentRegion(),\n};",
		"\"secrets\": [\n  {\n    \"name\": \"DB_PASSWORD\",\n    \"valueFrom\": \"arn:aws:ssm:eu-1:1:parameter/db\"\n  }\n]",
		"credentials:\n  token:\n    header: Authorization",
		"auth:\n  secrets:\n    enabled: true",
		"SECRET_KEY=\nDATABASE_HOST=localhost",
		"Secret:\n  properties:\n    ID:\n      example: \"blt1owaxmitz71\"",
		"credential:\n  mechanism: MONGODB-X509\n  mechanism_properties: ~\n  AccountID: \"012345678901\"",
		"masterKey:\n  projectId: devprod-drivers\n  location: us-east-1",
		"secrets:\n  kms:\n    primary: arn:aws:kms:us-east-1:1:key/89fc",
		"const STORAGE_KEYS = {\n  theme: \"app-theme\",\n};",
		"run-with-test-credentials:\n  - command: shell.exec\n    params:\n      working_dir: src/go.example.org/driver-v2",
	} {
		for name, scrub := range map[string]func(string) string{"ScrubCode": memory.ScrubCode, "RedactAcrossLines": memory.RedactAcrossLines} {
			if got := scrub(in); got != in {
				t.Errorf("%s(%q) = %q", name, in, got)
			}
		}
	}
}

func TestScrubSecretsTakesTheNextKeyForAKey(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"secrets:\n  stripe:\n    enabled: true": "secrets:\n  stripe:\n    enabled: true",
		"DB_PASSWORD=\nDB_HOST=localhost":        "DB_PASSWORD=\nDB_HOST=localhost",
		"db password:\n  ZEBRA-pass\nuser: app":  "db password:\n  [redacted]\nuser: app",
		"api_key =\n  \"ZEBRA-pass\"":            "api_key =\n  [redacted]",
	} {
		if got := memory.ScrubSecrets(in); got != want {
			t.Errorf("ScrubSecrets(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// The whole-file pass, which the local index sees, reads an entry's key before
// it redacts the value.
func TestRedactAcrossLinesKeepsTheNamesOfSecretObjects(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"volumes:\n  - name: certs\n    secret:\n      secretName: my-tls-1\n",
		"env:\n  secretKeyRef:\n    name: db-creds-1\n    key: password\n",
	} {
		if got := memory.RedactAcrossLines(in); got != in {
			t.Errorf("RedactAcrossLines(%q) = %q", in, got)
		}
	}
}

// The index redacts the whole file before cutting it, so line numbers must
// hold.
func TestRedactAcrossLinesKeepsTheNumberOfLinesOfMaps(t *testing.T) {
	t.Parallel()
	for in := range secretsInMaps {
		src := "before\n" + in + "\nafter\n"
		got := memory.RedactAcrossLines(src)
		if strings.Count(got, "\n") != strings.Count(src, "\n") || strings.Contains(got, "ZEBRA") {
			t.Errorf("RedactAcrossLines(%q) = %q", src, got)
		}
	}
}
