package netpolicy

import (
	"maps"
	"net"
	"strings"
	"testing"
	"time"

	host "github.com/randy-girard/flynn/host/types"
)

// servingJob is an engine of the app with this name.
func servingJob(name string, env map[string]string) *host.Job {
	return &host.Job{ID: "h-" + name, Metadata: map[string]string{
		"flynn-system-app":           "true",
		"flynn-datastore":            "true",
		"flynn-controller.app":       "id-of-" + name,
		"flynn-controller.app_name":  name,
		"flynn-controller.formation": "true",
	}, Config: host.ContainerConfig{Env: env}}
}

// DATA-77: the services of an engine decide which apps may open it, so each name that
// discoverd DNS answers with its address must be one, and no other.
func TestDatastoreServices(t *testing.T) {
	const own, old = "redis-lagoon-59415", "redis-harbor-48291"
	for name, tc := range map[string]struct {
		job  *host.Job
		want string
	}{
		"its app":       {servingJob(own, nil), own},
		"its instance":  {servingJob(own, map[string]string{"FLYNN_REDIS": own, "FLYNN_REDIS_ROLE": "primary"}), own},
		"a renamed app": {servingJob("cache", map[string]string{"FLYNN_REDIS": own}), "cache," + own},
		// After a failover the promoted follower answers on the name of the old primary.
		"promoted":                              {servingJob(own, map[string]string{"FLYNN_REDIS": own, "FLYNN_REDIS_SERVICE_ALIAS": " " + strings.ToUpper(old) + " "}), old + "," + own},
		"promoted, an engine of another plugin": {servingJob("frobdb-cove-1", map[string]string{"FROBDB_SERVICE_ALIAS": "frobdb-reef-2"}), "frobdb-cove-1,frobdb-reef-2"},
		// It reads from its leader and does not serve its name.
		"follower": {servingJob(own, map[string]string{"FLYNN_REDIS": own, "FLYNN_REDIS_LEADER": old, "REDIS_MASTER_HOST": "leader." + old + ".discoverd"}), own},
		"no alias": {servingJob(own, map[string]string{"FLYNN_REDIS_SERVICE_ALIAS": ""}), own},
		"no name":  {servingJob(own, map[string]string{"FLYNN_REDIS_SERVICE_ALIAS": "a,b"}), own},
		"a user job that says so": {&host.Job{Metadata: map[string]string{"flynn-controller.app_name": own}, Config: host.ContainerConfig{
			Env: map[string]string{"FLYNN_REDIS": old, "FLYNN_REDIS_SERVICE_ALIAS": old},
		}}, ""},
	} {
		if got := strings.Join(DatastoreServices(tc.job), ","); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Every engine can write a registration of its own for the address of another one. It must
// not say which apps may open that.
func TestDatastoreServicesAreSigned(t *testing.T) {
	ip, since := net.ParseIP("100.64.2.3"), time.UnixMilli(1234)
	registered := func(name string, at net.IP, since time.Time) map[string]string {
		meta := OverlayInstanceMeta(servingJob(name, nil))
		SignDatastore(meta, "k", at, since)
		return meta
	}
	meta := registered("redis-lagoon-59415", ip, since)
	if got, ok := DatastoreServicesFromMeta(meta, "k", ip.To4()); !ok || strings.Join(got, ",") != "redis-lagoon-59415" {
		t.Fatalf("%v %v from %v", got, ok, meta)
	}
	// Engines of an ended flynn-host are kept with the signed part only (NEW-256).
	if got, ok := DatastoreServicesFromMeta(SignedDatastoreMeta(meta), "k", ip); !ok || len(got) != 1 {
		t.Errorf("the signed part has the services %v", got)
	}
	// A flynn-host from before the services checks its own signature only.
	if _, ok := DatastoreSigned(meta, "k", ip); !ok {
		t.Error("the services break the signature that an older flynn-host checks")
	}
	other := registered("redis-harbor-48291", ip, time.UnixMilli(1235))
	elsewhere := registered("redis-harbor-48291", net.ParseIP("100.64.2.4"), since)
	for name, change := range map[string]func(map[string]string){
		"other services":                 func(m map[string]string) { m[MetaDatastoreServices] = "redis-harbor-48291" },
		"none":                           func(m map[string]string) { m[MetaDatastoreServices] = "" },
		"no signature":                   func(m map[string]string) { delete(m, MetaDatastoreServicesSig) },
		"those of an earlier engine":     func(m map[string]string) { copyServices(m, other) },
		"those of another address":       func(m map[string]string) { copyServices(m, elsewhere) },
		"the signature of the engine":    func(m map[string]string) { m[MetaDatastoreServicesSig] = m[MetaDatastoreSig] },
		"an engine from before services": func(m map[string]string) { delete(m, MetaDatastoreServices) },
	} {
		m := maps.Clone(meta)
		change(m)
		if got, ok := DatastoreServicesFromMeta(m, "k", ip); ok {
			t.Errorf("%s: the services %v count", name, got)
		}
	}
	// Without a signature at all nothing says that they are wrong. A signed registration of
	// the address counts before this one (BelievedPeers).
	for name, key := range map[string]string{"no host key": "", "another host key": "new"} {
		if got, ok := DatastoreServicesFromMeta(meta, key, ip); !ok || len(got) != 1 {
			t.Errorf("%s: the services %v", name, got)
		}
	}
}

func copyServices(to, from map[string]string) {
	for _, k := range []string{MetaDatastoreServices, MetaDatastoreServicesSig} {
		to[k] = from[k]
	}
}

// DATA-77: a user job opens the engines that serve a name of an add-on of its app.
func TestUserEngineAccess(t *testing.T) {
	_, overlay, _ := net.ParseCIDR("100.64.0.0/16")
	job := func(ip string, services ...string) UserJob { return UserJob{IP: net.ParseIP(ip), Services: services} }
	engine := func(ip string, services ...string) DatastorePeer {
		return DatastorePeer{IP: net.ParseIP(ip), Services: services}
	}
	old := DatastorePeer{IP: net.ParseIP("100.64.9.1"), AllUsers: true}
	engines := []DatastorePeer{
		engine("100.64.2.1", "kafka-a"), engine("100.64.3.1", "kafka-a"), engine("100.64.2.2", "kafka-b"),
		// Promoted: it serves the name of the one before it too.
		engine("100.64.2.3", "pg-old", "pg-new"),
		engine("100.64.2.4"), engine("fd00::1", "kafka-a"), {Services: []string{"kafka-a"}},
	}
	for name, tc := range map[string]struct {
		jobs    []UserJob
		engines []DatastorePeer
		want    string
	}{
		"every node of its instance": {[]UserJob{job("100.64.1.1", "kafka-a")}, engines, "100.64.1.1,100.64.2.1 100.64.1.1,100.64.3.1"},
		"two add-ons, two jobs":      {[]UserJob{job("100.64.1.2", "kafka-b"), job("100.64.1.1", "kafka-b", "pg-new")}, engines, "100.64.1.1,100.64.2.2 100.64.1.1,100.64.2.3 100.64.1.2,100.64.2.2"},
		"both names of one engine":   {[]UserJob{job("100.64.1.1", "pg-old", "pg-new")}, engines, "100.64.1.1,100.64.2.3"},
		"the name before a failover": {[]UserJob{job("100.64.1.1", "pg-old")}, engines, "100.64.1.1,100.64.2.3"},
		"no add-on":                  {[]UserJob{job("100.64.1.1")}, engines, ""},
		"an instance that is gone":   {[]UserJob{job("100.64.1.1", "kafka-c")}, engines, ""},
		"an engine of an old host":   {[]UserJob{job("100.64.1.1")}, append([]DatastorePeer{old}, engines...), "100.64.0.0/16,100.64.9.1"},
		"no job":                     {nil, engines, ""},
	} {
		var got []string
		for _, a := range UserEngineAccess(tc.jobs, tc.engines, overlay) {
			got = append(got, a.String())
		}
		if s := strings.Join(got, " "); s != tc.want {
			t.Errorf("%s: %q, want %q", name, s, tc.want)
		}
	}
}

func TestAttachedDatastores(t *testing.T) {
	job := func(meta map[string]string) *host.Job {
		return &host.Job{Metadata: meta, Config: host.ContainerConfig{Env: map[string]string{"FLYNN_REDIS": "redis-harbor-48291"}}}
	}
	for name, tc := range map[string]struct {
		job  *host.Job
		want string
	}{
		"stamped":        {job(map[string]string{MetaJobDiscoverdAllow: "redis-lagoon-59415", MetaJobDiscoverdEngines: "frobdb-cove-1"}), "frobdb-cove-1,redis-lagoon-59415"},
		"nothing":        {job(map[string]string{MetaJobDiscoverdAllow: ""}), ""},
		"before stamps":  {job(nil), "redis-harbor-48291"},
		"a build":        {job(map[string]string{"flynn-controller.type": "slugbuilder", MetaJobDiscoverdAllow: "redis-lagoon-59415"}), ""},
		"an engine":      {servingJob("redis-lagoon-59415", map[string]string{"FLYNN_REDIS": "redis-lagoon-59415"}), ""},
		"the platform":   {job(map[string]string{MetaJobDiscoverdAllow: "postgres"}), "postgres"},
		"controller, no": {job(map[string]string{MetaJobDiscoverdAllow: "controller"}), ""},
	} {
		if got := strings.Join(AttachedDatastores(tc.job), ","); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
