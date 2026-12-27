package pluginkit

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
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

func (d Destroy) others(app *ct.App, refs []string) int { return len(d.staying(app, refs)) }

func (d Destroy) staying(app *ct.App, refs []string) (stay []*ct.Resource) {
	refs = slices.DeleteFunc(slices.Clone(refs), func(s string) bool { return strings.TrimSpace(s) == "" })
	destroyed := destroyedOf(app)
	for _, r := range d.list {
		if r != d.row && !slices.Contains(destroyed, r.ID) && d.keys.name(r, refs) {
			stay = append(stay, r)
		}
	}
	return stay
}

// InUseError is why the resource of an old primary stays: apps need its URLs.
type InUseError struct{ text string }

func (e *InUseError) Error() string { return e.text }

// ReleaseGetter reads an app and its current release.
type ReleaseGetter interface {
	AppGetter
	GetAppRelease(string) (*ct.Release, error)
}

// InUse is an *InUseError while an app uses the name of an old primary that another
// instance serves since its promotion, when that instance stays for a resource of its
// own. The URLs with the old name are of the old primary's resource. The controller
// drops that one after the plugin's answer, and then the CLI and the dashboard take
// every variable with its URLs from the app. They use the resource as it was before
// the destroy, so moving the URLs during it does not help (NEW-222). An app that is
// being deleted does not count.
func (d Destroy) InUse(c ReleaseGetter, all Places) error {
	if d.row == nil {
		return nil
	}
	for _, by := range all {
		old := strings.TrimSpace(by.Serves)
		if by.Replica || by.Gone || old == "" || strings.EqualFold(old, by.App) || !leadsTo(d.row.Env, old) {
			continue
		}
		server, err := c.GetApp(by.App)
		if err != nil && !errors.Is(err, ct.ErrNotFound) {
			return fmt.Errorf("read the app %s: %w", by.App, err)
		}
		stay := d.staying(server, all.Refs(by.App))
		if len(stay) == 0 {
			continue // The database goes too.
		}
		var uses, commands []string
		for _, id := range d.row.Apps {
			app, err := c.GetApp(id)
			if errors.Is(err, ct.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read the app %s: %w", id, err)
			}
			// The first attempt of an older controller fails here, and leaves the error.
			if app.Meta[ct.AppMetaDeleting] != "" || app.Meta[ct.AppMetaDeletionError] != "" {
				continue
			}
			release, err := c.GetAppRelease(app.ID)
			if errors.Is(err, ct.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read the release of the app %s: %w", app.Name, err)
			}
			var keys []string
			for _, key := range slices.Sorted(maps.Keys(release.Env)) {
				if strings.HasSuffix(key, "_URL") && resname.URLOfInstance(release.Env[key], old) {
					keys = append(keys, key)
					commands = append(commands, attachCommand(app.Name, release.Env, key, by.App, stay)...)
				}
			}
			if len(keys) > 0 {
				uses = append(uses, fmt.Sprintf("the app %s still uses that name in %s", app.Name, listed(keys)))
			}
		}
		if len(uses) == 0 {
			continue
		}
		// The controller tries another ID after some errors, but not after one about a follower.
		text := fmt.Sprintf("A follower, %s, took over the name %s when it was promoted, and %s. Destroying this add-on takes that URL from the app. ", by.App, old, listed(uses))
		if len(commands) > 0 {
			text += fmt.Sprintf("Give the app the URL of %s first: run %s. Each command deploys the app. Then destroy this add-on again. ", by.App, listed(commands))
		} else {
			var ids []string
			for _, r := range stay {
				ids = append(ids, r.ID)
			}
			text += fmt.Sprintf("No other add-on of the database (%s) has a URL that works, so keep this one. ", listed(ids))
		}
		return &InUseError{text + "If you see this for apps:delete, do nothing: the controller tries again in a few seconds and then goes on."}
	}
	return nil
}

func leadsTo(env map[string]string, instance string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(env)), func(v string) bool { return resname.URLOfInstance(v, instance) })
}

// attachCommand is what gives key of the app the URL of one of the add-ons that leads
// to instance, and nothing when none does.
func attachCommand(app string, env map[string]string, key, instance string, addOns []*ct.Resource) []string {
	as := strings.TrimSuffix(key, "_URL")
	for _, r := range addOns {
		url := func(name string) string { return resname.MergeAttachment(env, r.Env, name, false)[name+"_URL"] }
		switch {
		case resname.URLOfInstance(url(as), instance):
			return []string{fmt.Sprintf("`flynn -a %s addons:attach %s --as %s`", app, r.ID, as)}
		case resname.URLOfInstance(url("NEW"), instance):
			return []string{fmt.Sprintf("`flynn -a %s env:set %s=<the URL of %s>`", app, key, r.ID)}
		}
	}
	return nil
}

// listed is "a", "a and b" or "a, b and c".
func listed(all []string) string {
	if n := len(all) - 1; n > 0 {
		return strings.Join(all[:n], ", ") + " and " + all[n]
	}
	return strings.Join(all, "")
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
