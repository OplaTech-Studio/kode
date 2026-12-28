package httpclient_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

func TestIsLoopbackHostRecognisesLocalNamesAndLiterals(t *testing.T) {
	t.Parallel()

	for host, want := range map[string]bool{
		"localhost":             true,
		"api.localhost":         true,
		"LOCALHOST.":            true,
		"127.0.0.1":             true,
		"::1":                   true,
		"[::1]":                 false,
		"::ffff:127.0.0.1":      false,
		"fe80::1%lo0":           false,
		"example.com":           false,
		"localhost.example.com": false,
	} {
		if got := httpclient.IsLoopbackHost(host); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestParseWebTargetURLAppliesSchemeAndAddressRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                   string
		raw                    string
		allowLoopback, private bool
		wantErr                error
	}{
		{"public https", "https://93.184.216.34/page", false, false, nil},
		{"loopback http allowed", "http://127.0.0.1:8080/", true, false, nil},
		{"loopback http refused", "http://127.0.0.1:8080/", false, false, httpclient.ErrDisallowedAddress},
		{"plain http to a name", "http://example.com/", true, false, httpclient.ErrDisallowedScheme},
		{"private https refused", "https://10.0.0.4/", false, false, httpclient.ErrDisallowedAddress},
		{"private https allowed", "https://10.0.0.4/", false, true, nil},
		{"mapped ipv6 refused", "https://[::ffff:127.0.0.1]/", true, true, httpclient.ErrDisallowedAddress},
		{"ftp scheme", "ftp://93.184.216.34/file", false, false, httpclient.ErrDisallowedScheme},
		{"credentials", "https://user:pass@93.184.216.34/", false, false, httpclient.ErrCredentialsInURL},
		{"relative path", "/local/file", false, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := httpclient.ParseWebTargetURL(tt.raw, tt.allowLoopback, tt.private)
			if tt.wantErr == nil && tt.raw == "/local/file" {
				if err == nil {
					t.Fatal("relative path accepted, want a missing host error")
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ParseWebTargetURL(%q) error = %v, want %v", tt.raw, err, tt.wantErr)
			}
		})
	}
}

func TestValidateWebTargetURLResolvesWithTheGivenLookup(t *testing.T) {
	t.Parallel()

	lookupErr := errors.New("resolver unavailable")
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "public.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "private.test":
			return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
		case "empty.test":
			return nil, nil
		default:
			return nil, lookupErr
		}
	}
	tests := []struct {
		name     string
		raw      string
		loopback bool
		private  bool
		wantErr  error
	}{
		{"public address", "https://public.test/doc", false, false, nil},
		{"private address refused", "https://private.test/doc", false, false, httpclient.ErrDisallowedAddress},
		{"private address permitted", "https://private.test/doc", false, true, nil},
		{"empty answer refused", "https://empty.test/", false, false, httpclient.ErrDisallowedAddress},
		{"resolver error returned", "https://fail.test/", false, false, lookupErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, err := httpclient.ValidateWebTargetURL(context.Background(), tt.raw, tt.loopback, tt.private, lookup)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidateWebTargetURL(%q) error = %v, want %v", tt.raw, err, tt.wantErr)
			}
			if err == nil && u.Hostname() == "" {
				t.Fatalf("returned URL %v has no host", u)
			}
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := httpclient.ValidateWebTargetURL(ctx, "https://public.test/", false, false, lookup); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled request error = %v, want context.Canceled", err)
	}
	if _, err := httpclient.ValidateWebTargetURL(context.Background(), " ", false, false, lookup); err == nil {
		t.Errorf("blank URL accepted")
	}
}

func TestDialGuardedUsesCheckedPinnedAddresses(t *testing.T) {
	t.Parallel()

	var dialed []string
	dial := func(_ context.Context, network, ipPort string) (net.Conn, error) {
		dialed = append(dialed, network+" "+ipPort)
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	}
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "public.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "localhost", "loop.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "private.test":
			return []netip.Addr{netip.MustParseAddr("10.0.0.9")}, nil
		default:
			return nil, errors.New("unknown host")
		}
	}
	client := httpclient.NewWebClient(httpclient.WebOptions{LookupAddr: lookup, DialContext: dial})
	conn, err := client.DialGuarded(context.Background(), "public.test:443")
	if err != nil {
		t.Fatalf("DialGuarded public: %v", err)
	}
	_ = conn.Close()
	if len(dialed) != 1 || dialed[0] != "tcp 93.184.216.34:443" {
		t.Fatalf("dialed = %v, want the checked public IP", dialed)
	}

	for _, addr := range []string{"public.test", "localhost:80", "loop.test:80", "private.test:443"} {
		if c, err := client.DialGuarded(context.Background(), addr); err == nil {
			_ = c.Close()
			t.Errorf("DialGuarded(%q) succeeded without permission", addr)
		}
	}
	if len(dialed) != 1 {
		t.Errorf("refused targets reached the dialer: %v", dialed)
	}

	permitted := httpclient.NewWebClient(httpclient.WebOptions{AllowLoopback: true, AllowPrivate: true, LookupAddr: lookup, DialContext: dial})
	for _, addr := range []string{"localhost:80", "private.test:443"} {
		c, err := permitted.DialGuarded(context.Background(), addr)
		if err != nil {
			t.Errorf("permitted DialGuarded(%q): %v", addr, err)
			continue
		}
		_ = c.Close()
	}
	if got := strings.Join(dialed, ", "); !strings.Contains(got, "127.0.0.1:80") || !strings.Contains(got, "10.0.0.9:443") {
		t.Errorf("permitted dials = %v", dialed)
	}
}
