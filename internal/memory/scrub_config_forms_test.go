package memory_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Config and command forms that give a secret its value away from its name.
// Every value is fake; ZEBRA marks the part that must not survive.
var secretsInConfigs = []string{
	"API_TOKENS = [\n    \"ZEBRA-pass\",\n]",
	"api_keys = [\n  'ZEBRA-pass', # primary\n]",
	"apiKeys := []string{\n\t\"ZEBRA-pass\",\n}",
	"SECRET_KEY = (\n    \"ZEBRA-pass\"\n)",
	"passwords:\n    - ZEBRA-pass",
	"passwords:\n- admin-ZEBRA\n- ZEBRA-pass",
	"Parameters:\n  DBPassword:\n    Type: String\n    NoEcho: true\n    Default: ZEBRA-pass",
	"apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  DATABASE_URL: ZEBRA-pass",
	"stringData:\n  DATABASE_URL: ZEBRA-pass\nkind: Secret",
	`<string name="api_key">ZEBRA-pass</string>`,
	"<key>ApiSecret</key>\n\t<string>ZEBRA-pass</string>",
	"password = <<EOT\nZEBRA-pass\nEOT",
	"password = <<-EOT\n  ZEBRA-pass\n  EOT",
	"password: # rotate monthly\n    ZEBRA-pass",
	`curl -H "Authorization: Token ZEBRA-pass" https://example.test`,
	`proxy_set_header Authorization "Basic ZEBRApass";`,
	"requirepass ZEBRA-pass",
	"docker login -u bot -p ZEBRA-pass registry.example.test",
	"docker login -p 'ZEBRA-pass' registry.example.test",
	"curl -u bot:ZEBRA-pass https://example.test",
	"url: https://hooks.slack.com/services/T00000000/B00000000/ZEBRAZEBRAZEBRA",
}

func TestScrubCodeRedactsSecretsInConfigAndCommandForms(t *testing.T) {
	t.Parallel()
	for _, in := range secretsInConfigs {
		if got := memory.ScrubCode(in); strings.Contains(got, "ZEBRA") {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
		src := "before\n" + in + "\nafter\n"
		if got := memory.RedactAcrossLines(src); strings.Count(got, "\n") != strings.Count(src, "\n") {
			t.Errorf("RedactAcrossLines(%q) changed the number of lines: %q", src, got)
		}
	}
}

// The same shapes holding names, references and code keep them.
func TestScrubCodeKeepsNamesAndReferencesInThoseForms(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"REQUIRED_SECRETS = [\n    \"DATABASE_URL\",\n    \"API_KEY\",\n]",
		"AUTH_PASSWORD_VALIDATORS = [\n    {\n        \"NAME\": \"django.contrib.auth.password_validation.MinimumLengthValidator\",\n    },\n]",
		"tokens := []string{\n\t\"<-\",\n\t\"+=\",\n}",
		"services:\n  app:\n    secrets:\n      - db-password",
		"kind: ConfigMap\ndata:\n  log-level: debug",
		"kind: Secret\nmetadata:\n  name: db-creds\n  labels:\n    app: api",
		`<string name="password_hint">Enter your password</string>`,
		`<string name="password">Password</string>`,
		`docker login -u bot -p "$REGISTRY_PASSWORD" registry.example.test`,
		`curl -u "bot:$TOKEN" https://example.test`,
		"password: # see the vault\nuser: app",
	} {
		if got := memory.ScrubCode(in); got != in {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
	}
}
