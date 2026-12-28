// Package netpolicy classifies overlay jobs and decides which discoverd names
// a user job may resolve. Enforcement lives in flynn-host iptables/ipsets;
// discoverd DNS uses the same service catalog.
package netpolicy

import (
	"net"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/resname"
)

// Discoverd service names (and matching ipset names) that publish overlay IPs
// for cluster-wide firewall sync.
const (
	ServiceUser  = "flynn-net-user"
	ServiceBuild = "flynn-net-build"
	ServiceData  = "flynn-net-data"
	ServiceSys   = "flynn-net-sys"
)

// DiscoverdHTTPPort is the host-local discoverd HTTP/Raft listener. User jobs
// may reach it only on the overlay gateway, not on the host public IP.
const DiscoverdHTTPPort = "1111"

// UserDatastoreTCPPorts are the data-plane TCP ports user jobs may reach on
// flynn-net-data IPs (the hosts in DATABASE_URL / REDIS_URL / KAFKA_URL / …) that are
// attached to their app (UserEngineAccess).
// Admin HTTP is not listed: postgres :5433, mariadb :3307, mongodb :27018,
// redis :6380, kafka :9095, clickhouse :9090. Neither are the ports between the
// nodes of one instance: kafka 9096 and 9097, clickhouse 9010, 9234 and 9281, and those
// without TLS of older images (DatastorePeerTCPPorts).
// Clickhouse 8123 and 9000 are only of an instance from before it took TLS only
// (DATA-36). No other instance listens there. They can go from this list when every
// instance has had its maintenance, together with the rules that a running host has.
var UserDatastoreTCPPorts = []string{
	"3306",  // MariaDB / MySQL
	"5432",  // PostgreSQL
	"6379",  // Redis, from before it took TLS only (DATA-36)
	"16379", // Redis TLS
	"8123",  // ClickHouse HTTP
	"8443",  // ClickHouse HTTPS
	"9000",  // ClickHouse native
	"9092",  // Kafka client
	"9440",  // ClickHouse native TLS
	"27017", // MongoDB
}

// DummyPort is used when registering an overlay IP in a netpolicy service.
// Discoverd instances require host:port; the port is not dialed.
const DummyPort = "1"

// InstanceHost parses the overlay IP from a discoverd instance addr
// ("100.64.1.2:1" or a bare IP).
func InstanceHost(addr string) net.IP {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return net.ParseIP(addr)
	}
	return net.ParseIP(host)
}

type Class int

const (
	ClassUser Class = iota
	ClassBuild
	ClassDatastore
	ClassSystem
)

func (c Class) String() string {
	switch c {
	case ClassBuild:
		return "build"
	case ClassDatastore:
		return "datastore"
	case ClassSystem:
		return "system"
	default:
		return "user"
	}
}

// ServiceForClass is the discoverd service that tracks overlay IPs of that class.
func ServiceForClass(c Class) string {
	switch c {
	case ClassBuild:
		return ServiceBuild
	case ClassDatastore:
		return ServiceData
	case ClassSystem:
		return ServiceSys
	default:
		return ServiceUser
	}
}

// StripDatastoreEscape removes host-escape knobs from a data-plane job: an
// engine, or a one-off job in a datastore app (system class on the network,
// but it runs the engine's image and release). Volume bindings such as
// /data are left in place. Other jobs are unchanged.
func StripDatastoreEscape(job *host.Job) {
	if !DatastoreAppJob(job) {
		return
	}
	job.Config.HostNetwork = false
	job.Config.HostPIDNamespace = false
	job.Config.WriteableCgroups = false
	job.Profiles = nil
	job.Config.LinuxCapabilities = nil
	job.Config.AllowedDevices = nil
	job.Config.AutoCreatedDevices = nil
	job.Config.Mounts = nil
}

// isOneOffJob reports a job the controller started outside a formation
// (`flynn run`, the cluster backup's pg_dumpall, plugin maintenance and
// backup tasks). Formation jobs, from the scheduler, bootstrap and the host
// fixer, carry flynn-controller.formation=true; jobs with no controller app
// id at all (old fixtures, hand-built jobs) are treated as formation jobs.
func isOneOffJob(job *host.Job) bool {
	switch job.Metadata["flynn-controller.type"] {
	case "runner", "console":
		return true
	}
	if job.Metadata["flynn-controller.formation"] == "true" {
		return false
	}
	return job.Metadata["flynn-controller.app"] != ""
}

// UserMayResolveDiscoverd reports whether a name is a datastore leader a user
// job is allowed to resolve at all (isolated instances, UUID appliances, or
// installed datastore plugins). Per-app attachment is UserMayResolveAttached.
func UserMayResolveDiscoverd(leader bool, service string) bool {
	if !leader {
		return false
	}
	if plugin.DatastoreService(service) || resname.EndsInUUID(service) {
		return true
	}
	return false
}

func isDatastoreProcess(job *host.Job) bool {
	if job.Metadata == nil {
		return false
	}
	if job.Metadata["flynn-controller.type"] == "web" {
		return false
	}
	if job.Metadata["flynn-datastore"] == "true" {
		return true
	}
	name := job.Metadata["flynn-controller.app_name"]
	if name == "postgres" || resname.EndsInUUID(name) || plugin.DatastoreService(name) {
		return true
	}
	return false
}

// BuildServices are the discoverd services slugbuilder and dockerbuilder
// jobs may open on the overlay: the controller (artifacts, releases),
// the blobstore (slugs, build cache) and tarreceive (docker layers). Every
// other overlay address is dropped for build jobs; they run tenant code.
var BuildServices = []string{"controller", "blobstore", "tarreceive"}
