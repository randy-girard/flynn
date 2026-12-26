package pluginkit

import (
	"maps"
	"path"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// MetaDestroyed on an instance's app lists the resources that were destroyed
// while another one still named the instance (Destroy.Note).
const MetaDestroyed = "flynn-destroyed-resources"

// AddOns finds the resources that name an instance of a plugin: by the env keys
// that hold the instance's app and ID, or by their external ID.
type AddOns struct{ AppKey, IDKey string }

func (a AddOns) name(r *ct.Resource, refs []string) bool {
	for _, have := range []string{r.ID, lastPart(r.ExternalID), strings.TrimSpace(r.Env[a.AppKey]), strings.TrimSpace(r.Env[a.IDKey])} {
		if have != "" && slices.Contains(refs, have) {
			return true
		}
	}
	return false
}

// lastPart is an external ID without the path that some plugins put before it.
func lastPart(id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	return path.Base(id)
}

// Destroy is the DELETE of one resource. A promote moves the resource of the
// old primary to the promoted instance, which has its own, so an instance goes
// only with the last resource that names it.
type Destroy struct {
	keys AddOns
	list []*ct.Resource
	row  *ct.Resource
}

// Destroy is the DELETE that the controller sends with id, the external ID of a
// resource in list, or the instance's name when the resource has none. When no
// resource has that id, it is gone already and none of the others goes: the
// same DELETE can come twice, and the instance can have another resource by
// then. With an empty id none goes.
func (a AddOns) Destroy(list []*ct.Resource, id string) Destroy {
	d := Destroy{keys: a}
	id = lastPart(id)
	for _, r := range list {
		if r == nil {
			continue
		}
		d.list = append(d.list, r)
		if d.row == nil && id != "" && (r.ID == id || lastPart(r.ExternalID) == id) {
			d.row = r
		}
	}
	for _, r := range d.list {
		if d.row == nil && id != "" && strings.TrimSpace(r.ExternalID) == "" && strings.TrimSpace(r.Env[a.AppKey]) == id {
			d.row = r
		}
	}
	return d
}

// Instance is the app of the instance that the destroyed resource is on, which
// need not be the one of its external ID. It is "" when that is not known.
func (d Destroy) Instance() string {
	if d.row == nil {
		return ""
	}
	return strings.TrimSpace(d.row.Env[d.keys.AppKey])
}

// None is whether no resource in the list names an instance at all. Then nothing
// says that an instance has none.
func (d Destroy) None() bool {
	return !slices.ContainsFunc(d.list, func(r *ct.Resource) bool { return strings.TrimSpace(r.Env[d.keys.AppKey]) != "" })
}

// Last is whether no other resource names the instance with one of refs
// (Places.Refs), so that it goes too. app is the instance's app with its
// metadata, or nil; the caller holds the instance's lock.
func (d Destroy) Last(app *ct.App, refs ...string) bool {
	return d.others(app, refs) == 0
}

// Named is whether a resource that stays names the instance with one of refs.
func (d Destroy) Named(refs ...string) bool { return d.others(nil, refs) > 0 }

func (d Destroy) others(app *ct.App, refs []string) (n int) {
	refs = slices.DeleteFunc(slices.Clone(refs), func(s string) bool { return strings.TrimSpace(s) == "" })
	destroyed := destroyedOf(app)
	for _, r := range d.list {
		if r != d.row && !slices.Contains(destroyed, r.ID) && d.keys.name(r, refs) {
			n++
		}
	}
	return n
}

// Note is the metadata of app once this resource is destroyed and the instance
// stays. The controller removes the resource only after the plugin's answer, so
// without it two of them destroyed at once would each leave the instance to the
// other.
func (d Destroy) Note(app *ct.App) map[string]string {
	meta := maps.Clone(app.Meta)
	if d.row == nil || slices.Contains(destroyedOf(app), d.row.ID) {
		return meta
	}
	if meta == nil {
		meta = map[string]string{}
	}
	meta[MetaDestroyed] = strings.Join(append(destroyedOf(app), d.row.ID), ",")
	return meta
}

func destroyedOf(app *ct.App) []string {
	if app == nil || app.Meta[MetaDestroyed] == "" {
		return nil
	}
	return strings.Split(app.Meta[MetaDestroyed], ",")
}
