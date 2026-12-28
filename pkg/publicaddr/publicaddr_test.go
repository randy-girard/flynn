package publicaddr

import (
	"net/netip"
	"strings"
	"testing"
)

func TestIs(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":              true,
		"203.0.114.1":          true,
		"::ffff:8.8.8.8":       true,
		"2606:4700::1111":      true,
		"127.0.0.1":            false,
		"127.8.9.10":           false,
		"0.0.0.0":              false,
		"0.1.2.3":              false,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.57.20":        false,
		"100.64.0.1":           false, // the overlay of a cluster
		"100.100.0.5":          false,
		"100.100.100.200":      false, // metadata of Alibaba Cloud
		"100.127.255.255":      false,
		"169.254.169.254":      false, // metadata of most clouds
		"168.63.129.16":        false, // the host agent of Azure
		"192.0.0.192":          false, // metadata of Oracle Cloud
		"192.88.99.1":          false,
		"198.18.0.1":           false,
		"224.0.0.1":            false,
		"240.0.0.1":            false,
		"255.255.255.255":      false,
		"::1":                  false,
		"::":                   false,
		"::ffff:127.0.0.1":     false,
		"::ffff:10.0.0.1":      false,
		"::127.0.0.1":          false,
		"fd00:ec2::254":        false,
		"fe80::1":              false,
		"fec0::1":              false,
		"ff02::1":              false,
		"64:ff9b::a00:1":       false,
		"64:ff9b:1::1":         false,
		"2002:a00:1::":         false, // 6to4 of 10.0.0.1
		"2001:0:4136:e378::1":  false, // Teredo
		"fe80::1%eth0":         false,
		"2606:4700::1111%eth0": true,
	} {
		if got := Is(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Is(%s) = %v, want %v", addr, got, want)
		}
	}
	if Is(netip.Addr{}) {
		t.Error("no address is public")
	}
}

func TestHost(t *testing.T) {
	for raw, want := range map[string]string{
		"logs.example.com":           "",
		"Logs.Example.COM.":          "",
		"8.8.8.8":                    "",
		"2606:4700::1111":            "",
		"":                           "no host",
		".":                          "no host",
		"10.0.0.1":                   "not public",
		"169.254.169.254":            "not public",
		"::1":                        "not public",
		"localhost":                  "not a fully qualified name",
		"node1":                      "not a fully qualified name",
		"a.localhost":                "internal",
		"controller.discoverd":       "internal",
		"leader.postgres.discoverd.": "internal",
		"printer.local":              "internal",
		"metadata.google.internal":   "internal",
		"a..example.com":             "bad host name",
		"-a.example.com":             "bad host name",
		"a_b.example.com":            "bad host name",
		"a.example.com\n":            "bad host name",
	} {
		host, ip, err := Host(raw)
		if want != "" {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Host(%q) = %v, want an error with %q", raw, err, want)
			}
			continue
		}
		if err != nil {
			t.Errorf("Host(%q): %v", raw, err)
			continue
		}
		if _, perr := netip.ParseAddr(raw); (perr == nil) != ip.IsValid() {
			t.Errorf("Host(%q) = the address %v", raw, ip)
		}
		if host != strings.ToLower(strings.TrimSuffix(raw, ".")) {
			t.Errorf("Host(%q) = %q", raw, host)
		}
	}
}
