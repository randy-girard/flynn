package server

import (
	"net"
	"os"
	"path/filepath"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/miekg/dns"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// NEW-161: an app resolves the instance of an engine that Flynn does not know
// (the made-up frobdb) when the add-on is attached and the leader is an engine:
// its address is in flynn-net-data. A tenant's job never is, so a name that went
// to another app, or that a plugin answered wrongly, gives nothing.
func (s *DNSSuite) TestUserDiscoverdDNSEngineOfAPlugin(c *C) {
	c.Assert(os.Setenv("FLYNN_INSTALLED_PLUGINS", filepath.Join(c.MkDir(), "missing.json")), IsNil)
	defer os.Unsetenv("FLYNN_INSTALLED_PLUGINS")

	at := func(ip string, port uint16, meta map[string]string) *discoverd.Instance {
		inst, _ := fakeStaticInstance("tcp", ip, port)
		inst.Meta = meta
		return inst
	}
	leaders := map[string]*discoverd.Instance{
		"frobdb-harbor-48291": at("10.0.1.1", 7654, nil),
		"frobdb-ridge-11111":  at("10.0.1.2", 7654, nil), // of another app
		"mariadb":             at("10.0.1.3", 3306, nil), // one engine for all add-ons
		// The job of a tenant, with the mark that engines register with.
		"frobdb-taken-22222": at("10.0.2.1", 7654, map[string]string{"flynn-datastore": "true"}),
		"frobdb-both-33333":  at("10.0.2.2", 7654, nil),
		"frobdb-api":         at("10.0.3.1", 80, map[string]string{"flynn-datastore": "true"}),
		"frobdb-lost-44444":  at("10.0.4.1", 7654, nil), // in no set
		"frobdb-pg-55555":    at("10.0.1.9", 5432, nil),
		"controller":         at("10.0.1.4", 80, nil),
		"postgres":           at("10.0.1.9", 5432, nil),
	}
	netSvc := map[string][]*discoverd.Instance{
		netpolicy.ServiceData: {
			at("10.0.1.1", 1, nil), at("10.0.1.2", 1, nil), at("10.0.1.3", 1, nil), at("10.0.1.4", 1, nil), at("10.0.2.2", 1, nil),
			at("10.0.1.9", 1, map[string]string{netpolicy.MetaDatastoreSystem: "true"}),
		},
		netpolicy.ServiceUser: {at("10.0.2.1", 1, nil), at("10.0.2.2", 1, nil)},
		netpolicy.ServiceSys:  {at("10.0.3.1", 1, nil)},
	}
	allow := []string{}
	for name := range leaders {
		if name != "frobdb-ridge-11111" {
			allow = append(allow, name)
		}
	}
	allow = append(allow, "frobdb-gone-66666")
	netSvc[netpolicy.ServiceUser] = append(netSvc[netpolicy.ServiceUser], at("127.0.0.1", 1, map[string]string{netpolicy.MetaDiscoverdAllow: strings.Join(allow, ",")}))

	srv := s.newServer(c, nil)
	defer srv.Close()
	srv.SetStore(&DNSServerStore{
		InstancesFn: func(service string) ([]*discoverd.Instance, error) {
			if l := leaders[service]; l != nil {
				return []*discoverd.Instance{l}, nil
			}
			return netSvc[service], nil
		},
		ServiceLeaderFn: func(service string) (*discoverd.Instance, error) { return leaders[service], nil },
	})
	lookup := func(name string, typ uint16) *dns.Msg {
		req := &dns.Msg{}
		req.SetQuestion(name, typ)
		res, _, err := (&dns.Client{Net: "udp"}).Exchange(req, srv.UDPAddr)
		c.Assert(err, IsNil)
		return res
	}

	for name, ip := range map[string]string{"frobdb-harbor-48291": "10.0.1.1", "mariadb": "10.0.1.3"} {
		res := lookup("leader."+name+".discoverd.", dns.TypeA)
		c.Assert(res.Rcode, Equals, dns.RcodeSuccess, Commentf(name))
		c.Assert(res.Answer, HasLen, 1)
		c.Assert(res.Answer[0].(*dns.A).A.Equal(net.ParseIP(ip)), Equals, true)
		// Only the leader: the list of all instances stays internal.
		c.Assert(lookup(name+".discoverd.", dns.TypeA).Rcode, Equals, dns.RcodeNameError, Commentf(name))
		c.Assert(lookup("_"+name+"._tcp.discoverd.", dns.TypeSRV).Rcode, Equals, dns.RcodeNameError, Commentf(name))
	}
	for _, name := range []string{
		"frobdb-ridge-11111", "frobdb-taken-22222", "frobdb-both-33333", "frobdb-api", "frobdb-lost-44444",
		"frobdb-pg-55555", "frobdb-gone-66666", "controller",
	} {
		for _, typ := range []uint16{dns.TypeA, dns.TypeSRV, dns.TypeANY, dns.TypeSOA} {
			res := lookup("leader."+name+".discoverd.", typ)
			c.Assert(res.Rcode, Equals, dns.RcodeNameError, Commentf("%s type %d", name, typ))
			c.Assert(res.Answer, HasLen, 0, Commentf("%s type %d", name, typ))
		}
	}
	// A name that Flynn knows is answered as before.
	c.Assert(lookup("leader.postgres.discoverd.", dns.TypeA).Rcode, Equals, dns.RcodeSuccess)
}
