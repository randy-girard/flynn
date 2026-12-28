package netpolicy

import (
	"path/filepath"
	"testing"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

func TestHostTrustedExcludesDatastoreEngines(t *testing.T) {
	engine := &host.Job{
		Partition: "system",
		Metadata: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "postgres",
			"flynn-controller.type":     "postgres",
		},
	}
	if HostTrusted(engine) {
		t.Fatal("postgres engine must not be host-trusted")
	}
	web := &host.Job{
		Partition: "system",
		Metadata: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "postgres",
			"flynn-controller.type":     "web",
		},
	}
	if !HostTrusted(web) {
		t.Fatal("postgres web API stays host-trusted")
	}
	builder := &host.Job{Metadata: map[string]string{"flynn-system-app": "true", "flynn-controller.app_name": "builder"}}
	if !HostTrusted(builder) {
		t.Fatal("image builder (system app) stays host-trusted")
	}
	user := &host.Job{Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "web"}}
	if HostTrusted(user) {
		t.Fatal("user jobs are not host-trusted")
	}
}

func TestStripDatastoreEscapeKeepsDataVolume(t *testing.T) {
	caps := []string{"CAP_SYS_ADMIN"}
	job := &host.Job{
		Partition: "system",
		Metadata: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "postgres",
			"flynn-controller.type":     "postgres",
		},
		Profiles: []host.JobProfile{host.JobProfileZFS},
		Config: host.ContainerConfig{
			HostNetwork:       true,
			HostPIDNamespace:  true,
			WriteableCgroups:  true,
			LinuxCapabilities: &caps,
			Mounts:            []host.Mount{{Target: "/etc/flynn", Location: "/etc/flynn"}},
			Volumes:           []host.VolumeBinding{{Target: "/data", VolumeID: "vol-data", Writeable: true}},
		},
	}
	StripDatastoreEscape(job)
	if job.Config.HostNetwork || job.Config.HostPIDNamespace || job.Config.WriteableCgroups {
		t.Fatal("datastore engine must not keep host net, host pid, or writable cgroups")
	}
	if job.Config.LinuxCapabilities != nil || len(job.Profiles) != 0 || len(job.Config.Mounts) != 0 {
		t.Fatal("datastore engine must drop caps, profiles, and bind mounts")
	}
	if len(job.Config.Volumes) != 1 || job.Config.Volumes[0].Target != "/data" {
		t.Fatalf("datastore /data volume must stay: %+v", job.Config.Volumes)
	}
	web := &host.Job{
		Partition: "system",
		Metadata: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "postgres",
			"flynn-controller.type":     "web",
		},
		Config: host.ContainerConfig{HostNetwork: true},
	}
	StripDatastoreEscape(web)
	if !web.Config.HostNetwork {
		t.Fatal("plugin web jobs are not data-plane engines")
	}
}

func TestClassifyJob(t *testing.T) {
	cases := []struct {
		name string
		job  *host.Job
		want Class
	}{
		{name: "nil", job: nil, want: ClassUser},
		{
			name: "user web",
			job:  &host.Job{Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "web"}},
			want: ClassUser,
		},
		{
			name: "user one-off",
			job:  &host.Job{Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "run"}},
			want: ClassUser,
		},
		{
			name: "user one-off runner stays user class",
			job:  &host.Job{Metadata: map[string]string{"flynn-controller.app_name": "shop", "flynn-controller.type": "runner"}},
			want: ClassUser,
		},
		{
			name: "dockerbuilder is build not user",
			job: &host.Job{Metadata: map[string]string{
				"flynn-controller.app_name": "shop",
				"flynn-controller.type":     "dockerbuilder",
			}},
			want: ClassBuild,
		},
		{
			name: "slugbuilder is build",
			job:  &host.Job{Metadata: map[string]string{"flynn-controller.type": "slugbuilder"}},
			want: ClassBuild,
		},
		{
			name: "postgres data plane",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "postgres",
				"flynn-controller.type":     "postgres",
			}},
			want: ClassDatastore,
		},
		{
			name: "postgres-api is system not datastore",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "postgres",
				"flynn-controller.type":     "web",
			}},
			want: ClassSystem,
		},
		{
			name: "kafka appliance",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "kafka-11111111-2222-3333-4444-555555555555",
				"flynn-controller.type":     "kafka",
			}},
			want: ClassDatastore,
		},
		{
			name: "clickhouse appliance",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "clickhouse-11111111-2222-3333-4444-555555555555",
				"flynn-controller.type":     "clickhouse",
			}},
			want: ClassDatastore,
		},
		{
			name: "redis appliance",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "redis-11111111-2222-3333-4444-555555555555",
				"flynn-controller.type":     "redis",
			}},
			want: ClassDatastore,
		},
		{
			name: "mysql data plane",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-datastore":           "true",
				"flynn-controller.app_name": "mysql-plugin",
				"flynn-controller.type":     "mysql",
			}},
			want: ClassDatastore,
		},
		{
			name: "mongodb data plane",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-datastore":           "true",
				"flynn-controller.app_name": "mongodb",
				"flynn-controller.type":     "mongodb",
			}},
			want: ClassDatastore,
		},
		{
			name: "redis-api is system not datastore",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "redis",
				"flynn-controller.type":     "web",
			}},
			want: ClassSystem,
		},
		{
			name: "redis-api app name is not a uuid appliance",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "redis-api",
				"flynn-controller.type":     "web",
			}},
			want: ClassSystem,
		},
		{
			name: "mysql-plugin web is system not datastore",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "mysql-plugin",
				"flynn-controller.type":     "web",
			}},
			want: ClassSystem,
		},
		{
			name: "kafka-api is system not datastore",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "kafka-api",
				"flynn-controller.type":     "web",
			}},
			want: ClassSystem,
		},
		{
			name: "blobstore",
			job: &host.Job{Metadata: map[string]string{
				"flynn-system-app":          "true",
				"flynn-controller.app_name": "blobstore",
				"flynn-controller.type":     "app",
			}},
			want: ClassSystem,
		},
		{
			name: "system partition without meta",
			job:  &host.Job{Partition: "system"},
			want: ClassSystem,
		},
		{
			name: "maintainer builder",
			job:  &host.Job{Metadata: map[string]string{"flynn-system-app": "true", "flynn-controller.app_name": "builder"}},
			want: ClassSystem,
		},
	}
	for _, tc := range cases {
		if got := ClassifyJob(tc.job); got != tc.want {
			t.Errorf("%s: ClassifyJob=%s want %s", tc.name, got, tc.want)
		}
	}
}

func TestUserMayResolveDiscoverd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "installed-plugins.json")
	t.Setenv("FLYNN_INSTALLED_PLUGINS", path)
	if err := plugin.WriteInstalled(path, []plugin.Installed{
		{Name: "mysql", Aliases: []string{"mariadb"}, Datastore: true},
		{Name: "mongodb", Datastore: true},
		{Name: "redis", Datastore: true},
	}); err != nil {
		t.Fatal(err)
	}
	if UserMayResolveDiscoverd(false, "postgres") {
		t.Fatal("user jobs must not resolve internal discoverd names")
	}
	if !UserMayResolveDiscoverd(true, "pg-ridge-ffpade") {
		t.Fatal("user jobs may resolve leader.pg-<word>-<6>.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "mysql-harbor-kxmnpq") {
		t.Fatal("user jobs may resolve isolated mysql instance leaders")
	}
	if !UserMayResolveDiscoverd(true, "redis-lagoon-59415") {
		t.Fatal("user jobs may resolve leader.redis-<word>-<5 digits>.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "redis-11111111-2222-3333-4444-555555555555") {
		t.Fatal("user jobs may resolve leader.redis-<uuid>.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "kafka-11111111-2222-3333-4444-555555555555") {
		t.Fatal("user jobs may resolve leader.kafka-<uuid>.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "clickhouse-11111111-2222-3333-4444-555555555555") {
		t.Fatal("user jobs may resolve leader.clickhouse-<uuid>.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "mysql") {
		t.Fatal("user jobs may resolve leader.mysql.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "mariadb") {
		t.Fatal("user jobs may resolve leader.mariadb.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "mongodb") {
		t.Fatal("user jobs may resolve leader.mongodb.discoverd")
	}
	if !UserMayResolveDiscoverd(true, "redis") {
		t.Fatal("user jobs may resolve leader.redis.discoverd")
	}
	if UserMayResolveDiscoverd(false, "mariadb") {
		t.Fatal("user jobs must not resolve mariadb.discoverd (non-leader)")
	}
	if UserMayResolveDiscoverd(true, "kafka-api") {
		t.Fatal("user jobs must not resolve leader.kafka-api.discoverd")
	}
	if UserMayResolveDiscoverd(true, "shop-web") {
		t.Fatal("user jobs must not resolve leader.<app>-web.discoverd")
	}
	if UserMayResolveDiscoverd(true, "postgres-api") {
		t.Fatal("user jobs must not resolve leader.postgres-api.discoverd")
	}
	if UserMayResolveDiscoverd(true, "redis-api") {
		t.Fatal("user jobs must not resolve leader.redis-api.discoverd")
	}
	if UserMayResolveDiscoverd(true, "mongodb-plugin") {
		t.Fatal("user jobs must not resolve leader.mongodb-plugin.discoverd")
	}
	if UserMayResolveDiscoverd(true, "redis-GGGGGGGG-728c-4eb5-8c1d-a0d38924cbd8") {
		t.Fatal("non-hex UUID appliance names must be denied")
	}
	if UserMayResolveDiscoverd(true, "redis-621e38ec728c4eb58c1da0d38924cbd8") {
		t.Fatal("UUID appliance names without dashes must be denied")
	}
}

func TestServiceForClass(t *testing.T) {
	cases := []struct {
		c    Class
		svc  string
		name string
	}{
		{ClassUser, ServiceUser, "user"},
		{ClassBuild, ServiceBuild, "build"},
		{ClassDatastore, ServiceData, "datastore"},
		{ClassSystem, ServiceSys, "system"},
		{Class(99), ServiceUser, "user"},
	}
	for _, tc := range cases {
		if ServiceForClass(tc.c) != tc.svc || tc.c.String() != tc.name {
			t.Fatalf("%v -> %s %q", tc.c, ServiceForClass(tc.c), tc.c.String())
		}
	}
}

func TestInstanceHost(t *testing.T) {
	if ip := InstanceHost("100.64.82.14:1"); ip == nil || ip.String() != "100.64.82.14" {
		t.Fatalf("host:port = %v", ip)
	}
	if ip := InstanceHost("100.64.82.14"); ip == nil || ip.String() != "100.64.82.14" {
		t.Fatalf("bare IP = %v", ip)
	}
	if InstanceHost("") != nil {
		t.Fatal("empty addr")
	}
}

func TestUserDatastoreTCPPortsAreDataPlaneOnly(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range UserDatastoreTCPPorts {
		if seen[p] {
			t.Fatalf("duplicate port %s", p)
		}
		seen[p] = true
	}
	for _, p := range []string{"5432", "3306", "27017", "6379", "16379", "9092", "9440", "8443", "8123", "9000"} {
		if !seen[p] {
			t.Fatalf("missing data-plane port %s", p)
		}
	}
	for _, p := range []string{"5433", "3307", "27018", "6380", "9090", "9093", "9094", "9095", "9096", "9097", "9009", "9010", "9181", "9234", "9281"} {
		if seen[p] {
			t.Fatalf("admin/internal port %s must not be reachable from user jobs", p)
		}
	}
}

func TestTenantBuilderNameNotHostTrusted(t *testing.T) {
	job := &host.Job{
		Partition: "user",
		Metadata:  map[string]string{"flynn-controller.app_name": "builder", "flynn-controller.type": "web"},
	}
	if HostTrusted(job) {
		t.Fatal("tenant app named builder must not be host-trusted")
	}
	if got := ClassifyJob(job); got != ClassUser {
		t.Fatalf("ClassifyJob = %s, want user", got)
	}
}
