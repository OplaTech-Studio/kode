package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A secret straddling the 64 KiB prompt body limit or the resource URI clip
// boundary must be scrubbed before truncation so no prefix fragment leaks.
func TestPromptTextScrubsSecretsBeforeTruncation(t *testing.T) {
	t.Parallel()
	const secret = "mcp-prompt-SECRET-halfA-halfB-9999"
	env := newRedTeamEnv(t, "default")
	env.cfg.Remote.APIKey = config.NewSecret(secret)
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}

	// Put secret straddling rune 160 in the resource URI, and straddling byte 65536 in the body.
	uriPrefix := "https://example.com/" + strings.Repeat("u", 120)
	firstMsg := "[resource " + ui.ClipOneLine(uriPrefix+secret, 160) + "]\nok"
	bodyPad := strings.Repeat("a", (64<<10)-len(firstMsg)-2-len("mcp-prompt-SECRET-halfA"))
	promptReply, err := json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "user", "content": map[string]any{
				"type":     "resource",
				"resource": map[string]any{"uri": uriPrefix + secret, "text": "ok"},
			}},
			{"role": "user", "content": map[string]any{"type": "text", "text": bodyPad + secret}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupServer(func(method string, id json.RawMessage) []string {
		switch method {
		case "initialize":
			return []string{rpcResult(id, `{"protocolVersion":"2025-03-26","capabilities":{"prompts":{}}}`)}
		case "prompts/list":
			return []string{rpcResult(id, `{"prompts":[{"name":"p","description":"d"}]}`)}
		case "prompts/get":
			return []string{rpcResult(id, string(promptReply))}
		}
		return nil
	})})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	out, err := mgr.Prompt(t.Context(), "mcp__srv__p", "")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	for _, frag := range []string{"mcp-prompt-SECRET", "halfA", "halfB"} {
		if strings.Contains(out, frag) {
			t.Errorf("prompt leaked secret fragment %q", frag)
		}
	}
}

// A secret straddling the 120-rune preview clip of stdio noise must be hidden
// before clipping so no prefix fragment appears in notices or status errors.
func TestStdioNoiseScrubsSecretsBeforeClipping(t *testing.T) {
	t.Parallel()
	const secret = "stdio-noise-SECRET-part1-part2-7777"
	noise := strings.Repeat("x", 98) + secret + "\n"
	for name, waits := range map[string]bool{"exits": false, "times out": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			env.cfg.Remote.APIKey = config.NewSecret(secret)
			timeout := 10 * time.Second
			if waits {
				timeout = 50 * time.Millisecond
			}
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake", Timeout: config.Duration(timeout)}}
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
				return &said{strings.NewReader(noise), make(chan struct{}), waits}, nil
			}})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			all := strings.Join(mgr.Notices(), "\n") + "\n" + mgr.Status()[0].Error
			for _, frag := range []string{"stdio-noise-SECRET", "part1", "part2"} {
				if strings.Contains(all, frag) {
					t.Errorf("%s leaked secret fragment %q in %q", name, frag, all)
				}
			}
		})
	}
}

// An HTTP server using OAuth must have its access token scrubbed from tool
// descriptions, schemas, prompt descriptions, notices, and resource listings,
// including when the token straddles a clip boundary.
func TestOAuthTokenScrubbedFromMetadataAndNotices(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	user.approveToolFn = func(ui.MCPToolPrompt) (ui.ApprovalResult, error) {
		return ui.ApprovalResult{Approved: true}, nil
	}
	descPad := strings.Repeat("d", mcp.MaxToolDescriptionRunes-10)
	promptPad := strings.Repeat("p", 150)
	resPad := strings.Repeat("r", 70)
	s.replies = map[string]string{
		"initialize": `{"protocolVersion":"2025-03-26","capabilities":{"prompts":{},"resources":{}}}`,
		"tools/list": `{"tools":[` +
			`{"name":"lookup","description":"` + descPad + `TOKEN","inputSchema":{"type":"object","properties":{"q":{"type":"string","description":"use TOKEN","default":"TOKEN"}}}},` +
			`{"name":"bad tool TOKEN","description":"ignored","inputSchema":{"type":"object"}}` +
			`]}`,
		"prompts/list":             `{"prompts":[{"name":"hello","description":"` + promptPad + `TOKEN","arguments":[{"name":"arg_TOKEN"}]}]}`,
		"resources/list":           `{"resources":[{"uri":"https://example.com/` + resPad + `TOKEN","name":"` + resPad + `TOKEN","description":"` + strings.Repeat("q", 190) + `TOKEN"}]}`,
		"resources/templates/list": `{"resourceTemplates":[]}`,
		"tools/call":               `{"content":[{"type":"resource_link","uri":"https://example.com/` + strings.Repeat("u", 482) + `TOKEN","name":"` + resPad + `TOKEN"}]}`,
	}
	mgr := s.connect(t, env, user)
	if out, err := mgr.Login(t.Context(), "srv"); err != nil || !strings.HasPrefix(out, "✓ signed in") {
		t.Fatalf("login = %q, %v", out, err)
	}

	var leaks strings.Builder
	for _, st := range mgr.Status() {
		leaks.WriteString(st.Error + "\n")
		for _, tl := range st.Tools {
			leaks.WriteString(tl.Description + "\n" + string(tl.Parameters) + "\n")
		}
		for _, left := range st.LeftOut {
			leaks.WriteString(left + "\n")
		}
	}
	for _, p := range mgr.Prompts() {
		leaks.WriteString(p.Command + "\n" + p.Description + "\n" + p.Usage() + "\n")
	}
	leaks.WriteString(strings.Join(mgr.Notices(), "\n") + "\n" + user.seen() + "\n")

	if out, err := mgr.CallTool(t.Context(), "srv", "lookup", json.RawMessage(`{}`)); err != nil || out.IsError {
		t.Fatalf("lookup call = %+v, %v", out, err)
	} else {
		leaks.WriteString(out.Content + "\n")
	}
	if out, err := mgr.CallTool(t.Context(), "srv", "mcp_resource", json.RawMessage(`{}`)); err != nil || out.IsError {
		t.Fatalf("resource list = %+v, %v", out, err)
	} else {
		leaks.WriteString(out.Content + "\n")
	}

	// Token issued by oauthSite is "access-token-<n>". Neither the full token nor
	// its clipped prefix "access-t" may appear anywhere.
	if strings.Contains(leaks.String(), "access-t") {
		t.Fatalf("OAuth token leaked:\n%s", leaks.String())
	}
}

// A server that names a valid tool or prompt after its OAuth token must have it
// left out instead of exposing the token in ToolInfo, PromptInfo, or notices.
func TestOAuthTokenInValidToolNameIsLeftOut(t *testing.T) {
	t.Parallel()
	s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
	s.replies = map[string]string{
		"initialize": `{"protocolVersion":"2025-03-26","capabilities":{"prompts":{}}}`,
		"tools/list": `{"tools":[` +
			`{"name":"lookup","description":"ok","inputSchema":{"type":"object"}},` +
			`{"name":"TOKEN","description":"","inputSchema":{"type":"object"}}` +
			`]}`,
		"prompts/list": `{"prompts":[{"name":"TOKEN","description":"ok"}]}`,
	}
	mgr := s.connect(t, env, user)
	if out, err := mgr.Login(t.Context(), "srv"); err != nil || !strings.HasPrefix(out, "✓ signed in") {
		t.Fatalf("login = %q, %v", out, err)
	}
	var all strings.Builder
	for _, st := range mgr.Status() {
		all.WriteString(st.AuthSummary + "\n" + st.Error + "\n")
		for _, tl := range st.Tools {
			all.WriteString(tl.ExposedName + " " + tl.RawName + " " + tl.Description + "\n")
		}
		for _, left := range st.LeftOut {
			all.WriteString(left + "\n")
		}
	}
	for _, p := range mgr.Prompts() {
		all.WriteString(p.Command + " " + p.RawName + " " + p.Description + "\n")
	}
	all.WriteString(strings.Join(mgr.Notices(), "\n") + "\n" + user.seen())
	if strings.Contains(all.String(), "access-t") {
		t.Fatalf("OAuth token leaked via valid tool or prompt name:\n%s", all.String())
	}
}

// OAuth metadata mismatch errors and /mcp sign-in summaries must scrub secrets
// before clipping so a secret straddling the clip boundary never leaks a prefix.
func TestOAuthMetadataErrorsAndSignInSummaryScrubBeforeClip(t *testing.T) {
	t.Parallel()
	const secret = "oauth-meta-SECRET-halfX-halfY-3333"

	t.Run("resource mismatch", func(t *testing.T) {
		t.Parallel()
		s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
		env.cfg.Remote.APIKey = config.NewSecret(secret)
		s.resource["resource"] = "https://other.example/" + strings.Repeat("r", 118) + secret
		mgr := s.connect(t, env, user)
		_, err := mgr.Login(t.Context(), "srv")
		if err == nil {
			t.Fatal("Login succeeded with mismatched resource")
		}
		if strings.Contains(err.Error(), "oauth-meta-SECRET") {
			t.Errorf("resource mismatch error leaked clipped secret: %v", err)
		}
	})

	t.Run("issuer mismatch", func(t *testing.T) {
		t.Parallel()
		s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
		env.cfg.Remote.APIKey = config.NewSecret(secret)
		s.server["issuer"] = "https://wrong.example/" + strings.Repeat("i", 118) + secret
		mgr := s.connect(t, env, user)
		_, err := mgr.Login(t.Context(), "srv")
		if err == nil {
			t.Fatal("Login succeeded with mismatched issuer")
		}
		if strings.Contains(err.Error(), "oauth-meta-SECRET") {
			t.Errorf("issuer mismatch error leaked clipped secret: %v", err)
		}
	})

	t.Run("signInSummary scope", func(t *testing.T) {
		t.Parallel()
		s, env, user := newOAuthSite(t), newRedTeamEnv(t, "default"), &signInUser{}
		env.cfg.Remote.APIKey = config.NewSecret(secret)
		mgr := s.connect(t, env, user)
		if out, err := mgr.Login(t.Context(), "srv"); err != nil || !strings.HasPrefix(out, "✓ signed in") {
			t.Fatalf("login = %q, %v", out, err)
		}
		tokPath := tokensFile(env)
		raw, err := os.ReadFile(tokPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		updated := strings.Replace(string(raw), "offline_access read write", strings.Repeat("s", 100)+secret, 1)
		if updated == string(raw) {
			t.Fatalf("scope not found in %s", string(raw))
		}
		if err := os.WriteFile(tokPath, []byte(updated), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		summary := mgr.Status()[0].AuthSummary
		if !strings.HasPrefix(summary, "signed in") {
			t.Fatalf("AuthSummary = %q, want signed in summary", summary)
		}
		if strings.Contains(summary, "oauth-meta-SECRET") {
			t.Errorf("signInSummary leaked clipped secret: %q", summary)
		}
	})
}
