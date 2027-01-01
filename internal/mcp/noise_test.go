package mcp_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// A program that is no MCP server holds up the start for seconds, not for the whole
// timeout, unless the user has set one.
func TestAServerThatOnlyPrintsOtherTextIsGivenUpSoon(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		timeout string // as it stands in the configuration
		wait    time.Duration
		want    string
	}{
		"no timeout set": {"", 5 * time.Second, "it prints text that is no MCP message: Listening on 8080 · check its command in ~/.kode/config.yaml; if it only starts slowly, give it a timeout there"},
		"timeout set":    {", timeout: 1m", time.Minute, "it did not answer within 1m0s; it printed other text than MCP messages: Listening on 8080 · check its command in ~/.kode/config.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newValuesFixture(t, "mcp: {servers: {srv: {command: fake"+tc.timeout+"}}}")
			env := f.env
			env.cfg.MCP = f.cfg.MCP
			synctest.Test(t, func(t *testing.T) {
				mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: func(context.Context, mcp.StdioSpec) (io.ReadWriteCloser, error) {
					return &said{strings.NewReader("Listening on 8080\n"), make(chan struct{}), true}, nil
				}})
				start := time.Now()
				if err := mgr.DiscoverStartup(t.Context()); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start); took != tc.wait {
					t.Errorf("the start was held up for %v, want %v", took, tc.wait)
				}
				if notices := strings.Join(mgr.Notices(), "\n"); !strings.HasSuffix(notices, tc.want) {
					t.Errorf("notices = %q, want %q", notices, tc.want)
				}
			})
		})
	}
}
