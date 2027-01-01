package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// inQuestion is what the question would show of a server.
func inQuestion(s ForeignServer) string {
	if s.Why != "" {
		return "LEFT OUT: " + s.Why
	}
	env, headers := s.Shown()
	return strings.TrimSpace(fmt.Sprintf("%s %s %s env=%q headers=%q", s.Entry.Command, strings.Join(s.Entry.Args, " "), s.Entry.URL, env, headers))
}

func TestNoShapeOfAKeyIsShown(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ entry, key string }{
		// name=value whose value ends in = or :
		{`{"command":"x","args":["--token=aHVudGVyMg=="]}`, "aHVudGVyMg"},
		{`{"command":"docker","args":["run","-e","API_KEY=aHVudGVyMg==","mcp/x"]}`, "aHVudGVyMg"},
		{`{"command":"env","args":["API_KEY=aHVudGVyMg==","npx","-y","foo"]}`, "aHVudGVyMg"},
		{`{"command":"x","args":["--api-key=Zk3x_9QwLr-t7Bv2nXp_Ys4Kd8Fh-Jm1cRu6Ge_Ta0="]}`, "Zk3x_9QwLr"},
		{`{"command":"x","args":["--password=hunter=two"]}`, "hunter"},
		{`{"command":"x","args":["--user=hunter2:"]}`, "hunter2"},
		{`{"command":"x","args":["--api-key=hunter2:"]}`, "hunter2"},
		// a short flag with its value attached
		{`{"command":"mysql","args":["-uroot","-phunter2","db"]}`, "hunter2"},
		{`{"command":"sshpass","args":["-phunter2","ssh","me@host"]}`, "hunter2"},
		// several words
		{`{"command":"x","args":["--password","open hunter main server 2024"]}`, "main server 2024"},
		{`{"command":"sh","args":["-c","PASS='my hunter key' npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","PASS=my\\ hunter\\ key npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","npx foo --password 'a; hunter b'"]}`, "hunter"},
		{`{"command":"sh","args":["-c","TOKEN=$(echo hunter) npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","echo hunter|npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","echo hunter | npx foo --stdin"]}`, "hunter"},
		{`{"command":"sh","args":["-c","npx foo <<<hunter >/tmp/log 2>&1"]}`, "hunter"},
		{`{"command":"sh","args":["-c","export TOKEN=hunter;npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","export TOKEN=\"hunter\"&&npx foo"]}`, "hunter"},
		{`{"command":"sh","args":["-c","curl -H 'X-Api-Key: hunter' https://e.example.com/x"]}`, "hunter"},
		{`{"command":"sh","args":["-c","curl -H X-Api-Key:hunter -uhunter2 https://e.example.com/x"]}`, "hunter"},
		{`{"command":"cmd","args":["/c","set TOKEN=hunter&& npx foo"]}`, "hunter"},
		{`{"command":"cmd","args":["/c","npx -y foo --key hunter"]}`, "hunter"},
		// harmless shapes
		{`{"command":"x","env":{"ORACLE_CONNECT":"scott/hunter2"}}`, "hunter2"},
		{`{"command":"sql","args":["scott/hunter2"]}`, "hunter2"},
		{`{"command":"x","env":{"MYSQL_PW":"12345"}}`, "12345"},
		{`{"command":"x","env":{"PASSCODE":"1234"}}`, "1234"},
		{`{"command":"x","args":["--config","{\"pin\": 1234, \"key\": \"abc/hunter2\"}"]}`, "hunter2"},
		{`{"url":"https://3f2504e0-4f89-11d3-9a0c-0305e82c3301.mcp.example.com/mcp"}`, "3f2504e0"},
		{`{"url":"https://a1b2c3d4e5f6.ngrok.app/mcp"}`, "a1b2c3d4e5f6"},
		{`{"command":"npx","args":["-y","foo","hunter"]}`, "hunter"},
		{`{"command":"x","args":["Bearer","hunter"]}`, "hunter"},
		{`{"command":"x","args":["--header","Authorization:Bearer hunter"]}`, "hunter"},
		{`{"command":"x","args":["--header","Authorization: hunter"]}`, "hunter"},
		{`{"command":"x","args":["--header","X-Key:hunter"]}`, "hunter"},
		{`{"url":"https://e.example.com/","headers":{"X-Team":"scott/hunter2"}}`, "hunter2"},
	} {
		s, y, _, _, err := importAndLoad(t, `{"mcpServers":{"a":`+c.entry+`}}`, "")
		if err != nil {
			t.Errorf("load: %v", err)
		}
		shown := inQuestion(s[0])
		if strings.Contains(shown, c.key) || strings.Contains(y, c.key) {
			t.Errorf("shown %v, in config.yaml %v: %s => %s", strings.Contains(shown, c.key), strings.Contains(y, c.key), c.entry, shown)
		}
	}
}

// Entries as the READMEs of much used servers have them.
func TestWhatRunsIsShown(t *testing.T) {
	t.Parallel()
	there := filepath.Join(t.TempDir(), "Google Drive", "My Notes")
	if err := os.MkdirAll(there, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, entry, see string }{
		{"filesystem", `{"command":"npx","args":["-y","@modelcontextprotocol/server-filesystem","/Users/me/Desktop","/path/to/other/allowed/dir"]}`, "server-filesystem /Users/me/Desktop /path"},
		{"filesystem-space", `{"command":"npx","args":["-y","@modelcontextprotocol/server-filesystem","` + there + `"]}`, "Google Drive/My Notes"},
		{"filesystem-docker", `{"command":"docker","args":["run","-i","--rm","--mount","type=bind,src=/Users/me/Desktop,dst=/projects/Desktop","mcp/filesystem","/projects"]}`, "/Users/me/Desktop"},
		{"fetch-uvx", `{"command":"uvx","args":["mcp-server-fetch"]}`, "mcp-server-fetch"},
		{"fetch-python", `{"command":"python","args":["-m","mcp_server_fetch"]}`, "mcp_server_fetch"},
		{"git-python", `{"command":"python","args":["-m","mcp_server_git","--repository","path/to/git/repo"]}`, "mcp_server_git"},
		{"time", `{"command":"uvx","args":["mcp-server-time","--local-timezone=America/New_York"]}`, "mcp-server-time"},
		{"memory", `{"command":"npx","args":["-y","@modelcontextprotocol/server-memory"],"env":{"MEMORY_FILE_PATH":"/path/to/custom/memory.jsonl"}}`, "server-memory"},
		{"memory-docker", `{"command":"docker","args":["run","-i","-v","claude-memory:/app/dist","--rm","mcp/memory"]}`, "mcp/memory"},
		{"github-docker", `{"command":"docker","args":["run","-i","--rm","-e","GITHUB_PERSONAL_ACCESS_TOKEN","ghcr.io/github/github-mcp-server"],"env":{"GITHUB_PERSONAL_ACCESS_TOKEN":"${input:github_token}"}}`, "ghcr.io/github/github-mcp-server"},
		{"github-remote", `{"type":"http","url":"https://api.githubcopilot.com/mcp/","headers":{"Authorization":"Bearer hunter"}}`, "https://api.githubcopilot.com/mcp/"},
		{"playwright", `{"command":"npx","args":["@playwright/mcp@latest"]}`, "@playwright/mcp@latest"},
		{"playwright-flags", `{"command":"npx","args":["@playwright/mcp@latest","--browser","chrome","--viewport-size","1280,720"]}`, "@playwright/mcp@latest"},
		{"context7", `{"command":"npx","args":["-y","@upstash/context7-mcp","--api-key","hunter"]}`, "@upstash/context7-mcp"},
		{"puppeteer", `{"command":"npx","args":["-y","@modelcontextprotocol/server-puppeteer"]}`, "server-puppeteer"},
		{"postgres", `{"command":"npx","args":["-y","@modelcontextprotocol/server-postgres","postgresql://localhost/mydb"]}`, "server-postgres postgresql://localhost/"},
		{"postgres-mcp", `{"command":"uvx","args":["postgres-mcp","--access-mode=unrestricted"],"env":{"DATABASE_URI":"postgresql://u:hunter@localhost:5432/db"}}`, "postgres-mcp"},
		{"notion", `{"command":"npx","args":["-y","@notionhq/notion-mcp-server"],"env":{"OPENAPI_MCP_HEADERS":"{\"Authorization\": \"Bearer ntn_hunter\", \"Notion-Version\": \"2022-06-28\" }"}}`, "@notionhq/notion-mcp-server"},
		{"serena", `{"command":"uvx","args":["--from","git+https://github.com/oraios/serena","serena","start-mcp-server","--context","ide-assistant"]}`, "github.com/oraios/serena"},
		{"serena-tag", `{"command":"uvx","args":["--from","git+https://github.com/oraios/serena@v0.1.4","serena","start-mcp-server"]}`, "github.com/oraios/serena"},
		{"github-npx", `{"command":"npx","args":["-y","github:owner/some-mcp"]}`, "owner/some-mcp"},
		{"taskmaster", `{"command":"npx","args":["-y","--package=task-master-ai","task-master-ai"],"env":{"ANTHROPIC_API_KEY":"hunter"}}`, "--package=task-master-ai"},
		{"mcp-remote-header", `{"command":"npx","args":["mcp-remote","https://remote.mcp.server/sse","--header","Authorization:${AUTH_HEADER}"],"env":{"AUTH_HEADER":"Bearer hunter"}}`, "mcp-remote https://remote.mcp.server/sse"},
		{"mcp-remote-header2", `{"command":"npx","args":["mcp-remote","https://remote.mcp.server/sse","--header","Authorization: Bearer ${AUTH_TOKEN}"],"env":{"AUTH_TOKEN":"hunter"}}`, "mcp-remote https://remote.mcp.server/sse"},
		{"home-variable", `{"command":"node","args":["${HOME}/code/server/index.js"]}`, "${HOME}/code/server/index.js"},
		{"home-volume", `{"command":"docker","args":["run","-v","${HOME}/.aws:/root/.aws:ro","mcp/aws"]}`, "${HOME}/.aws"},
		{"linear", `{"command":"npx","args":["-y","mcp-remote","https://mcp.linear.app/mcp"]}`, "mcp-remote https://mcp.linear.app/mcp"},
		{"atlassian", `{"command":"npx","args":["-y","mcp-remote@latest","https://mcp.atlassian.com/v1/mcp"]}`, "https://mcp.atlassian.com/v1/mcp"},
		{"supabase", `{"type":"http","url":"https://mcp.supabase.com/mcp?project_ref=abcdefghijklmnopqrst&read_only=true"}`, "read_only=true"},
		{"figma", `{"type":"http","url":"http://127.0.0.1:3845/mcp"}`, "http://127.0.0.1:3845/mcp"},
		{"sentry", `{"type":"http","url":"https://mcp.sentry.dev/mcp"}`, "https://mcp.sentry.dev/mcp"},
		{"tavily", `{"command":"npx","args":["-y","mcp-remote","https://mcp.tavily.com/mcp/?tavilyApiKey=hunter"]}`, "https://mcp.tavily.com/mcp/"},
		{"firecrawl", `{"command":"npx","args":["-y","firecrawl-mcp"],"env":{"FIRECRAWL_API_KEY":"fc-hunter"}}`, "firecrawl-mcp"},
		{"brave", `{"command":"npx","args":["-y","@brave/brave-search-mcp-server","--transport","stdio"],"env":{"BRAVE_API_KEY":"hunter"}}`, "--transport stdio"},
		{"chrome-devtools", `{"command":"npx","args":["-y","chrome-devtools-mcp@latest","--browser-url=http://127.0.0.1:9222"]}`, "--browser-url=http://127.0.0.1:9222"},
		{"awslabs", `{"command":"uvx","args":["awslabs.aws-documentation-mcp-server@latest"],"env":{"FASTMCP_LOG_LEVEL":"ERROR","AWS_DOCUMENTATION_PARTITION":"aws"}}`, "awslabs.aws-documentation-mcp-server@latest"},
		{"uv-directory", `{"command":"uv","args":["--directory","/ABSOLUTE/PATH/TO/weather","run","weather.py"]}`, "run weather.py"},
		{"uv-run-with", `{"command":"uv","args":["run","--with","mcp[cli]","mcp","run","/path/server.py"]}`, "--with mcp[cli] mcp run /path/server.py"},
		{"codex", `{"command":"codex","args":["mcp-server"]}`, "codex mcp-server"},
		{"xcode", `{"command":"xcrun","args":["mcpbridge"]}`, "xcrun mcpbridge"},
		{"dart", `{"command":"dart","args":["mcp-server"]}`, "dart mcp-server"},
		{"docker-gateway", `{"command":"docker","args":["mcp","gateway","run"]}`, "docker mcp gateway run"},
		{"desktop-commander", `{"command":"npx","args":["-y","@wonderwhy-er/desktop-commander@latest"]}`, "desktop-commander@latest"},
		{"supergateway", `{"command":"npx","args":["-y","supergateway","--stdio","npx -y @modelcontextprotocol/server-filesystem /tmp"]}`, "--stdio npx -y @modelcontextprotocol/server-filesystem"},
		{"smithery", `{"command":"npx","args":["-y","@smithery/cli@latest","run","@smithery-ai/server-sequential-thinking","--key","3f2504e0-4f89-11d3-9a0c-0305e82c3301","--profile","odd-fish-abc123"]}`, "run @smithery-ai/server-sequential-thinking"},
		{"jetbrains", `{"command":"` + there + `","args":["-classpath","` + there + `","com.intellij.mcpserver.stdio.McpStdioRunnerKt"]}`, "Google Drive/My Notes -classpath"},
	} {
		s, _, _, _, err := importAndLoad(t, `{"mcpServers":{"a":`+c.entry+`}}`, "")
		if err != nil {
			t.Errorf("%s load: %v", c.name, err)
		}
		shown := inQuestion(s[0])
		if !strings.Contains(shown, c.see) {
			t.Errorf("%s => %s", c.name, shown)
		}
	}
}

func TestTheArgumentsArriveAsTheyWere(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--header", "Authorization: ${UNSET:-Bearer abc}"},
		{"--name", "${UNSET:-two words}"},
		{"-c", "a  b\t c;  d&&e |f\n g  "},
		{"-c", "PASS=\"a b\" npx 'x y' \"\" '' \"'\" ; "},
		{`""`, `"`, `"'"`, `'a'b'`, " ", "  x  ", "\n"},
		{"--a=b=c=d", "--a==", "=", "==x", "a:b:c", "--x=:", ":"},
		{"https://e.example.com//a//b?x&y=&=z&&a=b=c#f#g?h", "https://e.example.com?", "https://e.example.com/#", "https:///x", "x://"},
		{"https://${UNSET:-a/b?c#d}/x?y=${UNSET:-q&r}#${UNSET:-s}"},
		{"https://[::1]:80/a", "https://e.example.com:80/%2F%20?a=%26"},
		{"KODE_MCP_A_ARG", "${KODE_MCP_A_ARG}"},
		{"first!", "${KODE_MCP_A_ARG:-}"},
		{"a${b}c$", "$${X}", "${X}${X}"},
	} {
		raw := make([]string, len(args))
		for i, a := range args {
			raw[i] = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`, "\n", `\n`).Replace(a)
		}
		entry := `{"command":"x","args":["` + strings.Join(raw, `","`) + `"]}`
		s, _, e, cfg, err := importAndLoad(t, `{"mcpServers":{"a":`+entry+`}}`, "")
		if err != nil {
			t.Errorf("%q: %v", args, err)
			continue
		}
		if s[0].Why != "" {
			continue // what cannot be taken as it is is left out
		}
		// What it was there: the same text with its variables filled in.
		there := MCPConfig{Servers: map[string]MCPServerConfig{"a": {Command: "x", Args: args}}}
		resolveMCPConfigSecrets(&there, func(string) (string, bool) { return "", false }, true)
		want, got := there.Servers["a"].Filled().Args, cfg.MCP.Servers["a"].Filled().Args
		if !slices.Equal(got, want) {
			t.Errorf("\n got %q\nwant %q\n%s", got, want, e)
		}
	}
}

func TestNoServerVanishesWithItsName(t *testing.T) {
	t.Parallel()
	s, y, _, cfg, err := importAndLoad(t, `{"mcpServers":{"123":{"command":"x"},"yes":{"command":"x"},"null":{"command":"x"},"1e3":{"command":"x"},"0x1F":{"command":"x"},"my_server":{"command":"one"},"my server":{"command":"two"},"- a":{"command":"x"},"2020-01-01":{"command":"x"}}}`, "")
	if err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	for _, one := range s {
		if _, is := cfg.MCP.Servers[one.Name]; !is && one.Why == "" {
			t.Errorf("%q is not there: %s", one.Name, y)
		}
	}
	if len(s) != 9 {
		t.Errorf("of 9 servers %d are listed, and nothing says which is missing", len(s))
	}
}
