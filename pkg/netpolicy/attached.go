package netpolicy

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	host "github.com/randy-girard/flynn/host/types"
)

// A user job may open an engine only when the add-on is attached to its app
// (DATA-77). The controller stamps the discoverd services of the attached add-ons
// on the job (MetaJobDiscoverdAllow), and discoverd DNS answers only these. This
// file says which engine answers to which service, so that flynn-host can hold the
// firewall to the same list.

// MetaDatastoreServices is flynn-net-data instance meta with the discoverd services
// that the engine serves, separated by commas. A flynn-host from before DATA-77 does
// not set it.
const MetaDatastoreServices = "flynn-datastore-services"

// MetaDatastoreServicesSig signs MetaDatastoreServices. It is not part of
// MetaDatastoreSig: a flynn-host from before it would take that for a wrong one.
const MetaDatastoreServicesSig = "flynn-datastore-services-sig"

// serviceAliasSuffix ends the env variable of an engine that names a service which it
// serves besides its own: after a failover the promoted instance answers on the name of
// the old one.
const serviceAliasSuffix = "_SERVICE_ALIAS"

// DatastoreServices is the discoverd services that an engine serves: the name of its
// app, the instance that its env names, which stays when the app is renamed, and the
// name that it took over. The env of an engine is from its plugin.
func DatastoreServices(job *host.Job) []string {
	if ClassifyJob(job) != ClassDatastore {
		return nil
	}
	names := []string{job.Metadata[host.MetaControllerAppName]}
	for k, v := range job.Config.Env {
		if slices.Contains(identityDiscoverdEnv, k) || strings.HasSuffix(k, serviceAliasSuffix) {
			names = append(names, v)
		}
	}
	return filterNames(names, dnsLabel)
}

// DatastoreServicesFromMeta is the services in the flynn-net-data registration of ip. ok
// is false when a flynn-host from before MetaDatastoreServices wrote it. The services
// that somebody added to a signed registration, or changed in it, do not count.
func DatastoreServicesFromMeta(meta map[string]string, key string, ip net.IP) (services []string, ok bool) {
	v, ok := meta[MetaDatastoreServices]
	if !ok {
		return nil, false
	}
	if _, signed := DatastoreSigned(meta, key, ip); signed && !hmac.Equal([]byte(meta[MetaDatastoreServicesSig]), []byte(datastoreServicesSig(meta, key, ip))) {
		return nil, false
	}
	return filterNames(strings.Split(v, ","), dnsLabel), true
}

func datastoreServicesSig(meta map[string]string, key string, ip net.IP) string {
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%s %q %q %q", MetaDatastoreServicesSig, ip.String(), meta[MetaDatastoreSince], meta[MetaDatastoreServices])
	return hex.EncodeToString(mac.Sum(nil))
}

// UserJob is a user job of this host, with the discoverd services of the add-ons that are
// attached to its app (AttachedDatastores).
type UserJob struct {
	IP       net.IP
	Services []string
}

// AttachedDatastores is the discoverd services that a user job may resolve and open: what
// flynn-host publishes for it as MetaDiscoverdAllow.
func AttachedDatastores(job *host.Job) []string {
	if ClassifyJob(job) != ClassUser {
		return nil
	}
	return jobDiscoverdAllow(job)
}

// EngineAccess lets the user jobs with an address in From open the client ports of the
// engine with the address To.
type EngineAccess struct {
	From netip.Prefix
	To   netip.Addr
}

// String is the entry of an ipset of the type hash:net,net.
func (a EngineAccess) String() string {
	if a.From.IsSingleIP() {
		return a.From.Addr().String() + "," + a.To.String()
	}
	return a.From.String() + "," + a.To.String()
}

// UserEngineAccess is which user jobs of this host may open which engines, sorted. An engine
// whose services are not known is open to every job in overlay, as all engines were before
// DATA-77: during an update of the cluster no app must lose its database.
func UserEngineAccess(jobs []UserJob, engines []DatastorePeer, overlay *net.IPNet) []EngineAccess {
	var out []EngineAccess
	serving := map[string][]netip.Addr{}
	for _, e := range engines {
		to, ok := addr4(e.IP)
		if !ok {
			continue
		}
		if e.AllUsers {
			if all, err := netip.ParsePrefix(overlay.String()); err == nil {
				out = append(out, EngineAccess{all, to})
			}
			continue
		}
		for _, name := range e.Services {
			serving[name] = append(serving[name], to)
		}
	}
	for _, j := range jobs {
		from, ok := addr4(j.IP)
		if !ok {
			continue
		}
		for _, name := range j.Services {
			for _, to := range serving[name] {
				out = append(out, EngineAccess{netip.PrefixFrom(from, 32), to})
			}
		}
	}
	slices.SortFunc(out, func(a, b EngineAccess) int {
		return cmp.Or(a.From.Addr().Compare(b.From.Addr()), a.From.Bits()-b.From.Bits(), a.To.Compare(b.To))
	})
	return slices.Compact(out)
}

func addr4(ip net.IP) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(ip.To4())
	return a, ok
}
