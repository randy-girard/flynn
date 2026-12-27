package pluginkit

import (
	"slices"
	"strings"
)

// Place is where an instance stands among the others, as its release says.
type Place struct {
	App, ID string
	Leader  string // the app or ID of the instance that it follows or that replaced it
	Serves  string // the name of an old primary that it took over in a failover
	Replica bool   // it follows Leader or was replaced by it
	Retired bool   // it was replaced and does not run
	Gone    bool   // it is being deleted
}

func (p Place) is(name string) bool {
	return name != "" && (strings.EqualFold(p.App, name) || p.ID == name)
}

// Places is every instance of a plugin.
type Places []Place

// Find is the instance with the app name or ID name.
func (all Places) Find(name string) (Place, bool) {
	i := slices.IndexFunc(all, func(p Place) bool { return p.is(name) })
	if i < 0 {
		return Place{App: name}, false
	}
	return all[i], true
}

// Leader is the app of the instance that name follows, or that has its place
// when it is retired. It is "" when that one is not in the list. A plugin's own
// copy of an instance can name its leader by an ID that is not in the list.
func (all Places) Leader(name string) string {
	p, _ := all.Find(name)
	if p.Leader == "" {
		return ""
	}
	if leader, ok := all.Find(p.Leader); ok {
		return leader.App
	}
	return ""
}

// Replaced is the retired instances whose place one of apps has now, directly
// or through others that were replaced since, the oldest first. The controller
// does not delete an instance that another one's release still points at, so
// they go before it (DATA-98).
func (all Places) Replaced(apps ...string) []string {
	var leaders []Place
	at := map[string]bool{}
	for _, app := range apps {
		p, _ := all.Find(app)
		leaders, at[p.App] = append(leaders, p), true
	}
	var out []string
	for ; len(leaders) > 0; leaders = leaders[1:] {
		for _, old := range all {
			if at[old.App] || !old.Replica || !leaders[0].is(old.Leader) {
				continue
			}
			at[old.App] = true
			leaders = append(leaders, old)
			if old.Retired {
				out = append([]string{old.App}, out...)
			}
		}
	}
	return out
}

// PassedOver is Replaced without the instance whose name app serves: the names that
// nobody serves. A failover hands on only the name of the first primary, so after a
// second one the apps of the instance that was promoted first are on such a name.
func (all Places) PassedOver(app string) []string {
	return slices.DeleteFunc(all.Replaced(app), func(old string) bool {
		return slices.ContainsFunc(all, func(by Place) bool { return !by.Replica && by.Serves == old })
	})
}

// Unmarked is apps without the ones that are being deleted already.
func (all Places) Unmarked(apps []string) []string {
	return slices.DeleteFunc(slices.Clone(apps), func(app string) bool {
		p, _ := all.Find(app)
		return p.Gone
	})
}

// Successor is the primary that has the place of an instance with one of names
// (apps or IDs) now, "" when there is none. A resource of that name needs it,
// also when its promote did not get as far as to move the resource.
func (all Places) Successor(names ...string) string {
	for _, p := range all {
		if p.Replica || p.Gone {
			continue
		}
		if p.Serves != "" && slices.Contains(names, p.Serves) {
			return p.App
		}
		for _, app := range all.Replaced(p.App) {
			if old, _ := all.Find(app); slices.ContainsFunc(names, old.is) {
				return p.App
			}
		}
	}
	return ""
}

// Refs is what the resources that need app can name: app itself, the name that
// it serves, and the instances that it replaced. A promote moves their resources
// near its end, and a failover leaves them on the old name. What a replica
// replaced does not count when another primary serves that name.
func (all Places) Refs(app string) []string {
	p, known := all.Find(app)
	refs := []string{app}
	if known {
		refs = append(refs, p.App, p.ID)
	}
	if !p.Replica && p.Serves != "" {
		refs = append(refs, p.Serves)
	}
	for _, name := range all.Replaced(p.App) {
		if p.Replica && slices.ContainsFunc(all, func(by Place) bool { return !by.Replica && !by.Gone && by.Serves == name }) {
			continue
		}
		old, _ := all.Find(name)
		refs = append(refs, old.App, old.ID)
	}
	return refs
}
