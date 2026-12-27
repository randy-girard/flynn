package utils

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/stream"
)

func JobConfig(f *ct.ExpandedFormation, name, hostID string, uuid string) *host.Job {
	t := f.Release.Processes[name]

	artifacts := processArtifacts(f, name)
	var entrypoint ct.ImageEntrypoint
	if e := GetEntrypoint(artifacts, name); e != nil {
		entrypoint = *e
	}

	env := make(map[string]string, len(entrypoint.Env)+len(f.Release.Env)+len(t.Env)+6)
	for k, v := range entrypoint.Env {
		env[k] = v
	}
	for k, v := range f.Release.Env {
		env[k] = v
	}
	for k, v := range t.Env {
		env[k] = v
	}
	id := cluster.GenerateJobID(hostID, uuid)
	env["FLYNN_APP_ID"] = f.App.ID
	env["FLYNN_APP_NAME"] = f.App.Name
	env["FLYNN_RELEASE_ID"] = f.Release.ID
	env["FLYNN_PROCESS_TYPE"] = name
	env["FLYNN_JOB_ID"] = id
	metadata := make(map[string]string, len(f.App.Meta)+6)
	for k, v := range f.App.Meta {
		metadata[k] = v
	}
	metadata["flynn-controller.app"] = f.App.ID
	metadata[host.MetaControllerAppName] = f.App.Name
	metadata["flynn-controller.release"] = f.Release.ID
	metadata["flynn-controller.formation"] = "true"
	metadata["flynn-controller.type"] = name
	if t.RuntimeProfile != "" {
		metadata[host.MetaControllerRuntime] = t.RuntimeProfile
	}
	if f.DiscoverdAllow != nil {
		netpolicy.StampDiscoverdAllow(metadata, f.DiscoverdAllow, f.DiscoverdEngines)
	}
	job := &host.Job{
		ID:       id,
		Metadata: metadata,
		Config: host.ContainerConfig{
			Args:             processArgs(t.Args, entrypoint.Args),
			Env:              env,
			WorkingDir:       entrypoint.WorkingDir,
			Uid:              entrypoint.Uid,
			Gid:              entrypoint.Gid,
			HostNetwork:      t.HostNetwork,
			HostPIDNamespace: t.HostPIDNamespace,
			Mounts:           t.Mounts,
			WriteableCgroups: t.WriteableCgroups,
		},
		Resurrect: t.Resurrect,
		Resources: t.Resources,
		Profiles:  t.Profiles,
	}
	host.StampJobCommand(job, t.Command)
	if len(t.LinuxCapabilities) > 0 {
		job.Config.LinuxCapabilities = &t.LinuxCapabilities
	}
	if len(t.AllowedDevices) > 0 {
		job.Config.AllowedDevices = &t.AllowedDevices
	}

	// job.Config.Args may be empty if restoring from an old backup which
	// still uses the deprecated Entrypoint / Cmd fields
	if len(job.Config.Args) == 0 {
		job.Config.Args = append(t.DeprecatedEntrypoint, t.DeprecatedCmd...)
	}

	SetupMountspecs(job, artifacts)
	if f.App.System() {
		job.Partition = "system"
	}
	host.EnsureJobProcessName(job)
	job.Config.Ports = make([]host.Port, len(t.Ports))
	for i, p := range t.Ports {
		job.Config.Ports[i].Proto = p.Proto
		job.Config.Ports[i].Port = p.Port
		job.Config.Ports[i].Service = p.Service
	}
	return job
}

// processArgs returns command args for a job. Explicit process type args take
// precedence, except when they only specify the command portion of a Docker
// image entrypoint (for example ["bin/start-web"] when the image entrypoint is
// ["docker-php-entrypoint", "bin/start-web"]).
func processArgs(processArgs, imageArgs []string) []string {
	if len(processArgs) == 0 {
		return imageArgs
	}
	if len(imageArgs) == 0 {
		return processArgs
	}
	if len(processArgs) < len(imageArgs) {
		suffix := imageArgs[len(imageArgs)-len(processArgs):]
		if stringSliceEqual(suffix, processArgs) {
			return imageArgs
		}
	}
	return processArgs
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// processArtifacts is the rootfs for one process. An empty process artifact
// uses every image on the release. A set id that is not in that list mounts
// nothing, so a worker cannot fall back onto the web image.
func processArtifacts(f *ct.ExpandedFormation, name string) []*ct.Artifact {
	if f == nil {
		return nil
	}
	if f.Release != nil {
		if proc, ok := f.Release.Processes[name]; ok && proc.Artifact != "" {
			var out []*ct.Artifact
			for _, art := range f.Artifacts {
				if art != nil && art.ID == proc.Artifact {
					out = append(out, art)
				}
			}
			return out
		}
	}
	return f.Artifacts
}

// JobArtifactIDs selects the images for a one-off job. Explicit ids win.
// Otherwise a process artifact id is that one image, and an empty process
// artifact is every image on the release.
func JobArtifactIDs(release *ct.Release, procType string, explicit []string) []string {
	if len(explicit) > 0 {
		return explicit
	}
	if release != nil && procType != "" {
		if proc, ok := release.Processes[procType]; ok && proc.Artifact != "" {
			return []string{proc.Artifact}
		}
	}
	if release == nil {
		return nil
	}
	return release.ArtifactIDs
}

// GetEntrypoint returns an image entrypoint for a process type from a list of
// artifacts, first iterating through them and returning any entrypoint having
// the exact type, then iterating through them and returning the artifact's
// default entrypoint if it has one.
//
// The artifacts are traversed in reverse order so that entrypoints in the
// image being overlayed at the top are considered first.
func GetEntrypoint(artifacts []*ct.Artifact, typ string) *ct.ImageEntrypoint {
	for i := len(artifacts) - 1; i >= 0; i-- {
		artifact := artifacts[i]
		if artifact.Type != ct.ArtifactTypeFlynn {
			continue
		}
		if e, ok := artifact.Manifest().Entrypoints[typ]; ok {
			return e
		}
	}
	for i := len(artifacts) - 1; i >= 0; i-- {
		artifact := artifacts[i]
		if artifact.Type != ct.ArtifactTypeFlynn {
			continue
		}
		if e := artifact.Manifest().DefaultEntrypoint(); e != nil {
			return e
		}
	}
	return nil
}

// SetupMountspecs populates job.Mountspecs using the layers from a list of
// Flynn image artifacts, expecting each artifact to have a single rootfs entry
// containing squashfs layers
func SetupMountspecs(job *host.Job, artifacts []*ct.Artifact) {
	for _, artifact := range artifacts {
		if artifact.Type != ct.ArtifactTypeFlynn {
			continue
		}
		if len(artifact.Manifest().Rootfs) != 1 {
			continue
		}
		rootfs := artifact.Manifest().Rootfs[0]
		for _, layer := range rootfs.Layers {
			if layer.Type != ct.ImageLayerTypeSquashfs {
				continue
			}
			job.Mountspecs = append(job.Mountspecs, &host.Mountspec{
				Type:   host.MountspecTypeSquashfs,
				ID:     layer.ID,
				URL:    artifact.LayerURL(layer),
				Size:   layer.Length,
				Hashes: layer.Hashes,
				Meta:   artifact.Meta,
			})
		}
	}
}

// provisionVolumeAttempts is the retry strategy when creating volumes, and
// is relatively short to avoid slowing down clients trying to provision a
// volume on a host which is perhaps down (so clients can potentially pick a
// different host rather than waiting for this host)
var provisionVolumeAttempts = attempt.Strategy{
	Total: 5 * time.Second,
	Delay: 100 * time.Millisecond,
}

func ProvisionVolume(req *ct.VolumeReq, h VolumeCreator, job *host.Job) (*volume.Info, error) {
	vol := &volume.Info{
		Size: req.Size,
		Meta: map[string]string{
			"flynn-controller.app":            job.Metadata["flynn-controller.app"],
			"flynn-controller.release":        job.Metadata["flynn-controller.release"],
			"flynn-controller.type":           job.Metadata["flynn-controller.type"],
			"flynn-controller.path":           req.Path,
			"flynn-controller.delete_on_stop": strconv.FormatBool(req.DeleteOnStop),
		},
	}
	// this potentially leaks volumes on the host, but we'll leave it up
	// to the volume garbage collector to clean up
	err := provisionVolumeAttempts.Run(func() error {
		return h.CreateVolume("default", vol)
	})
	if err != nil {
		return nil, err
	}
	job.Config.Volumes = append(job.Config.Volumes, host.VolumeBinding{
		Target:       req.Path,
		VolumeID:     vol.ID,
		Writeable:    true,
		DeleteOnStop: req.DeleteOnStop,
	})
	return vol, nil
}

func JobMetaFromMetadata(metadata map[string]string) map[string]string {
	jobMeta := make(map[string]string, len(metadata))
	for k, v := range metadata {
		if strings.HasPrefix(k, "flynn-controller.") {
			continue
		}
		jobMeta[k] = v
	}
	return jobMeta
}

type FormationKey struct {
	AppID, ReleaseID string
}

func NewFormationKey(appID, releaseID string) FormationKey {
	return FormationKey{AppID: appID, ReleaseID: releaseID}
}

func (f FormationKey) String() string {
	return fmt.Sprintf("%s:%s", f.AppID, f.ReleaseID)
}

func ExpandFormation(c ControllerClient, f *ct.Formation) (*ct.ExpandedFormation, error) {
	app, err := c.GetApp(f.AppID)
	if err != nil {
		return nil, fmt.Errorf("error getting app: %s", err)
	}

	release, err := c.GetRelease(f.ReleaseID)
	if err != nil {
		return nil, fmt.Errorf("error getting release: %s", err)
	}

	artifacts := make([]*ct.Artifact, len(release.ArtifactIDs))
	for i, artifactID := range release.ArtifactIDs {
		artifact, err := c.GetArtifact(artifactID)
		if err != nil {
			return nil, fmt.Errorf("error getting file artifact: %s", err)
		}
		artifacts[i] = artifact
	}

	procs := make(map[string]int)
	for typ, count := range f.Processes {
		procs[typ] = count
	}

	ef := &ct.ExpandedFormation{
		App:       app,
		Release:   release,
		Artifacts: artifacts,
		Processes: procs,
		Tags:      f.Tags,
		UpdatedAt: time.Now(),
	}
	if f.UpdatedAt != nil {
		ef.UpdatedAt = *f.UpdatedAt
	}
	return ef, nil
}

type VolumeCreator interface {
	CreateVolume(string, *volume.Info) error
}

type HostClient interface {
	VolumeCreator
	ID() string
	Tags() map[string]string
	Addr() string
	AddJob(*host.Job) error
	GetJob(id string) (*host.ActiveJob, error)
	Attach(*host.AttachReq, bool) (cluster.AttachClient, error)
	StopJob(string) error
	StopJobAndWait(string) error
	DiscoverdDeregisterJob(string) error
	ListJobs() (map[string]host.ActiveJob, error)
	ListActiveJobs() (map[string]host.ActiveJob, error)
	StreamEvents(id string, ch chan *host.Event) (stream.Stream, error)
	ListVolumes() ([]*volume.Info, error)
	DestroyVolume(id string) error
	StreamVolumes(ch chan *volume.Event) (stream.Stream, error)
	GetStatus() (*host.HostStatus, error)
	GetStats() (*host.HostResourceStats, error)
	GetJobStats(jobID string) (*host.ContainerStats, error)
	GetAllJobsStats() (*host.AllJobsStats, error)
	GetSinks() ([]*ct.Sink, error)
	AddSink(*ct.Sink) error
	RemoveSink(string) error
	UpdateTags(map[string]string) error
}

type ClusterClient interface {
	Host(string) (HostClient, error)
	Hosts() ([]HostClient, error)
	StreamHostEvents(chan *discoverd.Event) (stream.Stream, error)
}

type ControllerClient interface {
	GetApp(appID string) (*ct.App, error)
	GetRelease(releaseID string) (*ct.Release, error)
	GetArtifact(artifactID string) (*ct.Artifact, error)
	GetExpandedFormation(appID, releaseID string) (*ct.ExpandedFormation, error)
	CreateApp(app *ct.App) error
	CreateRelease(appID string, release *ct.Release) error
	CreateArtifact(artifact *ct.Artifact) error
	PutFormation(formation *ct.Formation) error
	PutScaleRequest(req *ct.ScaleRequest) error
	StreamFormations(since *time.Time, ch chan<- *ct.ExpandedFormation) (stream.Stream, error)
	AppList() ([]*ct.App, error)
	FormationListActive() ([]*ct.ExpandedFormation, error)
	SetAppRelease(appID, releaseID string) error
	PutJob(*ct.Job) error
	JobListActive() ([]*ct.Job, error)
	StreamSinks(since *time.Time, ch chan *ct.Sink) (stream.Stream, error)
	ListSinks() ([]*ct.Sink, error)
	VolumeList() ([]*ct.Volume, error)
	PutVolume(*ct.Volume) error
	StreamVolumes(since *time.Time, ch chan *ct.Volume) (stream.Stream, error)
}

func ClusterClientWrapper(c *cluster.Client) clusterClientWrapper {
	return clusterClientWrapper{c}
}

type clusterClientWrapper struct {
	*cluster.Client
}

func (c clusterClientWrapper) Host(id string) (HostClient, error) {
	return c.Client.Host(id)
}

func (c clusterClientWrapper) Hosts() ([]HostClient, error) {
	hosts, err := c.Client.Hosts()
	if err != nil {
		return nil, err
	}
	res := make([]HostClient, len(hosts))
	for i, h := range hosts {
		res[i] = h
	}
	return res, nil
}

func (c clusterClientWrapper) StreamHostEvents(ch chan *discoverd.Event) (stream.Stream, error) {
	return c.Client.StreamHostEvents(ch)
}

var AppNamePattern = regexp.MustCompile(`^[a-z\d]+(-[a-z\d]+)*$`)

// AppIDPattern matches an app id (a UUID, dashes optional). An app name must
// never match it, or a name could be mistaken for another app's id.
var AppIDPattern = regexp.MustCompile(`^[a-f0-9]{8}-?([a-f0-9]{4}-?){3}[a-f0-9]{12}$`)

// reservedAppNames cannot be chosen for a user app. Bootstrap and plugin
// install still create these names with flynn-system-app / flynn-plugin meta.
var reservedAppNames = map[string]struct{}{}

func init() {
	for _, name := range []string{
		// dashboard paths and chrome
		"account", "activity", "admin", "alerts", "apps", "console", "deploy",
		"env", "events", "invite", "jobs", "auth", "login", "signup", "sign-up", "logs", "metrics", "new",
		"plugin", "plugins", "releases", "resources", "roles", "runtime",
		"scale", "settings", "system", "team", "users",
		// bootstrap / updater system apps and internals
		"appliance", "artifact", "artifacts", "blobstore", "bootstrap", "builder",
		"buildkit", "buildpack", "buildpacks", "controller", "core", "dashboard",
		"discover", "discoverd", "docker", "dockerbuilder", "flannel", "formation",
		"formations", "gitreceive", "installer", "logaggregator", "overlay",
		"pinkerton", "postgres", "postgresql", "router", "sirenia", "slug",
		"slugbuilder", "slugrunner", "status", "taffy", "tarreceive", "updater",
		"zfs",
		// official plugins and catalog aliases
		"clickhouse", "discovery", "kafka", "mariadb", "mongo", "mongodb",
		"mysql", "opentelemetry", "otel", "redis", "scheduler", "template", "www",
		// CLI / host / platform words
		"addon", "addons", "alert", "backup", "catalog", "cert", "certs",
		"cluster", "clusters", "config", "container", "containers", "database",
		"datastore", "dns", "domain", "domains", "event", "export", "firewall",
		"flynn", "follower", "git", "github", "health", "healthcheck", "host",
		"hosts", "iam", "image", "images", "import", "infra", "infrastructure",
		"init", "install", "internal", "job", "key", "keys", "leader", "limit",
		"limits", "log", "log-sink", "logsink", "marketplace", "metric",
		"monitor", "monitoring", "node", "nodes", "org", "orgs", "ping",
		"platform", "process", "processes", "provider", "providers", "proxy",
		"rbac", "replica", "resource", "restore", "route", "routes", "runtimes",
		"secret", "secrets", "sink", "ssh", "stack", "stacks", "syslog",
		"update", "upgrade", "version", "volume", "volumes", "vpn", "webhook",
		"webhooks",
		// datastores, queues, search
		"beanstalkd", "cassandra", "cockroach", "cockroachdb", "consul",
		"dragonfly", "druid", "elasticsearch", "etcd", "influx", "influxdb",
		"keydb", "meilisearch", "memcached", "nats", "neo4j", "nsq", "opensearch",
		"percona", "pgbouncer", "postgis", "presto", "pulsar", "rabbitmq",
		"redpanda", "rqlite", "scylla", "scylladb", "solr", "tidb", "timescaledb",
		"trino", "typesense", "valkey", "vitess", "zookeeper",
		// observability, identity, storage, edge
		"acme", "alertmanager", "ansible", "authentik", "billing", "caddy",
		"ceph", "certbot", "cert-manager", "collector", "coredns", "dex",
		"enterprise", "envoy", "fluentd", "forgejo", "gitea", "gitlab", "grafana",
		"haproxy", "harbor", "jaeger", "jenkins", "kibana", "keycloak", "ldap",
		"letsencrypt", "loki", "mail", "mailhog", "mailpit", "minio", "nginx",
		"oauth", "oidc", "packer", "payment", "payments", "postfix", "prometheus",
		"pulumi", "registry", "restic", "s3", "smtp", "sso", "step-ca", "tempo",
		"terraform", "thanos", "traefik", "vector", "vault", "wireguard", "zipkin",
		// more dashboard, host CLI, identity, and likely plugins
		"auth", "authentication", "authorization", "authelia", "barman", "ca",
		"cache", "cadvisor", "cgroup", "change-password", "citus", "compose",
		"credentials", "cron", "daemon", "demote", "drone", "fluent-bit",
		"fluentbit", "galera", "gateway", "gogs", "https", "identity", "ingress",
		"k8s", "kubernetes", "loadbalancer", "migrate-domain", "namespace",
		"nomad", "password", "patroni", "pgbackrest", "pgpool", "policy",
		"promote", "quota", "queue", "saml", "sentinel", "session", "sessions",
		"snapshot", "sqlite", "ssl", "storage", "tls", "token", "tokens",
		"tracing", "uptime", "wal-g",
		// company / marketing / public site (subdomains)
		"about", "acceptable-use", "advisories", "assets", "blog", "brand",
		"bug-bounty", "careers", "case-studies", "cdn", "changelog",
		"community", "company", "compliance", "contact", "cookies", "customers",
		"docs", "documentation", "download", "downloads", "dpa", "features",
		"forum", "forums", "gdpr", "get-started", "handbook", "help",
		"imprint", "incidents", "investors", "learn", "legal", "marketing",
		"media", "news", "newsletter", "open-source", "opensource", "partners",
		"pgp", "plans", "press", "pricing", "privacy", "privacy-policy",
		"product", "products", "roadmap", "sales", "security",
		"sla", "static", "statuspage", "stories", "support",
		"terms", "terms-of-service", "tos", "trust", "try",
	} {
		reservedAppNames[name] = struct{}{}
	}
	// A plugin's app is <name>-plugin and its service is one of the two.
	for _, p := range plugin.KnownPlugins() {
		reservePluginNames(p.Names()...)
	}
	for _, p := range plugin.PrivatePlugins() {
		reservePluginNames(p.Name)
	}
}

func reservePluginNames(names ...string) {
	for _, name := range names {
		reservedAppNames[name] = struct{}{}
		reservedAppNames[name+"-plugin"] = struct{}{}
	}
}

// ReservedAppName is true when name is a dashboard path, Flynn system app,
// official plugin, a name we expect to use for a future plugin, or a
// company/public-site host (blog, docs, tos, security, …).
func ReservedAppName(name string) bool {
	_, ok := reservedAppNames[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// ValidateAppName checks pattern, length, and reserved names. System and
// plugin apps may use reserved names so bootstrap and flynn-host plugin:install
// still work.
func ValidateAppName(name string, systemOrPlugin bool) error {
	if len(name) > ct.MaxAppName || !AppNamePattern.MatchString(name) {
		return ct.ValidationError{Field: "name", Message: "is invalid"}
	}
	if AppIDPattern.MatchString(name) {
		return ct.ValidationError{Field: "name", Message: "must not look like an app id"}
	}
	if !systemOrPlugin && ReservedAppName(name) {
		return ct.ValidationError{Field: "name", Message: "is reserved"}
	}
	return nil
}

func FormationTagsEqual(a, b map[string]map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for typ, tags := range b {
		other, ok := a[typ]
		// compare sizes too: {"app": {}} clears every tag on app and must
		// not equal {"app": {"flynn-host-ids": ...}}.
		if !ok || len(other) != len(tags) {
			return false
		}
		for k, v := range tags {
			if w, ok := other[k]; !ok || w != v {
				return false
			}
		}
	}
	return true
}
