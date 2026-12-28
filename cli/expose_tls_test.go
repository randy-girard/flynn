package main

import (
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/resourceexpose"
)

// The add-on type says which modes a route to it can have. --auto-tls and a
// certificate ask for terminate without --tls-mode.
func TestExposeTLSModeIsOneOfTheAddon(t *testing.T) {
	both := &plugin.AddonSpec{Type: "mongodb", Expose: &plugin.AddonExpose{TLSModes: []string{"passthrough", "terminate"}, DefaultTLS: "passthrough"}}
	one := &plugin.AddonSpec{Type: "kafka", Expose: &plugin.AddonExpose{TLSModes: []string{"passthrough"}, DefaultTLS: "passthrough"}}
	for _, c := range []struct {
		spec *plugin.AddonSpec
		args []string
		want string // "" is an error
	}{
		{both, nil, "passthrough"},
		{both, []string{"--tls-mode", "terminate"}, "terminate"},
		{both, []string{"--auto-tls"}, "terminate"},
		{both, []string{"-c", "cert", "-k", "key"}, "terminate"},
		{both, []string{"--tls-mode", "off"}, ""},
		{one, nil, "passthrough"},
		{one, []string{"--tls-mode", "terminate"}, ""},
		{one, []string{"--auto-tls"}, ""},
		{one, []string{"-c", "cert", "-k", "key"}, ""},
		{one, []string{"--auto-tls", "--tls-mode", "passthrough"}, ""},
	} {
		args := parseCLI(t, append([]string{"addons:expose", c.spec.Type}, c.args...))
		got, err := exposeTLSMode(c.spec, args)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s %v: %q %v", c.spec.Type, c.args, got, err)
		}
		if err != nil && !strings.Contains(err.Error(), c.spec.Type) {
			t.Errorf("%s %v: %v", c.spec.Type, c.args, err)
		}
	}
}

func TestNoOfficialAddonHasARouteWithoutTLS(t *testing.T) {
	for _, name := range resourceexpose.KnownProviders() {
		a := plugin.OfficialAddon(name)
		if a == nil || a.Expose == nil {
			t.Errorf("%s has no expose", name)
			continue
		}
		if len(a.Expose.TLSModes) == 0 || a.TLSModeAllowed("off") || !a.TLSModeAllowed("passthrough") {
			t.Errorf("%s: %v", a.Type, a.Expose.TLSModes)
		}
		// Postgres and MySQL begin without TLS, a Kafka client goes on to the brokers.
		if want := a.Type == "mongodb" || a.Type == "clickhouse"; a.TLSModeAllowed("terminate") != want {
			t.Errorf("%s: terminate is allowed: %v", a.Type, !want)
		}
	}
}
