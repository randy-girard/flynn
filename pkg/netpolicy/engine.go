package netpolicy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

// Flynn has fixed rules for the six engines it knows (ct.DatastoreKinds): the
// form of their instance names and their client ports. This file has the rules
// for the engine of any other plugin (NEW-161). Three places decide, and each
// one is enough to keep a job out:
//
//   - The controller stamps the name of the instance on a job only when the
//     add-on is attached and an app of this name is an engine (AttachedServices).
//   - Discoverd DNS answers leader.<name>.discoverd for it only when the leader
//     is a job in flynn-net-data (UserMayResolveEngine).
//   - The firewall opens only the client port of the engine
//     (DatastoreClientPorts).

// MetaDatastorePorts is flynn-net-data instance meta with the client ports of an
// engine that Flynn has no port list for, separated by commas. An older
// flynn-host does not set it, and then no port is open.
const MetaDatastorePorts = "flynn-datastore-ports"

// builtinEngine reports whether name is an engine that Flynn knows or one of its
// instances. The first word decides, so the name of an instance of another
// engine cannot start with one of these words and get rules of its own.
func builtinEngine(name string) bool {
	word, _, _ := strings.Cut(name, "-")
	switch word {
	case "pg", "postgresql", "mongo":
		return true
	}
	return slices.Contains(ct.DatastoreKinds, word)
}

// pluginEngineName reports whether name can be the engine of a plugin: a DNS
// label that is not a service of the platform. It does not say that there is
// such an engine.
func pluginEngineName(name string) bool {
	if name == "" || len(name) > 63 || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return !SystemServiceName(name)
}

// AttachedResource is what the controller knows of an add-on of an app.
type AttachedResource struct {
	// Env is what the provider answered.
	Env map[string]string
	// PlatformPostgres is whether the provider may name the platform's own
	// database.
	PlatformPostgres bool
}

// AttachedServices is the discoverd services that the add-ons of an app name.
// known can be stamped as it is (StampDiscoverdAllow). A name in engines has no
// form that Flynn knows: it can be any app, so the controller stamps it only when
// the app of this name is an engine. The names of platform services are in
// neither. known is never nil, so callers can tell "no attachments" from "not
// computed".
func AttachedServices(resources []AttachedResource) (known, engines []string) {
	known = []string{}
	add := func(list *[]string, name string) {
		if !slices.Contains(*list, name) {
			*list = append(*list, name)
		}
	}
	for _, r := range resources {
		for _, name := range discoverdNamesFromEnv(r.Env) {
			switch {
			case name == "postgres":
				if r.PlatformPostgres {
					add(&known, name)
				}
			case resname.IsolatedService(name), isUUIDApplianceName(name), slices.Contains(ct.DatastoreKinds, name):
				add(&known, name)
			case pluginEngineName(name):
				add(&engines, name)
			}
		}
	}
	sort.Strings(known)
	sort.Strings(engines)
	return known, engines
}

// UserMayResolveEngine reports whether a user job may resolve leader.<service>
// because the engine of a plugin is attached to its app. The answer must also be
// checked: only the address of an engine (ServiceData, and not the platform's)
// may be given. A name can go to another app after the instance is gone, and an
// older controller stamps every name that a plugin answered.
func UserMayResolveEngine(leader bool, service string, allowed []string) bool {
	service = strings.ToLower(strings.TrimSpace(service))
	return leader && pluginEngineName(service) && slices.Contains(allowed, service)
}

// DatastoreClientPorts is the TCP ports of job that user jobs may open besides
// UserDatastoreTCPPorts: those it registers for the service with the name of its
// app, which is what leader.<name>.discoverd answers. A port with another service
// or with none, such as an admin API, stays closed. The built-in engines have
// none here, whatever they register.
func DatastoreClientPorts(job *host.Job) []int {
	if ClassifyJob(job) != ClassDatastore {
		return nil
	}
	app := job.Metadata[host.MetaControllerAppName]
	if app == "" || builtinEngine(app) {
		return nil
	}
	var ports []int
	for _, p := range job.Config.Ports {
		if p.Proto == "tcp" && p.Service != nil && p.Service.Name == app {
			ports = append(ports, p.Port)
		}
	}
	return validPorts(ports)
}

// MetaDatastorePortsSig is flynn-net-data instance meta with the signature of
// MetaDatastorePorts. Every engine has the key of discoverd and can write any
// registration, also over that of another engine or with the address of a node.
// No engine has the key of the host API (HostTrusted), so only a flynn-host can
// say which ports are open.
const MetaDatastorePortsSig = "flynn-datastore-ports-sig"

// SignDatastorePorts signs the client ports in meta, which flynn-host registers
// for the engine with the address ip. Without a host key there is no signature,
// and other hosts keep the ports closed.
func SignDatastorePorts(meta map[string]string, key string, ip net.IP) {
	if key != "" && meta[MetaDatastorePorts] != "" {
		meta[MetaDatastorePortsSig] = datastorePortsSig(meta, key, ip)
	}
}

func datastorePortsSig(meta map[string]string, key string, ip net.IP) string {
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%s\n%s\n%q\n%q", MetaDatastorePorts, ip.String(), meta[MetaDatastoreApp], meta[MetaDatastorePorts])
	return hex.EncodeToString(mac.Sum(nil))
}

// DatastorePortsFromMeta is the client ports in the flynn-net-data registration
// of ip, or none when no flynn-host with this key has signed them for it.
func DatastorePortsFromMeta(meta map[string]string, key string, ip net.IP) []int {
	if key == "" || meta[MetaDatastorePorts] == "" || !hmac.Equal([]byte(meta[MetaDatastorePortsSig]), []byte(datastorePortsSig(meta, key, ip))) {
		return nil
	}
	var ports []int
	for _, s := range strings.Split(meta[MetaDatastorePorts], ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			ports = append(ports, n)
		}
	}
	return validPorts(ports)
}

func validPorts(ports []int) []int {
	ports = slices.DeleteFunc(ports, func(p int) bool { return p < 1 || p > 65535 })
	slices.Sort(ports)
	return slices.Compact(ports)
}

func joinPorts(ports []int) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ",")
}

// EnginePort is one TCP port of an engine that user jobs may open.
type EnginePort struct {
	IP   net.IP
	Port int
}

// EnginePorts is the client ports of peers, sorted. An address of the platform
// Postgres is never in it, also when another registration has the same address.
func EnginePorts(peers []DatastorePeer) []EnginePort {
	system := SystemDatastoreIPs(peers)
	var out []EnginePort
	for _, p := range peers {
		v4 := p.IP.To4()
		if v4 == nil || slices.ContainsFunc(system, v4.Equal) {
			continue
		}
		for _, port := range p.Ports {
			out = append(out, EnginePort{IP: v4, Port: port})
		}
	}
	slices.SortFunc(out, func(a, b EnginePort) int {
		if c := strings.Compare(a.IP.String(), b.IP.String()); c != 0 {
			return c
		}
		return a.Port - b.Port
	})
	return slices.CompactFunc(out, func(a, b EnginePort) bool { return a.IP.Equal(b.IP) && a.Port == b.Port })
}
