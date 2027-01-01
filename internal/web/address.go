package web

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// DefaultListen is where kode web listens unless the user chose another place.
const DefaultListen = "127.0.0.1:7717"

// Tailscale and other providers give out addresses that are no more reachable from the
// internet than those of a home network.
var sharedAddresses = netip.MustParsePrefix("100.64.0.0/10")

// StaysHere reports whether only this computer reaches listen.
func StaysHere(listen string) bool {
	host, _, _ := net.SplitHostPort(listen)
	ip, _ := netip.ParseAddr(host)
	return host == "localhost" || ip.Unmap().IsLoopback()
}

// OpensHere reports whether only a browser on this computer can open address.
func OpensHere(address string) bool {
	u, err := url.Parse(address)
	return err == nil && StaysHere(net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "80")))
}

// CheckListen refuses an address that the internet can reach. Whoever signs in there acts as
// the user on this machine, and without HTTPS anybody on the way can take the sign-in.
func CheckListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("%q is no address to listen on: one looks like %s", listen, DefaultListen)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("%q has no port that kode could listen on", listen)
	}
	if StaysHere(listen) {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err == nil && (ip.IsPrivate() || sharedAddresses.Contains(ip.Unmap())) {
		return nil
	}
	return fmt.Errorf("kode web does not listen on %s, where the internet may reach it: leave it on %s, put HTTPS in front (Caddy, nginx or a Cloudflare Tunnel) "+
		"and set web.url in ~/.kode/config.yaml to the address that you open", cmp.Or(host, "every address"), DefaultListen)
}

// origin is an address that people open, as a browser names it.
type origin struct{ scheme, host string }

func (o origin) String() string { return o.scheme + "://" + o.host }
func (o origin) secure() bool   { return o.scheme == "https" }

// parseOrigin reads an address that people open. Without HTTPS it has to be a private one.
func parseOrigin(address string) (origin, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return origin{}, fmt.Errorf("%q is no address to open: one looks like https://kode.example.com", address)
	}
	if u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return origin{}, errors.New("the address of kode web has to stand alone, without a path, a password or a question mark")
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if u.Scheme == "http" {
		if err := CheckListen(net.JoinHostPort(host, cmp.Or(port, "80"))); err != nil {
			return origin{}, fmt.Errorf("%s needs https:// , as the internet lies between it and you", address)
		}
	}
	if u.Scheme == "http" && port == "80" || u.Scheme == "https" && port == "443" {
		port = "" // a browser leaves it out
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return origin{u.Scheme, host}, nil
}

// IsPlain reports whether people open address without HTTPS.
func IsPlain(address string) bool {
	o, err := parseOrigin(address)
	return err == nil && !o.secure()
}

// CheckURL refuses a web.url that nobody could open, or that would send the sign-in in the clear.
func CheckURL(address string) error {
	_, err := parseOrigin(address)
	return err
}

// originsOf are the addresses under which a browser reaches listen.
func originsOf(listen string) []origin {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return nil
	}
	names := []string{host}
	if StaysHere(listen) {
		names = []string{"localhost", "127.0.0.1", "::1"}
	}
	var out []origin
	for _, name := range names {
		if o, err := parseOrigin("http://" + net.JoinHostPort(name, port)); err == nil {
			out = append(out, o)
		}
	}
	return out
}
