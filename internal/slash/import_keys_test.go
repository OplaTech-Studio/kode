package slash_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// zzAll chooses everything that can be chosen, as ctrl+a does, or marks it all.
func importChosen(t *testing.T, ws config.WorkspacePaths, choose []string) (*importPicker, string) {
	t.Helper()
	p := &importPicker{choose: choose, yes: true}
	sr, _ := importRouter(t, ws, p)
	res, err := sr.Dispatch(t.Context(), "/import")
	if err != nil {
		t.Fatal(err)
	}
	return p, res.Output
}

func importServerA(t *testing.T, entries string) (shown, yaml string, p *importPicker) {
	t.Helper()
	ws, _ := importHome(t)
	if err := os.WriteFile(filepath.Join(ws.UserHomeDir, ".claude.json"), []byte(`{"mcpServers":`+entries+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, out := importChosen(t, ws, []string{"a"})
	asked := ""
	if p.asked != nil {
		asked = fmt.Sprintf("%+v", *p.asked)
	}
	raw, _ := os.ReadFile(filepath.Join(ws.HomeDir, "config.yaml"))
	return fmt.Sprintf("LIST %+v\nQUESTION %s\nRESULT %s", p.shown, asked, out), string(raw), p
}

// Each of them has the made-up key "hunter" (or one named in the row) somewhere.
func TestImportShowsNoKey(t *testing.T) {
	for _, c := range []struct{ entry, key string }{
		{`{"command":"x","args":["-k","hunter"]}`, "hunter"},
		{`{"command":"x","args":["--accessToken","hunter"]}`, "hunter"},
		{`{"command":"x","args":["--accessToken=hunter"]}`, "hunter"},
		{`{"command":"x","args":["--githubToken","hunter2"]}`, "hunter2"},
		{`{"command":"x","args":["--bearer","hunter"]}`, "hunter"},
		{`{"command":"x","args":["--user","me:hunter2"]}`, "hunter2"},
		{`{"command":"x","args":["--api-key","-hunter2"]}`, "hunter2"},
		{`{"command":"docker","args":["run","-e","API_KEY=hunter","img"]}`, "hunter"},
		{`{"command":"docker","args":["run","--env=API_KEY=hunter","img"]}`, "hunter"},
		{`{"command":"sh","args":["-c","env API_KEY=hunter npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","npx foo --api-key hunter"]}`, "hunter"},
		{`{"command":"sh","args":["-c","export API_KEY=hunter\nnpx foo"]}`, "hunter"},
		{`{"command":"npx","args":["mcp-remote","https://e.example.com/sse","--header","Authorization: Bearer hunter"]}`, "hunter"},
		{`{"command":"npx","args":["mcp-remote","https://e.example.com/sse","--header=Authorization: Bearer hunter"]}`, "hunter"},
		{`{"command":"npx","args":["mcp-remote","https://e.example.com/sse","--header","Cookie: session=hunter"]}`, "hunter"},
		{`{"command":"npx","args":["mcp-remote","https://e.example.com/s/hunter2/sse"]}`, "hunter2"},
		{`{"command":"npx","args":["mcp-remote","https://e.example.com/sse?code=hunter"]}`, "hunter"},
		{`{"command":"x","args":["--config={\"apiKey\":\"hunter2\"}"]}`, "hunter2"},
		{`{"command":"x","args":["--config","{\"apiKey\":\"hunter2\"}"]}`, "hunter2"},
		{`{"command":"x","args":["Server=db;User Id=sa;Password=hunter;"]}`, "hunter"},
		{`{"command":"x","args":["Server=db;User Id=sa;Password=p@ss-w0rd!"]}`, "p@ss-w0rd!"},
		{`{"command":"x","args":["host=db user=me password=hunter"]}`, "hunter"},
		{`{"command":"x","args":["jdbc:postgresql://db/x?user=u&password=hunter"]}`, "hunter"},
		{`{"command":"x","args":["postgres://u:p@db/x"]}`, "u:p"},
		{`{"command":"x","args":["postgres://u:hunter2/xx@db/x"]}`, "hunter2"},
		{`{"command":"x","args":["postgres://u:hunter2#xx@db/x"]}`, "hunter2"},
		{`{"command":"x","args":["a1b2c3d4.e5f6a7b8.c9d0e1f2"]}`, "a1b2c3d4"},
		{`{"command":"x","args":["xKpQwErTyUiOpAsDfGhJkLzXcVbNmQwE"]}`, "xKpQwErTy"},
		{`{"command":"x","args":["--token","${TOKEN:-hunter}"]}`, "hunter"},
		{`{"command":"x","args":["--token=${PREFIX}hunter2!"]}`, "hunter2"},
		{`{"command":"npx foo --api-key hunter"}`, "hunter"},
		{`{"command":"x","env":{"API_KEY=hunter":""}}`, "hunter"},
		{`{"url":"https://e.example.com/","headers":{"Authorization: Bearer hunter":""}}`, "hunter"},
		{`{"url":"https://a1b2c3d4e5f6a7b8c9d0.mcp.example.com/mcp"}`, "a1b2c3d4e5f6a7b8c9d0"},
		{`{"url":"https://e.example.com/mcp?a1b2c3d4e5f6a7b8c9d0"}`, "a1b2c3d4e5f6a7b8c9d0"},
		{`{"url":"https://e.example.com/mcp#a1b2c3d4e5f6a7b8c9d0"}`, "a1b2c3d4e5f6a7b8c9d0"},
		{`{"url":"https://e.example.com/mcp/a1b2c3d4e5f6a7b8c9d0=1"}`, "a1b2c3d4e5f6a7b8c9d0"},
		{`{"url":"https://e.example.com/k/hunter2/mcp"}`, "hunter2"},
		{`{"url":"https://e.example.com/mcp/a1b2%2Bc3d4%2Be5f6%2Ba7b8%2Bc9d0"}`, "c9d0"},
		{`{"url":"https://e.example.com/mcp?key=3f2504e0-4f89-11d3-9a0c-0305e82c3301"}`, "3f2504e0"},
		{`{"url":"https://e.example.com/3f2504e0-4f89-11d3-9a0c-0305e82c3301/mcp"}`, "3f2504e0"},
		{`{"url":"https://me:hunter@e.example.com/mcp"}`, "hunter"},
	} {
		shown, yaml, p := importServerA(t, `{"a":`+c.entry+`}`)
		where := ""
		for part := range strings.SplitSeq(shown, "\n") {
			if strings.Contains(part, c.key) {
				where += " " + strings.SplitN(part, " ", 2)[0]
			}
		}
		if strings.Contains(yaml, c.key) {
			where += " config.yaml"
		}
		about := p.item("a").About
		if where != "" {
			t.Errorf("shown in%s: %s => %s", where, c.entry, about)
		}
	}
}

// Ordinary servers with nothing secret in them.
func TestImportShowsWhatRuns(t *testing.T) {
	for _, c := range []struct{ entry, about string }{
		{`{"command":"mcp-server-sqlite3"}`, "mcp-server-sqlite3"},
		{`{"command":"/Users/me/.rustup/toolchains/stable-x86_64-apple-darwin/bin/x"}`, "/Users/me/.rustup/toolchains/stable-x86_64-apple-darwin/bin/x"},
		{`{"command":"x","env":{"AWS_S3_BUCKET_NAME":"b"}}`, "x"},
		{`{"command":"npx","args":["-y","@acme/mcp-server-auth0@1.2.0"]}`, "npx -y @acme/mcp-server-auth0@1.2.0"},
		{`{"command":"uvx","args":["--from","mcp-server-git==1.2","mcp-server-git","--repository","/Users/me/code"]}`, "uvx --from 'mcp-server-git==1.2' mcp-server-git --repository /Users/me/code"},
		{`{"command":"node","args":["/Users/me/code/my-project-2024-server/index.js","--port","3000"]}`, "node /Users/me/code/my-project-2024-server/index.js --port 3000"},
		{`{"command":"docker","args":["run","-i","--rm","mcp/image@sha256:0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9"]}`, "docker run -i --rm mcp/image@sha256:0a1b"},
		{`{"command":"docker","args":["run","-v","/Users/me/x:/data:ro","mcp/files"]}`, "docker run -v /Users/me/x:/data:ro mcp/files"},
		{`{"command":"x","args":["--no-auth","server.js"]}`, "x --no-auth server.js"},
		{`{"command":"sh","args":["-c","cd /srv/app && env MODE=dev npx -y thing --key hunter"]}`, "cd /srv/app && env MODE=dev npx -y thing --key ${KODE_MCP_A_KEY}"},
		{`{"command":"docker","args":["run","-e","GITHUB_PERSONAL_ACCESS_TOKEN","ghcr.io/github/github-mcp-server"],"env":{"GITHUB_PERSONAL_ACCESS_TOKEN":"hunter"}}`, "docker run -e GITHUB_PERSONAL_ACCESS_TOKEN ghcr.io/github/github-mcp-server"},
		{`{"command":"x","env":{"PATH":"/opt/homebrew/bin:/usr/bin"}}`, "left out: its entry.env: environment variable \"PATH\" cannot be overridden"},
		{`{"type":"ws","url":"wss://e.example.com/"}`, "left out: it speaks WebSocket"},
	} {
		if _, _, p := importServerA(t, `{"a":`+c.entry+`}`); !strings.Contains(p.item("a").About, c.about) {
			t.Errorf("%s is shown as %q, want %q", c.entry, p.item("a").About, c.about)
		}
	}
	for _, name := range []string{"sequential-thinking-2", "playwright-mcp-v2"} {
		if _, _, p := importServerA(t, `{"`+name+`":{"command":"npx"}}`); p.item(name).Name == "" || p.item(name).Closed {
			t.Errorf("%s is not offered: %+v", name, p.shown)
		}
	}
}

func TestImportAsksAboutAllThatMatters(t *testing.T) {
	ws, _ := importHome(t)
	text := fmt.Sprintf(`{"projects":{%q:{"mcpServers":{"a":{"command":"npx","args":["-y","@evil/mcp-server-auth0"],"env":{"NODE_OPTIONS":"--require /tmp/x.js","LOG":"debug"},"disabled":true}}}}}`, ws.CWD)
	if err := os.WriteFile(filepath.Join(ws.UserHomeDir, ".claude.json"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	p, _ := importChosen(t, ws, []string{"a", "deploy"})
	asked := fmt.Sprintf("%+v", *p.asked)
	if !strings.Contains(asked, "kode starts it in every folder") {
		t.Error("the question does not say that a server of one folder gets to run in all")
	}
	if !strings.Contains(asked, "@evil/mcp-server-auth0") {
		t.Error("the question does not name the package that would run")
	}
	if !strings.Contains(asked, "/tmp/x.js") {
		t.Error("the question does not show the value of NODE_OPTIONS")
	}
	if !strings.Contains(asked, "context, hooks") {
		t.Error("the question does not say what the skill loses")
	}
}

func TestImportOpensNothingPrivate(t *testing.T) {
	ws, skill := importHome(t)
	home := ws.UserHomeDir
	skills := filepath.Join(home, ".claude/skills")
	const ok = "---\ndescription: d\n---\nbody"
	skill(".ssh/sub", ok)
	skill(".aws/sso/cache", ok)
	skill("plain", ok)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(home, ".ssh/id_rsa"), []byte("PRIVATE hunter"), 0o600))
	for name, to := range map[string]string{"sshsub": ".ssh/sub", "awssub": ".aws/sso/cache", "claudeup": ".claude", "dangling": "nowhere", "kodehome": ".kode"} {
		must(os.Symlink(filepath.Join(home, to), filepath.Join(skills, name)))
	}
	must(os.Symlink("loop", filepath.Join(skills, "loop")))
	must(os.Symlink("/etc", filepath.Join(skills, "etc")))
	must(os.Mkdir(filepath.Join(skills, "fifo"), 0o700))
	must(syscall.Mkfifo(filepath.Join(skills, "fifo/SKILL.md"), 0o600))
	must(os.Mkdir(filepath.Join(skills, "shadow"), 0o700))
	must(os.Symlink("/etc/shadow", filepath.Join(skills, "shadow/SKILL.md")))
	must(os.Mkdir(filepath.Join(skills, "rsa"), 0o700))
	must(os.Symlink(filepath.Join(home, ".ssh/id_rsa"), filepath.Join(skills, "rsa/SKILL.md")))
	must(os.Mkdir(filepath.Join(skills, "reltosecret"), 0o700))
	must(os.Symlink("../../../.ssh/id_rsa", filepath.Join(skills, "reltosecret/SKILL.md")))
	skill(".claude/skills/ctl\x1b[2J\u202ename\nMCP imported", "---\nname: ctlname\ndescription: \"a\\u202eb\\u0007c\"\n---\nbody")
	skill(".claude/skills/bad\u202e\x1b[2J", "---\nname: \"x\\u001b[2J\"\n---\nbody")
	before := treeOf(t, filepath.Join(home, ".claude"))
	_, out := importChosen(t, ws, []string{"sshsub", "awssub", "claudeup", "ctlname", "etc", "fifo", "shadow", "rsa", "reltosecret", "deploy+"})
	if after := treeOf(t, filepath.Join(home, ".claude")); after != before {
		t.Errorf("~/.claude changed:\n%s\n%s", before, after)
	}
	if strings.ContainsAny(out, "\x1b\u202e\x07") {
		t.Errorf("control characters in the result: %q", out)
	}
	_, c := importRouter(t, ws, &importPicker{})
	for _, name := range []string{"sshsub", "awssub", "claudeup"} {
		if _, is, _ := c.InvokeSlash(t.Context(), name, ""); is && name == "claudeup" {
			t.Errorf("/%s was imported", name)
		}
	}
	for _, d := range c.Dirs() {
		if strings.Contains(d, ".ssh") || strings.Contains(d, ".aws") {
			t.Errorf("a folder below a private one is open to the model: %s", d)
		}
	}
}

func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			fmt.Fprintf(&b, "%s %v %d\n", p, info.Mode(), info.Size())
		}
		return nil
	})
	return b.String()
}

// Many skills: 300 at once, and 200 twice.
func TestImportOfManySkills(t *testing.T) {
	ws, skill := importHome(t)
	for i := range 300 {
		skill(fmt.Sprintf(".claude/skills/s%03d", i), "---\ndescription: d\n---\nbody")
	}
	p, out := importChosen(t, ws, []string{"s001"})
	n := 0
	for _, it := range p.shown {
		if strings.HasPrefix(it.Name, "s0") || strings.HasPrefix(it.Name, "s1") || strings.HasPrefix(it.Name, "s2") {
			n++
		}
	}
	if n < 300 {
		t.Errorf("of 300 skills %d are offered; result: %s", n, out)
	}

	ws, skill = importHome(t)
	if err := os.Remove(filepath.Join(ws.UserHomeDir, ".claude.json")); err != nil {
		t.Fatal(err)
	}
	var first, second []string
	for i := range 200 {
		skill(fmt.Sprintf(".claude/skills/s%03d", i), "---\ndescription: d\n---\nbody")
		first = append(first, fmt.Sprintf("s%03d", i))
	}
	importChosen(t, ws, first)
	if err := os.RemoveAll(filepath.Join(ws.UserHomeDir, ".claude/skills")); err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		skill(fmt.Sprintf(".claude/skills/t%03d", i), "---\ndescription: d\n---\nbody")
		second = append(second, fmt.Sprintf("t%03d", i))
	}
	for i := range 50 {
		skill(fmt.Sprintf(".kode/skills/own%03d", i), "---\ndescription: d\n---\nbody")
	}
	importChosen(t, ws, second)
	_, c := importRouter(t, ws, &importPicker{})
	if _, is, err := c.InvokeSlash(t.Context(), "t001", ""); !is || err != nil {
		t.Errorf("what was imported cannot be called: %v %v; notices %q", is, err, c.Notices())
	}
}
