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
}

// Text queued for kode server or shown to the model unasked: env files, YAML,
// JSON, connection strings and token shapes.
var secretsInProse = []string{
	"DB_PASSWORD=ZEBRA-pass",
	"password: ZEBRA-pass",
	`{"password": "ZEBRA-pass"}`,
	`client_secret: 'ZEBRA-pass'`,
	"postgres://app:ZEBRA-pass@db.internal/main",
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
	} {
		if got := memory.ScrubCode(in); got != in {
			t.Errorf("ScrubCode(%q) = %q", in, got)
		}
	}
	for _, in := range []string{
		"auth: JWT in cookies", "primary key: tenant_id", "bypass: true", "monkey: banana",
		"clone ssh://git@github.com/a/b", "see http://localhost:8080/x",
	} {
		if got := memory.ScrubSecrets(in); got != in {
			t.Errorf("ScrubSecrets(%q) = %q", in, got)
		}
	}
}
