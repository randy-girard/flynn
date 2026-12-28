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
