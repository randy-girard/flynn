package netpolicy

import (
	"net/url"
	"slices"
	"sort"
	"strings"

	host "github.com/randy-girard/flynn/host/types"
)

// MetaDiscoverdAllow is flynn-net-user instance meta listing leader service
// names this user job may resolve (comma-separated). An empty value means
// none. The key must be present on current flynn-host registrations so DNS
// can tell a new-style allowlist from a legacy client.
const MetaDiscoverdAllow = "flynn-discoverd-allow"

var identityDiscoverdEnv = []string{
	"FLYNN_REDIS",
	"FLYNN_KAFKA",
	"FLYNN_CLICKHOUSE",
	"FLYNN_MYSQL",
	"FLYNN_MONGO",
	"FLYNN_MONGODB",
	"FLYNN_POSTGRES",
}

// MetaJobDiscoverdAllow is host job metadata the controller and scheduler
// stamp from the resources attached to the app (resource rows, which only a
// provider or the cluster key writes). It is a comma-separated list of
// datastore service names. The "flynn-controller." prefix is reserved: the
// controller strips it from tenant app and one-off job metadata.
const MetaJobDiscoverdAllow = "flynn-controller.discoverd_allow"

// MetaJobDiscoverdEngines is host job metadata like MetaJobDiscoverdAllow, for
// the attached engines of plugins that Flynn has no name form for. The
// controller lists a name only when the app of this name is an engine. Only this
// key makes flynn-host accept such a name: MetaJobDiscoverdAllow of an older
// controller has every name that a plugin answered.
const MetaJobDiscoverdEngines = "flynn-controller.discoverd_engines"

// MetaJobPluginAPI is host job metadata the controller stamps on a plugin
// CLI job it started with a per-job plugin token (NEW-44). The value is the
// plugin app id. Such a user job may also resolve and open the controller,
// which proxies its plugin API calls; it is otherwise a user job. The
// "flynn-controller." prefix is reserved, so a tenant cannot set it.
const MetaJobPluginAPI = "flynn-controller.plugin_api"

// MetaPluginAPI is the flynn-net-user instance meta that marks a plugin API
// job ("true"), so every host and discoverd DNS can tell it apart.
const MetaPluginAPI = "flynn-plugin-api"

// PluginAPIService is the one discoverd service a plugin API job may resolve
// and open besides its datastores.
const PluginAPIService = "controller"

// PluginAPIJob reports whether job carries MetaJobPluginAPI.
func PluginAPIJob(job *host.Job) bool {
	return job != nil && job.Metadata != nil && strings.TrimSpace(job.Metadata[MetaJobPluginAPI]) != ""
}

// PluginAPIInstance reports whether a flynn-net-user instance is a plugin
// API job.
func PluginAPIInstance(meta map[string]string) bool {
	return meta != nil && meta[MetaPluginAPI] == "true"
}

// PluginAPIMayResolve reports whether a user instance may resolve service
// because it is a plugin API job: only the controller, by service name.
func PluginAPIMayResolve(meta map[string]string, leader bool, service string) bool {
	return PluginAPIInstance(meta) && !leader && strings.EqualFold(strings.TrimSpace(service), PluginAPIService)
}

// OverlayInstanceMeta is the discoverd instance meta flynn-host publishes for
// an overlay IP. User jobs include the attached datastore allowlist, taken
// from MetaJobDiscoverdAllow. Release and one-off env are tenant-controlled
// and do not widen it.
func OverlayInstanceMeta(job *host.Job) map[string]string {
	class := ClassifyJob(job)
	meta := map[string]string{"class": class.String()}
	if job == nil {
		return meta
	}
	if job.ID != "" {
		meta["job.id"] = job.ID
	}
	if class == ClassUser {
		meta[MetaDiscoverdAllow] = strings.Join(jobDiscoverdAllow(job), ",")
		if PluginAPIJob(job) {
			meta[MetaPluginAPI] = "true"
		}
	}
	if class == ClassDatastore {
		meta[MetaDatastoreApp] = datastoreApp(job)
		if datastoreSystem(job) {
			meta[MetaDatastoreSystem] = "true"
		}
		if ports := DatastoreClientPorts(job); len(ports) > 0 {
			meta[MetaDatastorePorts] = joinPorts(ports)
		}
		meta[MetaDatastoreServices] = strings.Join(DatastoreServices(job), ",")
	}
	return meta
}

// jobDiscoverdAllow is the stamped allowlist, filtered to datastore leader
// names, and the engines of plugins that the controller found. A job with no
// stamp ran on this host before an update from a version without StampMissingAllow,
// and a controller from before the stamp started it. It keeps
// the env-derived list so its datastore still resolves until its next
// start.
func jobDiscoverdAllow(job *host.Job) []string {
	v, ok := job.Metadata[MetaJobDiscoverdAllow]
	if !ok {
		return DiscoverdServicesFromEnv(job.Config.Env)
	}
	engines := filterNames(strings.Split(job.Metadata[MetaJobDiscoverdEngines], ","), pluginEngineName)
	return filterNames(append(strings.Split(v, ","), engines...), func(name string) bool {
		return UserMayResolveDiscoverd(true, name) || slices.Contains(engines, name)
	})
}

// StampDiscoverdAllow sets MetaJobDiscoverdAllow and MetaJobDiscoverdEngines in
// the metadata of a job. An empty list is stamped as "" so flynn-host restricts
// the job to no datastores.
func StampDiscoverdAllow(metadata map[string]string, services, engines []string) {
	metadata[MetaJobDiscoverdAllow] = strings.Join(services, ",")
	metadata[MetaJobDiscoverdEngines] = strings.Join(engines, ",")
}

// StampMissingAllow gives a user job that a host is about to start the empty list when
// the controller sent none, and reports that. Its env is the tenant's, so no new job may
// get its datastores from there (CORE-35-F1).
func StampMissingAllow(job *host.Job) bool {
	if _, ok := job.Metadata[MetaJobDiscoverdAllow]; ok || ClassifyJob(job) != ClassUser {
		return false
	}
	if job.Metadata == nil {
		job.Metadata = map[string]string{}
	}
	StampDiscoverdAllow(job.Metadata, nil, nil)
	return true
}

// filterDiscoverdServices keeps the names that UserMayResolveDiscoverd accepts
// as a leader.
func filterDiscoverdServices(names []string) []string {
	return filterNames(names, func(name string) bool { return UserMayResolveDiscoverd(true, name) })
}

// filterNames lowercases, dedupes and sorts names, keeping only those that keep
// accepts.
func filterNames(names []string, keep func(string) bool) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || !keep(name) {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// DiscoverdServicesFromEnv collects datastore service names from an env map
// (REDIS_URL / DATABASE_URL / FLYNN_REDIS / …). Only names that
// UserMayResolveDiscoverd would accept as a leader are kept. Call it on
// resource env (trusted), not on release or job env (tenant-controlled).
func DiscoverdServicesFromEnv(env map[string]string) []string {
	return filterDiscoverdServices(discoverdNamesFromEnv(env))
}

// discoverdNamesFromEnv is every discoverd service name an env map points at
// (any *.discoverd host in a value, plus the FLYNN_<DATASTORE> identity keys),
// lowercased, before any datastore filtering.
func discoverdNamesFromEnv(env map[string]string) []string {
	var out []string
	for _, v := range env {
		out = append(out, discoverdServicesInValue(v)...)
	}
	for _, k := range identityDiscoverdEnv {
		if name := strings.ToLower(strings.TrimSpace(env[k])); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// ParseDiscoverdAllow reads MetaDiscoverdAllow. present is false on legacy
// flynn-net-user instances that never set the key.
func ParseDiscoverdAllow(meta map[string]string) (allowed []string, present bool) {
	if meta == nil {
		return nil, false
	}
	v, ok := meta[MetaDiscoverdAllow]
	if !ok {
		return nil, false
	}
	if strings.TrimSpace(v) == "" {
		return nil, true
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		allowed = append(allowed, p)
	}
	return allowed, true
}

// UserMayResolveAttached is UserMayResolveDiscoverd plus a per-job allowlist.
func UserMayResolveAttached(leader bool, service string, allowed []string) bool {
	if !UserMayResolveDiscoverd(leader, service) {
		return false
	}
	service = strings.ToLower(strings.TrimSpace(service))
	for _, a := range allowed {
		if a == service {
			return true
		}
	}
	return false
}

func discoverdServicesInValue(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if u, err := url.Parse(v); err == nil && u.Scheme != "" && u.Host != "" {
		add(discoverdServiceFromHost(u.Hostname()))
	}
	add(discoverdServiceFromHost(v))
	lower := strings.ToLower(v)
	const needle = ".discoverd"
	for i := 0; i < len(lower); {
		j := strings.Index(lower[i:], needle)
		if j < 0 {
			break
		}
		end := i + j
		start := end
		for start > 0 {
			c := lower[start-1]
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' {
				start--
				continue
			}
			break
		}
		add(discoverdServiceFromHost(lower[start : end+len(needle)]))
		i = end + len(needle)
	}
	return out
}

func discoverdServiceFromHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	const domain = ".discoverd"
	if !strings.HasSuffix(host, domain) {
		return ""
	}
	name := strings.TrimSuffix(host, domain)
	if name == "" {
		return ""
	}
	if strings.HasPrefix(name, "leader.") {
		name = strings.TrimPrefix(name, "leader.")
	}
	if name == "" || strings.Contains(name, ".") {
		return ""
	}
	return name
}
