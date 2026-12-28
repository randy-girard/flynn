package pluginkit

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/datastoreguard"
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

// InUseError is why a resource stays: apps need its URLs, or name its instance.
type InUseError struct{ text string }

func (e *InUseError) Error() string { return e.text }

// ReleaseGetter reads an app and its current release.
type ReleaseGetter interface {
	AppGetter
	GetAppRelease(string) (*ct.Release, error)
}

// InUse is an *InUseError while an app would lose the URL of a database that stays. After
// a promote the add-ons of the old primary and of the new one lead to one instance, which
// stays until the last of them goes. The controller drops the destroyed one after the
// plugin's answer, and then the CLI and the dashboard take its URLs from the apps. They
// use the resource as it was before the destroy, so moving the URLs during it does not
// help (NEW-222). An app that is being deleted does not count.
func (d Destroy) InUse(c ReleaseGetter, all Places) error {
	if d.row == nil {
		return nil
	}
	for _, by := range all {
		served := strings.TrimSpace(by.Serves)
		if strings.EqualFold(served, by.App) {
			served = ""
		}
		if by.Replica || by.Gone || !leadsTo(d.row.Env, by.App, served) {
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
		var uses, commands, stuck []string
		more := "" // what else the answer says about the commands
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
			u := appURLs{app: app.Name, env: release.Env, row: d.row.Env, instance: by.App, served: served}
			for _, r := range d.list {
				if r != d.row && !slices.Contains(destroyedOf(server), r.ID) && (slices.Contains(r.Apps, app.ID) || slices.Contains(r.Apps, app.Name)) {
					u.others = append(u.others, r)
				}
			}
			keys := u.lost(stay)
			if len(keys) == 0 {
				continue
			}
			uses = append(uses, fmt.Sprintf("the app %s uses it by %s", app.Name, listed(keys)))
			do, left := u.keep(stay)
			commands = append(commands, do...)
			for _, r := range stay {
				if !slices.Contains(u.others, r) && slices.ContainsFunc(do, func(s string) bool { return strings.Contains(s, " addons:attach "+r.ID) }) {
					more = "An app that no longer needs the database can detach the other add-on after that. "
				}
			}
			if len(left) > 0 {
				stuck = append(stuck, fmt.Sprintf("%s of the app %s", listed(left), app.Name))
			}
		}
		if len(uses) == 0 {
			continue
		}
		// The controller tries another ID after some errors, but not after one about a follower.
		text := fmt.Sprintf("The database of this add-on is on %s, a promoted follower, and stays for another add-on, and %s. Destroying this add-on takes that from the app. ", by.App, listed(uses))
		if len(stuck) == 0 {
			if slices.ContainsFunc(commands, func(s string) bool { return strings.Contains(s, "${") }) {
				more = "A command with url= is for bash or zsh. " + more
			}
			text += fmt.Sprintf("First run %s. Each command deploys the app. Then destroy this add-on again. ", listed(commands)) + more
		} else {
			var ids []string
			for _, r := range stay {
				ids = append(ids, r.ID)
			}
			text += fmt.Sprintf("The other add-ons of the database (%s) cannot replace %s, so keep this one. ", listed(ids), listed(stuck))
		}
		return &InUseError{text + "If you see this for apps:delete, do nothing: the controller tries again in a few seconds and then goes on."}
	}
	return nil
}

// UsedElsewhere is an *InUseError while an app names the instance in its env and keeps
// that after the destroy. The controller takes the deletion of such an instance and
// refuses it later (datastoreguard), after the answer of the plugin: the database would
// run on, without its add-on and its backups. So ask before anything is deleted.
//
// It looks at the env that the apps have when the clients took the variables of the
// destroyed add-on. A variable that the user made stays (DB_HOST). An app that is being
// deleted does not count. Nor do the platform's apps: the plugin knows whether a
// follower holds the instance back.
func (d Destroy) UsedElsewhere(c datastoreguard.Controller, instance string) error {
	apps, err := c.AppList()
	if err != nil {
		return fmt.Errorf("look for the apps that use %s: %w", instance, err)
	}
	i := slices.IndexFunc(apps, func(app *ct.App) bool { return app != nil && app.Name == instance })
	if i < 0 {
		return nil // It is gone.
	}
	if stay := d.staying(apps[i], []string{instance}); d.row == nil && len(stay) == 1 {
		d.row = stay[0] // The destroy names the instance, and this is its only add-on.
	}
	left := remainingUsers{Controller: c, instance: instance, all: apps}
	for _, r := range d.list {
		if r == d.row || slices.Contains(destroyedOf(apps[i]), r.ID) {
			left.going = append(left.going, r)
		} else {
			left.list = append(left.list, r)
		}
	}
	for j, app := range apps {
		if app != nil && (j == i || !app.System() && app.Meta[ct.AppMetaDeleting] == "" && app.Meta[ct.AppMetaDeletionError] == "") {
			left.apps = append(left.apps, app)
		}
	}
	who, err := datastoreguard.ReferencingApp(datastoreguard.NewControllerSource(left), instance)
	if err == nil && who != "" {
		// The name of an old primary is free while the promoted one serves it and stays.
		for j, app := range apps {
			if app != nil && j != i && app.System() && len(d.staying(app, []string{app.Name})) > 0 {
				left.apps = append(left.apps, app)
			}
		}
		who, err = datastoreguard.ReferencingApp(datastoreguard.NewControllerSource(left), instance)
	}
	if err != nil {
		return fmt.Errorf("look for the apps that use %s: %w", instance, err)
	}
	k := slices.IndexFunc(left.apps, func(app *ct.App) bool { return who != "" && (app.Name == who || app.ID == who) })
	if k < 0 {
		return nil
	}
	release, err := left.GetAppRelease(left.apps[k].ID)
	if err != nil {
		return fmt.Errorf("read the release of the app %s: %w", who, err)
	}
	names := []string{instance}
	if own, err := left.GetAppRelease(apps[i].ID); err != nil {
		return fmt.Errorf("read the release of %s: %w", instance, err)
	} else if own != nil {
		names = append(names, datastoreguard.ServedNames(datastoreguard.AppRef{Meta: apps[i].Meta, Env: own.Env})...)
	}
	return &InUseError{d.usedBy(left, apps, left.apps[k], release.Env, names)}
}

// usedBy is the answer about app, which keeps env. all is every app, and names is the
// names under which apps reach the instance.
func (d Destroy) usedBy(left remainingUsers, all []*ct.App, app *ct.App, env map[string]string, names []string) string {
	named := func(env map[string]string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return datastoreguard.References(env, name) })
	}
	var keys, others []string
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if named(map[string]string{key: env[key]}) {
			keys = append(keys, key)
		}
	}
	var rows []map[string]string
	for _, r := range left.list {
		if !attached(r, app) {
			continue
		}
		rows = append(rows, r.Env)
		if named(r.Env) {
			others = append(others, r.ID)
		}
	}
	unset := "take " + listed(keys) + " from its env"
	if !slices.ContainsFunc(keys, func(key string) bool { return !variableName.MatchString(key) }) {
		unset = "run " + listed(unsetCommands(app.Name, env, keys, rows))
	}
	var why, first string
	switch {
	case d.foreign(all, app):
		why, first = "An app of another account still names %s in its env", "ask the operator of the cluster to change that app"
	case len(others) > 0:
		why = fmt.Sprintf("The app %s has %%s with its add-on %s too", app.Name, listed(others))
		first = "detach or destroy that one"
	case slices.ContainsFunc(left.going, func(r *ct.Resource) bool { return attached(r, app) }):
		why = fmt.Sprintf("The app %s has %%s in a variable of its own (%s), which a destroy does not take away", app.Name, listed(keys))
		first = unset
	default:
		why = fmt.Sprintf("The app %s, which does not have this add-on, names %%s in its env (%s)", app.Name, listed(keys))
		first = unset
	}
	// An older controller tries another ID after a 404 in a name, but not when the text
	// has the word follower (resource.DeprovisionAny).
	return fmt.Sprintf(why, left.instance) + ". Flynn deletes no database that an app names, so nothing was deleted, no follower and no backup. First " + first +
		". Then destroy this add-on again. If you see this for apps:delete, the first step is enough: the controller tries again and then goes on."
}

// unsetCommands takes keys from the env of an app with the add-ons of rows. The CLI refuses
// env:unset of a variable that one of them can have given.
func unsetCommands(app string, env map[string]string, keys []string, rows []map[string]string) (commands []string) {
	locked := resname.LockedKeys(env, rows...)
	var free, held []string
	for _, key := range keys {
		if _, is := locked[key]; is && !resname.FreeToUnset(key, env[key], rows...) {
			held = append(held, fmt.Sprintf(`"%s": ""`, key))
		} else {
			free = append(free, key)
		}
	}
	if len(free) > 0 {
		commands = append(commands, fmt.Sprintf("`flynn -a %s env:unset %s`", app, strings.Join(free, " ")))
	}
	if len(held) > 0 {
		commands = append(commands, fmt.Sprintf("`flynn -a %s release:update <(echo '{\"env\": {%s}}')`", app, strings.Join(held, ", ")))
	}
	return commands
}

// foreign is whether app is not of the account that the destroyed add-on is of.
func (d Destroy) foreign(apps []*ct.App, app *ct.App) bool {
	rows := d.list
	if d.row != nil {
		rows = []*ct.Resource{d.row}
	}
	for _, r := range rows {
		owner := r.OwnerAccount
		for _, a := range apps {
			if owner == "" && attached(r, a) {
				owner = a.OwnerAccount
			}
		}
		if owner != "" && owner != app.OwnerAccount {
			return true
		}
	}
	return false
}

func attached(r *ct.Resource, app *ct.App) bool {
	return slices.Contains(r.Apps, app.ID) || slices.Contains(r.Apps, app.Name)
}

// remainingUsers is the controller as it is after the destroy: without the add-ons that
// go, and with the env that their apps have then.
type remainingUsers struct {
	datastoreguard.Controller
	instance    string
	apps        []*ct.App // the ones that can hold the instance back
	all         []*ct.App
	list, going []*ct.Resource
}

func (c remainingUsers) AppList() ([]*ct.App, error) { return c.apps, nil }

// ResourceListAll is the add-ons that stay. One that goes is attached to nobody any more,
// but the apps of its accounts still count.
func (c remainingUsers) ResourceListAll() ([]*ct.Resource, error) {
	list := slices.Clone(c.list)
	for _, r := range c.going {
		if r == nil {
			continue
		}
		owners := []string{r.OwnerAccount}
		for _, app := range c.all {
			if app != nil && attached(r, app) {
				owners = append(owners, app.OwnerAccount)
			}
		}
		for _, owner := range owners {
			list = append(list, &ct.Resource{ID: r.ID, Env: r.Env, OwnerAccount: owner})
		}
	}
	return list, nil
}

func (c remainingUsers) GetAppRelease(id string) (*ct.Release, error) {
	release, err := c.Controller.GetAppRelease(id)
	i := slices.IndexFunc(c.apps, func(app *ct.App) bool { return app.ID == id })
	if err != nil || release == nil || i < 0 || c.apps[i].Name == c.instance {
		return release, err
	}
	app, next := c.apps[i], *release
	next.Env = maps.Clone(release.Env)
	if app.System() {
		// Only the names that it serves: it is here for them.
		maps.DeleteFunc(next.Env, func(key, _ string) bool { return !strings.HasSuffix(key, "_SERVICE_ALIAS") })
		return &next, nil
	}
	var remaining []map[string]string
	for _, r := range c.list {
		if attached(r, app) {
			remaining = append(remaining, r.Env)
		}
	}
	for _, r := range c.going {
		if !attached(r, app) {
			continue
		}
		for key, value := range resname.UnsetAttachmentKeeping(next.Env, r.Env, remaining) {
			given := slices.ContainsFunc(remaining, func(env map[string]string) bool { return env[key] == next.Env[key] })
			switch {
			case value != nil:
				next.Env[key] = *value
			case !given: // resname knows only the variables of Flynn's own engines.
				delete(next.Env, key)
			}
		}
	}
	return &next, nil
}

// leadsTo is whether a value of env is a URL of an instance with one of names.
func leadsTo(env map[string]string, names ...string) bool {
	for _, v := range env {
		if slices.ContainsFunc(names, func(name string) bool { return resname.URLOfInstance(v, name) }) {
			return true
		}
	}
	return false
}

// appURLs is the variables of an app that has the destroyed add-on.
type appURLs struct {
	app    string
	env    map[string]string // of the app
	row    map[string]string // of the destroyed add-on
	others []*ct.Resource    // the other add-ons of the app

	instance string // it has the database
	served   string // the name of an old primary that it took over, or ""
}

func (u appURLs) leads(url string) bool {
	return leadsTo(map[string]string{"": url}, u.instance, u.served)
}

func (u appURLs) remaining() (envs []map[string]string) {
	for _, r := range u.others {
		envs = append(envs, r.Env)
	}
	return envs
}

// lost is the variables with a URL of the instance that the app must not have when the
// add-on goes. Those are the ones that the clients take then. The others are the add-on's
// own URLs with the name of the old primary: an older dashboard takes them, and the
// instance with that name goes. They count only when one of stay can replace them.
func (u appURLs) lost(stay []*ct.Resource) (keys []string) {
	taken := resname.UnsetAttachmentKeeping(u.env, u.row, u.remaining())
	for _, key := range slices.Sorted(maps.Keys(u.env)) {
		v := u.env[key]
		if !u.leads(v) {
			continue
		}
		to, gone := taken[key]
		if gone && to == nil || leadsTo(map[string]string{"": v}, u.served) && hasValue(u.row, v) && !slices.ContainsFunc(u.remaining(), func(env map[string]string) bool { return hasValue(env, v) }) &&
			slices.ContainsFunc(stay, func(r *ct.Resource) bool { return u.replaces(key, r) }) {
			keys = append(keys, key)
		}
	}
	return keys
}

func hasValue(env map[string]string, value string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(env)), func(v string) bool { return strings.TrimSpace(v) == value })
}

// replaces is whether addons:attach of r with --as gives key a URL of the instance.
func (u appURLs) replaces(key string, r *ct.Resource) bool {
	return u.leads(resname.MergeAttachment(u.env, r.Env, attachmentName(key), false)[key])
}

func attachmentName(key string) string { return strings.TrimSuffix(key, "_URL") }

// same is whether key has a URL of the destroyed add-on as it is, and r gives one to the
// same database. A URL that the user changed can have an index or settings.
func (u appURLs) same(key string, r *ct.Resource) bool {
	now, err1 := url.Parse(u.env[key])
	to, err2 := url.Parse(u.attach(r, attachmentName(key)).env[key])
	return hasValue(u.row, u.env[key]) && err1 == nil && err2 == nil && strings.Trim(now.Path, "/") == strings.Trim(to.Path, "/")
}

// attach is u after addons:attach of r.
func (u appURLs) attach(r *ct.Resource, as string) appURLs {
	env := maps.Clone(u.env)
	maps.Copy(env, resname.MergeAttachment(u.env, r.Env, as, false))
	u.env = env
	if !slices.Contains(u.others, r) {
		u.others = append(slices.Clone(u.others), r)
	}
	return u
}

// renamed is u with the other name of the instance in the URL of key, and the command for
// that. The login works with both names.
func (u appURLs) renamed(key string) (appURLs, string) {
	from, to := "leader."+u.served+".", "leader."+u.instance+"."
	if leadsTo(map[string]string{"": u.env[key]}, u.instance) {
		from, to = to, from
	}
	set := fmt.Sprintf(`env:set %s="${url/%s/%s}"`, key, from, to)
	// The CLI refuses env:set of a variable that an add-on of the app gives.
	if _, given := resname.LockedKeys(u.env, append(u.remaining(), u.row)...)[key]; given {
		set = fmt.Sprintf(`release:update <(printf '{"env": {"%s": "%%s"}}' "${url/%s/%s}")`, key, from, to)
	}
	if u.served != "" {
		u.env = maps.Clone(u.env)
		u.env[key] = strings.Replace(u.env[key], from, to, 1)
	}
	return u, fmt.Sprintf("`url=$(flynn -a %s env:get %s) && flynn -a %s %s`", u.app, key, u.app, set)
}

// keep is the commands after which the app loses nothing, or the variables that no
// command can save. An add-on with the name of the instance itself comes first: the one
// with the name of an old primary may be the next to go.
func (u appURLs) keep(stay []*ct.Resource) (commands, stuck []string) {
	stay = slices.Clone(stay)
	slices.SortStableFunc(stay, func(a, b *ct.Resource) int {
		switch own := leadsTo(a.Env, u.instance); {
		case own == leadsTo(b.Env, u.instance):
			return 0
		case own:
			return -1
		}
		return 1
	})
	for i, r := range stay {
		do, left := u.keepWith(r, stay)
		if len(left) == 0 {
			return do, nil
		}
		if i == 0 {
			stuck = left
		}
	}
	return nil, stuck
}

// variableName is the names that a command may have: the user pastes it into a shell, and
// an app can have a variable with any name.
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// keepWith is keep with the URL of r.
func (u appURLs) keepWith(r *ct.Resource, stay []*ct.Resource) (commands, stuck []string) {
	for _, key := range u.lost(stay) {
		if !slices.Contains(u.lost(stay), key) {
			continue // A command before this saves it too.
		}
		works, named := leadsTo(r.Env, u.instance, u.served), variableName.MatchString(key)
		plain, attach := u.attach(r, ""), fmt.Sprintf("`flynn -a %s addons:attach %s`", u.app, r.ID)
		moved, set := u.renamed(key)
		both, setToo := plain.renamed(key)
		switch {
		case named && u.replaces(key, r) && u.same(key, r):
			commands = append(commands, fmt.Sprintf("`flynn -a %s addons:attach %s --as %s`", u.app, r.ID, attachmentName(key)))
			u = u.attach(r, attachmentName(key))
		case works && !slices.Contains(plain.lost(stay), key):
			commands = append(commands, attach)
			u = plain
		case named && !slices.Contains(moved.lost(stay), key):
			commands = append(commands, set)
			u = moved
		case named && works && !slices.Contains(both.lost(stay), key):
			commands = append(commands, attach, setToo)
			u = both
		default:
			stuck = append(stuck, key)
		}
	}
	return commands, stuck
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
