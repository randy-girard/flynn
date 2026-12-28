// Package publicaddr tells the public internet from everything else. Flynn uses it where it
// connects to an address that a tenant chose: a private address, one of the cluster or the
// metadata service of a cloud answers a host or a system job, and not the tenant.
//
// A check of the name alone is not enough: a public name can point to a private address, now
// or later. Is belongs where the connection is made, on the address that DNS gave.
package publicaddr

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// notPublic are the special ranges that package netip has no question for.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),    // CGNAT; the overlay of Flynn is in it
	netip.MustParsePrefix("168.63.129.16/32"), // the host agent of Azure
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), // 6to4 relays
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),        // an IPv4 address, written the old way
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 maps to IPv4, including private ranges
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"), // Teredo, with an IPv4 address in it
	netip.MustParsePrefix("2002::/16"), // 6to4, with an IPv4 address in it
	netip.MustParsePrefix("fec0::/10"),
}

// Is reports whether a is an address of the public internet.
func Is(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Host checks the host of a URL: a public address, or a full name that is not one of the
// internal ones. It returns the host in lower case without the last dot, and the address when
// it is one. It does not ask DNS.
func Host(raw string) (string, netip.Addr, error) {
	host := strings.TrimSuffix(strings.ToLower(raw), ".")
	if host == "" {
		return "", netip.Addr{}, errors.New("URL has no host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !Is(ip) {
			return "", netip.Addr{}, fmt.Errorf("address %s is not public", ip)
		}
		return host, ip.Unmap(), nil
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", netip.Addr{}, fmt.Errorf("bad host name %q", raw)
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", netip.Addr{}, fmt.Errorf("bad host name %q", raw)
			}
		}
	}
	if !strings.Contains(host, ".") {
		return "", netip.Addr{}, fmt.Errorf("host %q is not a fully qualified name", raw)
	}
	for _, suffix := range []string{"discoverd", "localhost", "local", "internal"} {
		if strings.HasSuffix(host, "."+suffix) {
			return "", netip.Addr{}, fmt.Errorf("host %q is internal", raw)
		}
	}
	return host, netip.Addr{}, nil
}
