package memory_test

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestACountOfTokensIsNoSecret(t *testing.T) {
	t.Parallel()
	for in, kept := range map[string]bool{
		"sessions.input_tokens = 100. The process crashed": true, "max_tokens=4096": true, "max_tokens =\n  4096": true, "MAX_OUTPUT_TOKENS = 128000,": true,
		"token = 4096": false, "tokens = 8h3kq92mvbx1": false, "session_token = 84736251": false, "api_key = 100": false, "password=1234": false,
	} {
		if out := memory.ScrubSecrets(in); (out == in) != kept {
			t.Errorf("ScrubSecrets(%q) = %q, kept: want %v", in, out, kept)
		}
	}
}

func TestScrubSecretsRedactsCredentialShapes(t *testing.T) {
	t.Parallel()

	// Every value below is fake and only shaped like a real credential.
	cases := []struct {
		name, in, secret, keep string
	}{
		{"env assignment", "KODE_API_KEY=fakevalue123", "fakevalue123", "KODE_API_KEY="},
		{"lowercase quoted", `db_password = "hunter2-fake"`, "hunter2-fake", "db_password"},
		{"token assignment", "GITHUB_TOKEN=abc.def-ghi", "abc.def-ghi", "GITHUB_TOKEN="},
		{"openai key", "use sk-proj-FAKEfakeFAKEfake0123 here", "sk-proj-FAKEfakeFAKEfake0123", "use "},
		{"github pat classic", "ghp_FAKE0123456789abcdefFAKE", "ghp_FAKE0123456789abcdefFAKE", ""},
		{"github pat fine", "github_pat_FAKE0123456789_abcdefghijk", "github_pat_FAKE0123456789_abcdefghijk", ""},
		{"aws key id", "id AKIAFAKEFAKEFAKE1234 end", "AKIAFAKEFAKEFAKE1234", " end"},
		{"slack", "xoxb-1234-5678-FAKEfake", "xoxb-1234-5678-FAKEfake", ""},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0.ZmFrZXNpZ25hdHVyZQ", "eyJzdWIiOiJmYWtlIn0", ""},
		{"bearer", "Authorization: Bearer FAKEfakeFAKEfake0123", "FAKEfakeFAKEfake0123", "Authorization:"},
		{
			"pem block",
			"key:\n-----BEGIN OPENSSH PRIVATE KEY-----\nRkFLRUZBS0VGQUtF\nRkFLRQ==\n-----END OPENSSH PRIVATE KEY-----\ndone",
			"RkFLRUZBS0VGQUtF", "done",
		},
		{"unterminated pem", "-----BEGIN RSA PRIVATE KEY-----\nRkFLRUZBS0U=", "RkFLRUZBS0U=", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := memory.ScrubSecrets(tc.in)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("ScrubSecrets(%q) = %q still contains %q", tc.in, got, tc.secret)
			}
			if !strings.Contains(got, "[redacted]") || !strings.Contains(got, tc.keep) {
				t.Fatalf("ScrubSecrets(%q) = %q, want [redacted] and %q kept", tc.in, got, tc.keep)
			}
		})
	}

	for _, plain := range []string{
		"OrderService uses_db PostgreSQL 17: partitioned by tenant_id",
		"--- PASS: TestParse/empty_line (0.00s)", `go test -v ./... | grep -q -- '--- PASS: TestR1_'`, "--- PASS: BenchmarkScan (1.2s)",
	} {
		if got := memory.ScrubSecrets(plain); got != plain {
			t.Errorf("ScrubSecrets changed text without secrets: %q", got)
		}
	}
	for _, secret := range []string{"PASS: Test1234fake", "PASS: hunter2-fake", "DB_PASS: TestFake1"} {
		if got := memory.ScrubSecrets(secret); !strings.HasSuffix(got, "PASS: [redacted]") {
			t.Errorf("ScrubSecrets left %q", got)
		}
	}
}

// The model reads its own history back after a compaction, and programs read the
// events of kode: code must not lose what only sounds like a secret.
func TestScrubKeepsCodeThatHandlesSecrets(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		"cfg.Remote.APIKey = NewSecret(val)", "APIKeyEnv: strings.TrimSpace(srv.APIKeyEnv),", "apiKey: opts.Remote.APIKey,", "authEnd = len(rest)",
		"WHERE state = ? AND repo_key = ?", `"KODE_REMOTE_API_KEY": true,`, "password = None", "const maxInputTokens = 20_000_000", "c.Author = AuthorUser", "author=Bob",
	} {
		if got := memory.ScrubSecrets(code); got != code {
			t.Errorf("%q becomes %q", code, got)
		}
	}
	for _, secret := range []string{"password=Tr0ub4dor.Horse", "api_key: abc.def.ghi", "authorization = c2VjcmV0", "password: 12345678", "secret=hunter2(x", "token = null0", "password=correct.Horse", "secret=123_456_789"} {
		if got := memory.ScrubSecrets(secret); !strings.Contains(got, "[redacted]") {
			t.Errorf("%q is left as it is", secret)
		}
	}
}
