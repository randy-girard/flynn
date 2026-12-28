// Package datastoreguard stops a datastore app from being deleted while
// another app still points at its data. Image refresh and orphan cleanup
// must not drop that app; resource removal clears those references first.
package datastoreguard

import (
	"fmt"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// AppRef is one live app as the guard sees it.
type AppRef struct {
	ID           string
	Name         string
	OwnerAccount string
	// Meta is the app's own meta. Only the cluster key writes that of a datastore.
	Meta map[string]string
	// Env is the app's current release env; nil when it has no release.
	Env map[string]string
	// ResourceEnvs is the env of each resource attached to the app. Only a
	// provider or the cluster key writes resource rows, so a tenant cannot
	// add one that points at another account's datastore.
	ResourceEnvs []map[string]string
	// AddOnOwners is the accounts of the add-ons that point at this datastore, as far as
	// the source knows more of them than the apps that they are attached to.
	AddOnOwners []string
}

// Source returns every live app with its current release env and the env of
// its attached resources, in one read.
type Source interface {
	AppRefs() ([]AppRef, error)
}

// RefuseIfReferenced returns an error when any app other than appName still
// points at that datastore. A lookup failure also refuses the delete: an
// unknown reference is not proof that the data is unused.
func RefuseIfReferenced(src Source, appName string) error {
	appName = strings.TrimSpace(appName)
	if src == nil || appName == "" {
		return fmt.Errorf("refusing to delete datastore %q: cannot check references", appName)
	}
	who, err := ReferencingApp(src, appName)
	if err != nil {
		return fmt.Errorf("refusing to delete datastore %s: %w", appName, err)
	}
	if who != "" {
		return fmt.Errorf("refusing to delete datastore %s: %s still references its data", appName, who)
	}
	return nil
}

// ReferencingApp is the other app whose current release still points at
// appName. The datastore's own release is ignored.
//
// Release env is tenant input, so an env match alone does not count. The app
// must also be of an account of the datastore (accountsOf), or be attached to
// a resource whose env points at the datastore. Otherwise any tenant could
// hold back another account's delete by setting X=<datastore name>. When
// appName is not in the snapshot its owner is unknown and every env match
// counts, so the delete fails closed.
//
// An app that was attached to a follower keeps *_LEADER after the follower became a
// database of its own. That counts only while one of its resources says so too.
//
// While the primary that appName follows serves its name (servedByLeader), only
// another follower of appName counts: the others reach that primary. They count for that
// primary, as if they had its own name (usesServedName).
func ReferencingApp(src Source, appName string) (string, error) {
	appName = strings.TrimSpace(appName)
	if src == nil || appName == "" {
		return "", fmt.Errorf("missing datastore name")
	}
	var refs []AppRef
	var err error
	if t, ok := src.(targetedSource); ok {
		refs, err = t.AppRefsFor(appName)
	} else {
		refs, err = src.AppRefs()
	}
	if err != nil {
		return "", err
	}
	var target *AppRef
	for i := range refs {
		if strings.EqualFold(refs[i].Name, appName) {
			target = &refs[i]
			break
		}
	}
	served := target != nil && servedByLeader(*target, refs)
	accounts := accountsOf(target, refs)
	for _, ref := range refs {
		if strings.EqualFold(ref.Name, appName) {
			continue
		}
		if target != nil && usesServedName(ref, *target, accounts) {
			return nameOf(ref), nil
		}
		if !References(ref.Env, appName) {
			continue
		}
		if served && (ref.OwnerAccount != target.OwnerAccount || !hasValue(ref.Env, "_LEADER", appName)) {
			continue
		}
		if target != nil && !slices.Contains(accounts, ref.OwnerAccount) && (tenants(*target) || !attachedTo(ref, appName)) {
			continue
		}
		if target != nil && len(ref.ResourceEnvs) > 0 && !attachedTo(ref, appName) && !References(withoutLeader(ref.Env), appName) {
			continue
		}
		return nameOf(ref), nil
	}
	return "", nil
}

// tenants is whether app surely is no datastore of a plugin but the app of a tenant. An
// add-on that has its name in some value means something else (…_ROLE=primary).
func tenants(app AppRef) bool { return app.OwnerAccount != "" && !ct.SystemAppMeta(app.Meta) }

// accountsOf is the accounts whose apps use ds when their env names it: its owner. A
// plugin creates its instances with the controller key, so they have none. Then it is the
// operator and the other instances (empty), and the accounts of the add-ons of ds.
func accountsOf(ds *AppRef, refs []AppRef) []string {
	if ds == nil {
		return nil
	}
	accounts := []string{ds.OwnerAccount}
	if ds.OwnerAccount != "" {
		return accounts
	}
	accounts = append(accounts, ds.AddOnOwners...)
	names := append(ServedNames(*ds), ds.Name)
	for _, ref := range refs {
		if slices.ContainsFunc(names, func(name string) bool { return attachedTo(ref, name) }) {
			accounts = append(accounts, ref.OwnerAccount)
		}
	}
	return accounts
}

// nameOf is never empty: ReferencingApp says with "" that nobody uses the datastore.
func nameOf(ref AppRef) string {
	if ref.Name != "" {
		return ref.Name
	}
	return ref.ID
}

// MetaRetiredAt is the time in the meta of an instance since when it is put aside: a
// switch gave its place and its data to another one. A switch that is undone removes it.
const MetaRetiredAt = "flynn-retired-at"

// ServedNames is the names of other instances that ds serves as their primary, sorted.
// An app with one of them has its data in ds. A follower and a retired primary serve
// nobody: another instance has the data. One that was put aside keeps the env from
// before. The env of an app that is no instance says nothing: it is tenant input.
func ServedNames(ds AppRef) []string {
	if !ct.SystemAppMeta(ds.Meta) || ds.Meta[MetaRetiredAt] != "" ||
		hasValue(ds.Env, "_ROLE", "follower") || hasValue(ds.Env, "_ROLE", "deposed") {
		return nil
	}
	var names []string
	for k, v := range ds.Env {
		if v = strings.TrimSpace(v); v != "" && isServiceAlias(k) {
			names = append(names, v)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// usesServedName reports whether ref needs ds by a name of an old primary that ds
// serves. The old primary has its own name too and is no user. The app has to be of one of
// the accounts of ds or have an add-on with that name, because release env is tenant input.
func usesServedName(ref, ds AppRef, accounts []string) bool {
	return slices.ContainsFunc(ServedNames(ds), func(name string) bool {
		return !strings.EqualFold(ref.Name, name) && References(ref.Env, name) &&
			(slices.Contains(accounts, ref.OwnerAccount) || attachedTo(ref, ds.Name) || attachedTo(ref, name))
	})
}

// servedByLeader reports whether another primary serves the name of ds, so that the
// apps which keep that name in their URLs do not need ds. That is so for an old primary
// that rejoined after a keep-service failover and follows the promoted one. A retired
// one (role deposed) can have the last writes: it counts only when its plugin marked it
// (destroyed), because the add-ons that kept it are gone. The primary must have the
// owner of ds, because release env is tenant input.
func servedByLeader(ds AppRef, refs []AppRef) bool {
	follower := hasValue(ds.Env, "_ROLE", "follower")
	if !follower && !(hasValue(ds.Env, "_ROLE", "deposed") && destroyed(ds.Meta)) {
		return false
	}
	for _, ref := range refs {
		if !servesName(ref, ds.OwnerAccount, ds.Name) {
			continue
		}
		// A retired one can have been replaced more than once.
		if follower && hasValue(ds.Env, "_LEADER", ref.Name) || !follower && hasValue(ref.Env, "_ROLE", "primary") {
			return true
		}
	}
	return false
}

// destroyed reports whether a data plugin marked its instance as destroyed:
// flynn-postgres-deleting, flynn-mysql-deleting or flynn-redis-deleting. The mark of the
// controller (ct.AppMetaDeleting) says only that it began to delete the app.
func destroyed(meta map[string]string) bool {
	for k, v := range meta {
		if v != "" && strings.HasPrefix(k, "flynn-") && strings.HasSuffix(k, "-deleting") {
			return true
		}
	}
	return false
}

func servesName(ref AppRef, owner, name string) bool {
	return ref.OwnerAccount == owner && hasValue(ref.Env, serviceAliasSuffix, name)
}

// hasValue reports whether a key of env that ends in suffix is value.
func hasValue(env map[string]string, suffix, value string) bool {
	for k, v := range env {
		if value != "" && strings.EqualFold(strings.TrimSpace(v), value) && hasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

// withoutLeader is env without the *_LEADER keys.
func withoutLeader(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		if !hasSuffix(k, "_LEADER") {
			out[k] = v
		}
	}
	return out
}

// attachedTo reports whether one of the app's resources points at appName.
func attachedTo(ref AppRef, appName string) bool {
	for _, env := range ref.ResourceEnvs {
		if References(env, appName) {
			return true
		}
	}
	return false
}

// References reports whether env still points at a datastore app. It matches
// every data plugin: a discoverd host in any URL, or an env value that is
// exactly the app name (FLYNN_POSTGRES, FLYNN_REDIS, FLYNN_MYSQL,
// FLYNN_MONGODB, FLYNN_KAFKA, FLYNN_CLICKHOUSE, and *_LEADER).
//
// A *_SERVICE_ALIAS key is not a reference. After a keep-service failover the
// promoted primary registers under the old primary's discoverd name so clients
// keep working, while the old primary follows it. The alias reads none of the
// old primary's data, and counting it refused the delete of both apps.
func References(env map[string]string, appName string) bool {
	name := strings.TrimSpace(appName)
	if name == "" || len(env) == 0 {
		return false
	}
	hosts := []string{
		"leader." + name + ".discoverd",
		name + ".discoverd",
	}
	for k, v := range env {
		if isServiceAlias(k) {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if strings.EqualFold(v, name) {
			return true
		}
		for _, host := range hosts {
			if containsHost(v, host) {
				return true
			}
		}
	}
	return false
}

// isServiceAlias is FLYNN_REDIS_SERVICE_ALIAS, FLYNN_POSTGRES_SERVICE_ALIAS,
// FLYNN_MYSQL_SERVICE_ALIAS and the like.
func isServiceAlias(key string) bool { return hasSuffix(key, serviceAliasSuffix) }

const serviceAliasSuffix = "_SERVICE_ALIAS"

func hasSuffix(key, suffix string) bool {
	return strings.HasSuffix(strings.ToUpper(strings.TrimSpace(key)), suffix)
}

func containsHost(value, host string) bool {
	lower := strings.ToLower(value)
	host = strings.ToLower(host)
	from := 0
	for from < len(lower) {
		i := strings.Index(lower[from:], host)
		if i < 0 {
			return false
		}
		i += from
		beforeOK := i == 0 || isBoundary(lower[i-1])
		end := i + len(host)
		afterOK := end == len(lower) || isBoundary(lower[end])
		if beforeOK && afterOK {
			return true
		}
		from = i + 1
	}
	return false
}

func isBoundary(c byte) bool {
	switch c {
	case ':', '/', '@', '?', '&', '=', '"', '\'', ' ', ',', ';':
		return true
	default:
		return false
	}
}
