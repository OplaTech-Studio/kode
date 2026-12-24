package memory_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Assembled, so that no scanner takes the test file for a leak.
var fakeSendGridKey = "SG." + "ZEBRA" + strings.Repeat("a", 17) + "." + "ZEBRA" + strings.Repeat("b", 38)

// Formatter line breaks, config dialects and command lines. Every value is
// fake; ZEBRA marks the part that must not survive.
var secretsInMoreForms = []string{
	"const jwtSecret =\n  process.env.JWT_SECRET_FOR_SESSION_SIGNING ||\n  \"ZEBRA-pass1\";",
	"const jwtSecret = process.env[\"JWT_SECRET\"] ??\n  'ZEBRA-pass1'",
	"const API_KEY: &str =\n    \"ZEBRA-pass1\";",
	"password = \"\"\"\nZEBRA-pass1\n\"\"\"",
	"SECRET_KEY = '''ZEBRA-first\n  ZEBRA-second'''",
	"api_keys: [a, ZEBRA-pass1]",
	"secrets: {stripe: ZEBRA-pass1}",
	"- name: DB_PASSWORD # rotated by ops\n  value: ZEBRA-pass1",
	"{\n  \"apiVersion\": \"v1\",\n  \"kind\": \"Secret\",\n  \"data\": {\n    \"DATABASE_URL\": \"ZEBRApass1\"\n  }\n}",
	"apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: Secret\n  stringData:\n    DATABASE_URL: ZEBRA-pass1",
	"items:\n- data:\n    DATABASE_URL: ZEBRA-pass1\n  kind: Secret",
	"CREATE USER app IDENTIFIED BY 'ZEBRA-pass1';",
	"INSERT INTO users (name, password)\nVALUES ('admin', 'ZEBRA-pass1');",
	"dsn := \"app:ZEBRA-pass1@tcp(db:3306)/main\"",
	"req.SetBasicAuth(\"admin\", \"ZEBRA-pass1\")",
	"auth = HTTPBasicAuth('admin', 'ZEBRA-pass1')",
	"sshpass -p ZEBRA-pass1 ssh ops@db",
	"sshpass -p 'ZEBRA-pass1' scp a ops@db:",
	"mysqldump -u root -pZEBRA-pass1 main",
	"redis-server --port 6379 --requirepass ZEBRA-pass1",
	"curl https://example.test \\\n  -H 'Accept: */*' \\\n  -u admin:ZEBRA-pass1",
	"- **Password**: ZEBRA-pass1",
	"**API Key:** `ZEBRA-pass1`",
	"**Token**: ZEBRA-pass1 (staging)",
	"use " + fakeSendGridKey + " to send",
}

func TestScrubCodeRedactsSecretsInMoreForms(t *testing.T) {
	t.Parallel()
	for _, in := range secretsInMoreForms {
		if got := memory.ScrubCode(in); strings.Contains(got, "ZEBRA") {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
		src := "before\n" + in + "\nafter\n"
		if got := memory.RedactAcrossLines(src); strings.Count(got, "\n") != strings.Count(src, "\n") {
			t.Errorf("RedactAcrossLines(%q) changed the number of lines: %q", src, got)
		}
	}
}

func TestScrubCodeKeepsWhatOnlyLooksLikeThoseForms(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"ok := hasPassword(u) ||\n\t\"guest\" == u.Name",
		"api_keys: [primary, secondary]",
		"valuesFrom:\n  - kind: Secret\n    name: creds\ndata:\n  log-level: debug",
		"INSERT INTO users (name, password)\nVALUES ($1, $2);",
		"dsn := fmt.Sprintf(\"%s:%s@tcp(%s)/db\", user, pw, host)",
		"mysql -u root -p main",
		"ssh -p 2222 ops@db",
		"redis-server --port 6379",
		"curl https://example.test \\\n  -d @body.json",
		"- **Password**: must be at least 8 characters",
		"**Password** reset",
		"q := \"CREATE USER %s IDENTIFIED BY '%s'\"",
		"// the frame on the goroutine identified by 'goid'.",
	} {
		if got := memory.ScrubCode(in); got != in {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
	}
	// A URL with a user is not a driver's user:password@tcp(host).
	url := "mysql://root:ZEBRA-pass1@tcp(db:3306)/main"
	if got, want := memory.ScrubCode(url), "mysql://root:[redacted]@tcp(db:3306)/main"; got != want {
		t.Errorf("ScrubCode(%q) = %q, want %q", url, got, want)
	}
	// A name that only starts like a secret's opens no string to redact.
	help := "PASSWORD_HELP = \"\"\"\nChoose 12 characters.\n\"\"\""
	if got := memory.RedactAcrossLines(help); got != help {
		t.Errorf("RedactAcrossLines(%q) = %q", help, got)
	}
}
