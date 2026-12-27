package netpolicy

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

// The tests of this file use a made-up engine, frobdb: clients open 7654 and
// its admin API is on 7655.
const frobInstance = "frobdb-harbor-48291"

func tenantJob(allow, engines string) *host.Job {
	job := &host.Job{ID: "node1-u", Metadata: map[string]string{
		"flynn-controller.app_name": "shop", "flynn-controller.type": "web",
	}}
	StampDiscoverdAllow(job.Metadata, []string{allow}, []string{engines})
	return job
}

// NEW-161: flynn-host keeps the attached instance of an engine that Flynn does
// not know when the controller found that it is one. It never keeps the name of a
// platform service, whatever the plugin that provisioned the add-on answered.
func TestStampKeepsTheEngineOfAPlugin(t *testing.T) {
	t.Setenv("FLYNN_INSTALLED_PLUGINS", t.TempDir()+"/missing.json")
	bad := []string{"controller", "blobstore", "tarreceive", "discoverd", "router-api", "postgres", "postgres-api",
		"flynn-host", "flynn-net-user", "flynn-net-data", "redis-victim-11111", "frob_db", "a.b", "-x", strings.Repeat("a", 64)}
	got := OverlayInstanceMeta(tenantJob("redis-lagoon-59415", frobInstance+", "+strings.Join(bad, ",")))[MetaDiscoverdAllow]
	if want := frobInstance + ",redis-lagoon-59415"; got != want {
		t.Fatalf("allow = %q, want %q", got, want)
	}
	// An older controller puts every name in the first list. Nobody looked at
	// them, so the host keeps what it knows, as before.
	if got := OverlayInstanceMeta(tenantJob("redis-lagoon-59415,shop-web,"+frobInstance, ""))[MetaDiscoverdAllow]; got != "redis-lagoon-59415" {
		t.Fatalf("allow of an older controller = %q", got)
	}
}

// A job of an old controller has no stamp. Its list comes from env, which the
// tenant writes, so it stays with the names that Flynn knows.
func TestNoStampKeepsNoEngineOfAPlugin(t *testing.T) {
	t.Setenv("FLYNN_INSTALLED_PLUGINS", t.TempDir()+"/missing.json")
	job := tenantJob("", frobInstance)
	delete(job.Metadata, MetaJobDiscoverdAllow)
	job.Config.Env = map[string]string{
		"FROBDB_URL": "frob://leader." + frobInstance + ".discoverd:7654",
		"REDIS_URL":  "redis://leader.redis-lagoon-59415.discoverd:6379",
	}
	if got := OverlayInstanceMeta(job)[MetaDiscoverdAllow]; got != "redis-lagoon-59415" {
		t.Fatalf("allow = %q", got)
	}
}

// AttachedServices splits what the add-ons of an app name: known goes into the
// stamp as it is, engines only when the controller finds the app of an engine.
func TestAttachedServicesSplitsKnownAndEngines(t *testing.T) {
	t.Setenv("FLYNN_INSTALLED_PLUGINS", t.TempDir()+"/missing.json")
	plugin := func(service string) AttachedResource {
		return AttachedResource{Env: map[string]string{"FROBDB_URL": "frob://u:p@leader." + service + ".discoverd:7654/db"}}
	}
	for _, tc := range []struct {
		name           string
		in             []AttachedResource
		known, engines string
	}{
		{"nothing attached", nil, "", ""},
		{"built-in instance", []AttachedResource{plugin("redis-lagoon-59415")}, "redis-lagoon-59415", ""},
		{"uuid instance", []AttachedResource{plugin("frobdb-0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11")}, "frobdb-0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11", ""},
		{"shared built-in service", []AttachedResource{{Env: map[string]string{"FLYNN_MYSQL": "MariaDB"}}}, "mariadb", ""},
		{"instance of a plugin", []AttachedResource{plugin(frobInstance), plugin(frobInstance)}, "", frobInstance},
		{"another tenant's app is for the controller to refuse", []AttachedResource{plugin("shop-web")}, "", "shop-web"},
		{"platform services", []AttachedResource{plugin("controller"), plugin("blobstore"), plugin("flynn-net-user"), plugin("router-api")}, "", ""},
		{"identity variable with a platform service", []AttachedResource{{Env: map[string]string{"FLYNN_REDIS": "controller"}}}, "", ""},
		{"platform database, named by a plugin", []AttachedResource{plugin("postgres")}, "", ""},
		{"platform database, of its own provider", []AttachedResource{{Env: plugin("postgres").Env, PlatformPostgres: true}}, "postgres", ""},
		{"not a name", []AttachedResource{{Env: map[string]string{"FLYNN_REDIS": `x","y`}}}, "", ""},
	} {
		known, engines := AttachedServices(tc.in)
		if known == nil {
			t.Errorf("%s: known is nil: no attachments must differ from not computed", tc.name)
		}
		if strings.Join(known, ",") != tc.known || strings.Join(engines, ",") != tc.engines {
			t.Errorf("%s: known %v engines %v, want %q and %q", tc.name, known, engines, tc.known, tc.engines)
		}
	}
}

// Discoverd asks UserMayResolveEngine for a name that it has no rule for, and
// then checks that the answer is an engine.
func TestUserMayResolveEngine(t *testing.T) {
	allowed := []string{frobInstance, "controller", "flynn-net-user", "postgres"}
	for _, tc := range []struct {
		leader  bool
		service string
		want    bool
	}{
		{true, frobInstance, true},
		{true, strings.ToUpper(frobInstance), true},
		{false, frobInstance, false},        // the list of all instances
		{true, "frobdb-ridge-11111", false}, // of another app
		{true, "controller", false},         // attached or not
		{true, "flynn-net-user", false},
		{true, "postgres", false},
		{true, "", false},
	} {
		if got := UserMayResolveEngine(tc.leader, tc.service, allowed); got != tc.want {
			t.Errorf("leader %v %q = %v, want %v", tc.leader, tc.service, got, tc.want)
		}
	}
	if UserMayResolveEngine(true, frobInstance, nil) {
		t.Error("an app with nothing attached")
	}
}

func port(n int, proto, service string) host.Port {
	p := host.Port{Port: n, Proto: proto}
	if service != "" {
		p.Service = &host.Service{Name: service}
	}
	return p
}

func engineJob(app string, ports ...host.Port) *host.Job {
	j := &host.Job{ID: "node1-e", Partition: "system", Metadata: map[string]string{
		"flynn-system-app": "true", "flynn-datastore": "true", "flynn-controller.app": "app-id",
		"flynn-controller.app_name": app, "flynn-controller.type": "engine", "flynn-controller.formation": "true",
	}}
	j.Config.Ports = ports
	return j
}

// flynn-host publishes the client port of an engine that Flynn has no port
// list for: what the job registers for the service with the name of its app.
func TestDatastoreClientPorts(t *testing.T) {
	with := func(j *host.Job, k, v string) *host.Job { j.Metadata[k] = v; return j }
	frob := []host.Port{port(7654, "tcp", frobInstance), port(7655, "tcp", frobInstance+"-admin"), port(7656, "tcp", ""), port(7657, "udp", frobInstance)}
	tenant := engineJob(frobInstance, frob...)
	tenant.Partition = "user"
	delete(tenant.Metadata, "flynn-system-app")
	for _, tc := range []struct {
		name string
		job  *host.Job
		want string
	}{
		{"client port, not the admin port", engineJob(frobInstance, frob...), "7654"},
		{"two client ports", engineJob(frobInstance, port(7660, "tcp", frobInstance), port(7654, "tcp", frobInstance), port(7654, "tcp", frobInstance)), "7654,7660"},
		{"uuid instance", engineJob("frobdb-0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11", port(7654, "tcp", "frobdb-0b9f6a52-7c1e-4a37-9d65-2f1f0c7f8a11")), "7654"},
		{"bad ports", engineJob(frobInstance, port(0, "tcp", frobInstance), port(-1, "tcp", frobInstance), port(65536, "tcp", frobInstance)), ""},
		{"no name", engineJob("", port(7654, "tcp", "")), ""},
		{"plugin API", with(engineJob(frobInstance, frob...), "flynn-controller.type", "web"), ""},
		{"one-off job", with(engineJob(frobInstance, frob...), "flynn-controller.formation", ""), ""},
		{"tenant that claims to be an engine", tenant, ""},
		{"nil", nil, ""},
	} {
		if got := ports(DatastoreClientPorts(tc.job)); got != tc.want {
			t.Errorf("%s: ports %q, want %q", tc.name, got, tc.want)
		}
	}
	// The ports of a built-in engine are UserDatastoreTCPPorts, whatever it
	// registers: some of them have their admin API under their own name.
	for _, app := range []string{
		"postgres", "postgresql-concave-48291", "pg-ridge-ffpade", "redis", "redis-lagoon-59415", "redis-stack-lagoon-1",
		"redis-11111111-2222-3333-4444-555555555555", "mysql-inlet-48291", "mariadb", "mongodb-harbor-48291", "kafka-inlet-48291", "clickhouse-inlet-48291",
	} {
		if got := DatastoreClientPorts(engineJob(app, port(5433, "tcp", app))); got != nil {
			t.Errorf("%s: ports %v, want none", app, got)
		}
	}
}

func ports(list []int) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(list), " ", ","), "[]")
}

func TestDatastorePortsMeta(t *testing.T) {
	meta := OverlayInstanceMeta(engineJob(frobInstance, port(7654, "tcp", frobInstance), port(7660, "tcp", frobInstance)))
	if meta[MetaDatastorePorts] != "7654,7660" {
		t.Fatalf("meta = %v", meta)
	}
	ip := net.ParseIP("100.64.2.3")
	if SignDatastore(meta, "", ip, time.Now()); meta[MetaDatastoreSig] != "" || DatastorePortsFromMeta(meta, "", ip) != nil {
		t.Fatalf("no key: %v", meta)
	}
	// Everybody can sign with no key.
	meta[MetaDatastoreSig] = datastoreSig(meta, "", ip)
	if DatastorePortsFromMeta(meta, "", ip) != nil {
		t.Fatal("a host without a key took a signature without a key")
	}
	SignDatastore(meta, "k", ip, time.Now())
	if got := ports(DatastorePortsFromMeta(meta, "k", ip.To4())); got != "7654,7660" {
		t.Fatalf("ports = %q", got)
	}
	if DatastorePortsFromMeta(meta, "k2", ip) != nil || DatastorePortsFromMeta(meta, "k", net.ParseIP("100.64.2.4")) != nil {
		t.Fatal("a signature counts for one key and one address")
	}
	if strings.Contains(fmt.Sprint(meta), "k2") || len(meta[MetaDatastoreSig]) != 64 {
		t.Fatalf("meta = %v", meta)
	}
	for _, job := range []*host.Job{engineJob("redis-lagoon-59415", port(6379, "tcp", "redis-lagoon-59415")), tenantJob("", "")} {
		if meta := OverlayInstanceMeta(job); meta[MetaDatastorePorts] != "" {
			t.Fatalf("meta = %v", meta)
		}
	}
	for in, want := range map[string]string{"": "", "x": "", "0,65536,-1,7654": "7654", "7654, 7654": "7654"} {
		meta := map[string]string{MetaDatastorePorts: in}
		SignDatastore(meta, "k", ip, time.Now())
		if got := ports(DatastorePortsFromMeta(meta, "k", ip)); got != want {
			t.Errorf("%q: ports %q, want %q", in, got, want)
		}
	}
	if DatastorePortsFromMeta(nil, "k", ip) != nil {
		t.Error("a registration of an older flynn-host has no ports")
	}
}

// EnginePorts is what the firewall set holds. The platform Postgres is never in
// it, not even when another registration names its address.
func TestEnginePorts(t *testing.T) {
	peer := func(ip string, system bool, ports ...int) DatastorePeer {
		return DatastorePeer{IP: net.ParseIP(ip), System: system, Ports: ports}
	}
	got := EnginePorts([]DatastorePeer{
		peer("100.64.2.3", false, 7654, 7660), peer("100.64.1.3", false, 7654), peer("100.64.1.3", false, 7654),
		peer("100.64.4.3", true, 5433), peer("100.64.4.3", false, 5433), peer("100.64.5.3", false), {Ports: []int{1}},
		peer("fd00::1", false, 7654),
	})
	var s []string
	for _, p := range got {
		s = append(s, fmt.Sprintf("%s:%d", p.IP, p.Port))
	}
	if strings.Join(s, " ") != "100.64.1.3:7654 100.64.2.3:7654 100.64.2.3:7660" {
		t.Fatalf("ports = %v", s)
	}
}

// Over the shared job shapes, only the engine of a plugin has client ports.
func TestClientPortsOverTheJobMatrix(t *testing.T) {
	found := 0
	for _, tc := range trusttest.Cases() {
		if tc.Job != nil {
			tc.Job.Config.Ports = []host.Port{port(7654, "tcp", tc.Job.Metadata["flynn-controller.app_name"])}
		}
		got, want := DatastoreClientPorts(tc.Job), strings.HasPrefix(tc.Name, "engine of a plugin")
		if (got != nil) != want {
			t.Errorf("%s: client ports %v, want some: %v", tc.Name, got, want)
		}
		if want {
			found++
		}
	}
	if found == 0 {
		t.Error("no engine of a plugin in the job matrix")
	}
}
