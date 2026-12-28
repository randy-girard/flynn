package main

import (
	"testing"

	router "github.com/randy-girard/flynn/router/types"
)

// EDGE-150: such a route refuses all connections, and the list said "auto" or "terminate".
func TestTCPRouteTLSStatus(t *testing.T) {
	domain, cert := "db.example.com", &router.Certificate{Cert: "c", Key: "k"}
	for want, r := range map[string]*router.Route{
		"none":                                   {},
		"passthrough":                            {TLSMode: router.TLSModePassthrough},
		"manual":                                 {TLSMode: router.TLSModeTerminate, Certificate: cert},
		"auto":                                   {TLSMode: router.TLSModeTerminate, Certificate: cert, ManagedCertificateDomain: &domain},
		"auto (closed: no certificate yet)":      {TLSMode: router.TLSModeTerminate, ManagedCertificateDomain: &domain},
		"terminate (closed: no certificate yet)": {TLSMode: router.TLSModeTerminate},
	} {
		r.Type = "tcp"
		if got := tcpTLSStatus(r); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// Nobody can connect to such a route, so the command must not say that it listens.
func TestTCPRouteResult(t *testing.T) {
	domain, cert := "db.example.com", &router.Certificate{Cert: "c", Key: "k"}
	for want, r := range map[string]*router.Route{
		"tcp/r1 listening on port 3005": {},
		"tcp/r2 listening on port 3005": {TLSMode: router.TLSModeTerminate, Certificate: cert},
		"tcp/r3 has port 3005, and refuses connections until its certificate is there: see flynn route":                                                                                       {TLSMode: router.TLSModeTerminate, ManagedCertificateDomain: &domain},
		"tcp/r4 has port 3005, and refuses connections: --tls-mode terminate needs a certificate. Remove the route and add it with --tls-cert and --tls-key, or with --domain and --auto-tls": {TLSMode: router.TLSModeTerminate},
	} {
		r.Type, r.Port = "tcp", 3005
		r.ID = want[len("tcp/"):len("tcp/r1")]
		if got := tcpRouteResult(r); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
