package browser

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// A local server often listens on one address family only, while localhost
// names both. The proxy tries each, under the same guard as before.
func TestEgressProxyReachesLocalhostOnEitherLoopbackAddress(t *testing.T) {
	t.Parallel()
	v4, v6 := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")
	for _, tc := range []struct {
		name      string
		host      string
		resolves  []netip.Addr
		listening string
		allowed   bool // loopback targets are permitted
		reached   bool
	}{
		{"IPv4 server, IPv6 named first", "localhost", []netip.Addr{v6, v4}, "127.0.0.1", true, true},
		{"IPv6 server, IPv4 named first", "localhost", []netip.Addr{v4, v6}, "::1", true, true},
		{"subdomain of localhost", "app.localhost", []netip.Addr{v6, v4}, "127.0.0.1", true, true},
		{"loopback not permitted", "localhost", []netip.Addr{v6, v4}, "127.0.0.1", false, false},
		{"an address is not swapped for another", "127.0.0.1", nil, "::1", true, false},
		{"a public name is not sent to loopback", "site.example", []netip.Addr{netip.MustParseAddr("93.184.216.34")}, "127.0.0.1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := httpclient.NewWebClient(httpclient.WebOptions{
				AllowLoopback: tc.allowed,
				LookupAddr:    func(context.Context, string) ([]netip.Addr, error) { return tc.resolves, nil },
				DialContext: func(_ context.Context, _, ipPort string) (net.Conn, error) {
					if ipPort != net.JoinHostPort(tc.listening, "3000") {
						return nil, errors.New("connection refused")
					}
					near, far := net.Pipe()
					t.Cleanup(func() { _ = far.Close() })
					return near, nil
				},
			})
			p, err := startEgressProxy(context.Background(), client, func(string) error { return nil }, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()

			conn, err := p.dial(tc.host, net.JoinHostPort(tc.host, "3000"))
			if (err == nil) != tc.reached {
				t.Fatalf("dial %s: err = %v, want reached = %v", tc.host, err, tc.reached)
			}
			if conn != nil {
				p.closeUpstream(conn)
			}
		})
	}
}
