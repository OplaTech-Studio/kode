package memory_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Every value below is fake; ZEBRA marks the part that must not survive.
var secretsInCode = []string{
	`const password = "ZEBRA-pass"`,
	`password := "ZEBRA-pass"`,
	`var password string = "ZEBRA-pass"`,
	`export const password: string = "ZEBRA-pass";`,
	`password: str = "ZEBRA-pass"`,
	`password: Optional[str] = "ZEBRA-pass"`,
	`let password: &'static str = "ZEBRA-pass";`,
	`String dbPassword = "ZEBRA-pass";`,
	`char password[] = "ZEBRA-pass";`,
	`password: ZEBRA-pass`,
	`{"password": "ZEBRA-pass"}`,
	`password: correct horse ZEBRA-pass`,
	`password: !secret "ZEBRA-pass"`,
	`password: "ZEBRA-pass`,
	"password:\n  ZEBRA-pass",
	"- name: DB_PASSWORD\n  value: ZEBRA-pass",
	`user, password := "admin", "ZEBRA-pass"`,
	`password := []byte("ZEBRA-pass")`,
	`os.Setenv("DB_PASSWORD", "ZEBRA-pass")`,
	`cfg.WithPassword("ZEBRA-pass")`,
	`if password == "ZEBRA-pass" {`,
	`ALTER USER app WITH PASSWORD 'ZEBRA-pass';`,
	`'password' => 'ZEBRA-pass',`,
	`:password => "ZEBRA-pass"`,
	`$cfg["password"] = "ZEBRA-pass";`,
	`password ||= "ZEBRA-pass"`,
	`password ?? "ZEBRA-pass"`,
	"Password: `ZEBRA-pass`,",
	`private val password by lazy { "ZEBRA-pass" }`,
	`#define PASSWORD "ZEBRA-pass"`,
	`<password>ZEBRA-pass</password>`,
	`DB_PASSWORD=ab;ZEBRA-pass`,
	`DB_PASS=ZEBRA-pass`,
	`dbPass := "ZEBRA-pass"`,
	`{"user":"app","pass":"ZEBRA-pass"}`,
	`password = "hun\"ZEBRA-pass"`,
	`password=ZEBRA-pass&user=x`,
	`mysql -u root --password ZEBRA-pass`,
	`signingKey := "ZEBRA-pass"`,
	`key: "ZEBRA-pass"`,
	`dsn := "postgres://app:ZEBRA-pass@db/main"`,
	`dsn := "postgres://app:p@ZEBRA-pass@db/main"`,
	`password := getEnv("DB_PASSWORD", "ZEBRA-pass")`,
	`var jwtKey = []byte("ZEBRA_secret")`,
	`private readonly key: string = "ZEBRA-pass"`,
	`{"key": "password", "value": "ZEBRA-pass"}`,
	`{"name": "DB_PASSWORD", "value": "ZEBRA-pass"}`,
	`log.Fatalf("set DB_PASSWORD or use %s", "ZEBRA-pass")`,
	"password: |\n  ZEBRA-pass",
	"password: >-\n  correct horse\n  ZEBRA-pass",
	"db:\n    password: |2+\n      first line\n\n      ZEBRA-pass\n    user: app",
	"- clientSecret: |\n    ZEBRA-pass",
	"os.Setenv(\"DB_PASSWORD\",\n\t\"ZEBRA-pass\")",
	"variable \"db_password\" {\n  type      = string\n  sensitive = true\n  default   = \"ZEBRA-pass\"\n}",
	"ENV DB_PASSWORD ZEBRA-pass",
	"ARG API_TOKEN ZEBRA-pass",
}

// Token shapes are recognized without a name beside them.
var secretShapes = []string{
	"AIzaZEBRA-pass0123456789012345678901234567",
	"glpat-ZEBRA-pass01234567890",
	"npm_ZEBRApass0123456789012345678901234567",
	"sk_live_ZEBRApass0123456789",
	"rk_test_ZEBRApass0123456789",
	"ASIAZEBRA00000000000",
	"-----BEGIN PGP PRIVATE KEY BLOCK-----\n\nZEBRA\n-----END PGP PRIVATE KEY BLOCK-----",
	"Authorization: Basic ZEBRAcGFzc3dvcmQ=",
	`req.Header.Set("Authorization", "Basic ZEBRAcGFzc3dvcmQ=")`,
	`{"authorization": "Basic ZEBRAcGFzc3dvcmQ="}`,
	"Authorization: Bearer ZEBRAcGFzc3dvcmQ0123",
	"authorization=Bearer ZEBRAcGFzc3dvcmQ0123",
	"password := bearer ZEBRAcGFzc3dvcmQ0123",
}

// Text queued for kode server or shown to the model unasked: env files, YAML,
// JSON, connection strings and token shapes.
var secretsInProse = []string{
	"api_keys: [primary, ZEBRA-pass1]", "passwords: [ZEBRA-pass1, ZEBRA-pass2]", "password: [a, ZEBRA-pass1]", "password: {db: ZEBRA-pass1}",
	"password: |\n  ZEBRA-pass1\nuser: x", `it takes "passwords": ["ZEBRA-pass1"]`,
	"DB_PASSWORD=ZEBRA-pass",
	"password: ZEBRA-pass",
	`{"password": "ZEBRA-pass"}`,
	`client_secret: 'ZEBRA-pass'`,
	"postgres://app:ZEBRA-pass@db.internal/main",
	"user: bob, pass: ZEBRA, host: db, port: 1", "{user: bob, pass: ZEBRA, host: db}", "pass: ZEBRA, please rotate it",
}

func TestScrubCodeRedactsEveryWayASecretIsAssigned(t *testing.T) {
	t.Parallel()
	for _, in := range append(append([]string(nil), secretsInCode...), secretShapes...) {
		if got := memory.ScrubCode(in); strings.Contains(got, "ZEBRA") {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
	}
}

func TestScrubSecretsRedactsSecretsInProse(t *testing.T) {
	t.Parallel()
	for _, in := range append(append([]string(nil), secretsInProse...), secretShapes...) {
		if got := memory.ScrubSecrets(in); strings.Contains(got, "ZEBRA") {
			t.Errorf("ScrubSecrets(%q) = %q", in, got)
		}
	}
}

func TestScrubKeepsTextThatOnlySoundsSecret(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"bypass := 1", "compass: north", "if token == nil {", "type Token struct {",
		"clone ssh://git@github.com/a/b", "see http://localhost:8080/x",
		"ENV PATH /usr/local/bin", "HTTP Basic authentication is supported",
		"note: |\n  zebra stays", "variable \"region\" {\n  default = \"zebra\"\n}",
	} {
		if got := memory.ScrubCode(in); got != in {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
	}
	for _, in := range []string{
		"password: [Validators.required, Validators.minLength(8)]", "password: {type: String, required: true, minlength: 8}",
		"api_key: [optional, string]", "note: |\n  the password is in Vault\n  ask ops",
		"All safety tests still pass: nesting, alias bomb, alias cycle and bounded memory.", "checks that pass: lint, vet, unit tests",
		"auth: JWT in cookies", "primary key: tenant_id", "bypass: true", "monkey: banana",
		"clone ssh://git@github.com/a/b", "see http://localhost:8080/x",
	} {
		if got := memory.ScrubSecrets(in); got != in {
			t.Errorf("ScrubSecrets(%q) = %q", in, got)
		}
	}
}

// Chunks are cut by line number, so no scrub rule may add or remove a line.
func TestScrubCodeKeepsTheNumberOfLines(t *testing.T) {
	t.Parallel()
	for _, in := range secretsInCode {
		src := "before\n" + in + "\nafter\n"
		if got := memory.RedactAcrossLines(src); strings.Count(got, "\n") != strings.Count(src, "\n") {
			t.Errorf("RedactAcrossLines(%q) = %q", src, got)
		}
	}
}

// "<" ends a value only where it opens a closing tag.
func TestScrubRedactsAWholeValueThatHoldsAngleBrackets(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"password=ab<cd":                  "password=[redacted]",
		"DB_PASSWORD=ab<cd>ef<":           "DB_PASSWORD=[redacted]",
		"<password>ZEBRA-pass</password>": "<password>[redacted]</password>",
	} {
		for name, scrub := range map[string]func(string) string{"ScrubSecrets": memory.ScrubSecrets, "ScrubCode": memory.ScrubCode} {
			if got := scrub(in); got != want && (name == "ScrubCode" || in[0] != '<') {
				t.Errorf("%s(%q) = %q, want %q", name, in, got, want)
			}
		}
	}
}

// "name: words" in a stored fact or note says where a secret is kept or how
// long it lives; only a value standing alone, or not a plain word, is one.
func TestScrubSecretsKeepsProseThatFollowsASecretsName(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"access token: 15 min lifetime; refresh token: 30 days, stored in Redis",
		"db password: read from Vault at kv/prod/db",
		"- credentials: run `aws sso login` first",
		"api token: 30-day expiry",
		"access token: 15m, refresh token: 30d",
		"secrets: Vault, never in env files",
		"password: min 8 chars",
		"the session token is short-lived",
		"The secret is AES-256.",
		"password hashing secret: argon2id",
		"the reset token is \"one-time\" and the api key is server-side.",
	} {
		if got := memory.ScrubSecrets(in); got != in {
			t.Errorf("ScrubSecrets(%q) = %q", in, got)
		}
	}
	for _, in := range []string{
		"db password: ZEBRApass",
		"db password: ZEBRApass, rotated monthly",
		"db password: ZEBRApass (rotated monthly)",
		"db password: ZEBRA-pass for the staging db",
		"db password: ZEBRA42 for the staging db",
		"db password: `ZEBRApass` for staging",
		"the db password is ZEBRA-pass.",
		"secret: ZEBRA-pass, never in env files",
	} {
		if got := memory.ScrubSecrets(in); strings.Contains(got, "ZEBRA") {
			t.Errorf("ScrubSecrets(%q) = %q", in, got)
		}
	}
}
