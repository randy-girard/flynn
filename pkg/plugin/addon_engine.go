package plugin

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

// engine is the names of addon.env for attach, detach and destroy. ok is false
// for a type that names none, for one that is not a resource, and for one with
// the names of an engine that flynn has rules for.
func (a *AddonSpec) engine() (e resname.Engine, ok bool) {
	if a == nil || a.Backend != BackendResource || a.Env == nil || a.Env.Prefix == "" || resname.BuiltIn(a.Env.Prefix) {
		return e, false
	}
	return a.Env.engine(), true
}

func (env AddonEnv) engine() resname.Engine {
	e := resname.Engine{Prefix: env.Prefix, Instance: env.Instance, URL: env.Conventional, Client: env.Client}
	if len(e.Instance) == 0 {
		e.Instance = []string{strings.TrimSuffix(e.Prefix, "_")}
	}
	return e
}

// Engines are the engines that these add-on types describe. A manifest that
// claims names of an engine before it or of Flynn is left out. Installing one is
// refused, but an older flynn-host does not look.
func Engines(specs ...AddonSpec) resname.Engines {
	var list []resname.Engine
	for i := range specs {
		if e, ok := specs[i].engine(); ok {
			list = append(list, e)
		}
	}
	return resname.NewEngines(list...)
}

// Engines are the engines of the installed plugins.
func (c *Catalog) Engines() resname.Engines {
	if c == nil {
		return nil
	}
	var list []resname.Engine
	for _, env := range c.AttachedEnv {
		list = append(list, env.engine())
	}
	for i := range c.Addons {
		if e, ok := c.Addons[i].engine(); ok {
			list = append(list, e)
		}
	}
	return resname.NewEngines(list...)
}

// InstalledEngines are the engines of the plugins in apps. Of two with the same
// names the one that was installed first keeps them.
func InstalledEngines(apps []*ct.App) resname.Engines {
	apps = slices.Clone(apps)
	slices.SortStableFunc(apps, byInstall)
	var specs []AddonSpec
	for _, app := range apps {
		if spec := AddonFromApp(app); spec != nil {
			specs = append(specs, *spec)
		}
	}
	return Engines(specs...)
}

// byInstall sorts plugin apps by the time of the install, then by name.
func byInstall(a, b *ct.App) int {
	key := func(app *ct.App) (at time.Time, name string) {
		if app != nil {
			name = app.Name
			if app.CreatedAt != nil {
				at = *app.CreatedAt
			}
		}
		return at, name
	}
	at, name := key(a)
	other, otherName := key(b)
	return cmp.Or(at.Compare(other), strings.Compare(name, otherName))
}

// UsedEnv is the names of the add-ons of provider, when InstalledEngines has
// them. It is for a caller who may not see the add-on type.
func UsedEnv(apps []*ct.App, provider string) *AddonEnv {
	for _, app := range apps {
		spec := AddonFromApp(app)
		if !spec.MatchesType(provider) {
			continue
		}
		e, ok := spec.engine()
		if !ok || !slices.ContainsFunc(InstalledEngines(apps), func(used resname.Engine) bool { return reflect.DeepEqual(used, e) }) {
			return nil
		}
		return &AddonEnv{Prefix: e.Prefix, Conventional: e.URL, Instance: e.Instance, Client: e.Client}
	}
	return nil
}

// useDashboardEnv takes the names that only dashboard.resource.env has.
func (a *AddonSpec) useDashboardEnv(d *DashboardSpec) {
	if a.Env == nil || resname.BuiltIn(a.Env.Prefix) || d == nil || d.Resource == nil {
		return
	}
	env, r := *a.Env, d.Resource
	if len(env.Instance) == 0 {
		env.Instance = r.Env.Instance
	}
	if len(env.Client) == 0 {
		env.Client = r.Env.Client
	}
	a.Env = &env
}

// validateEnv is the one rule for the names in addon.env, and for those that
// dashboard.resource.env has in place of them: they are the plugin's own.
func (m *Manifest) validateEnv() error {
	if m.Addon == nil || m.Addon.Env == nil || m.Addon.Env.Prefix == "" {
		return nil
	}
	env := m.Addon.Env
	if resname.BuiltIn(env.Prefix) {
		for _, p := range mustOfficial().Plugins {
			if p.Addon == nil || p.Addon.Env == nil || p.Addon.Env.Prefix != env.Prefix {
				continue
			}
			if !m.Addon.MatchesType(p.Addon.Type) {
				return fmt.Errorf("%s: addon.env.prefix %q belongs to %s", ManifestName, env.Prefix, p.Addon.Type)
			}
			if url := p.Addon.Env.Conventional; env.Conventional != "" && env.Conventional != url {
				return fmt.Errorf("%s: addon.env.conventional %q must be %s", ManifestName, env.Conventional, url)
			}
		}
		return nil
	}
	spec := *m.Addon
	spec.useDashboardEnv(m.Dashboard)
	var bad *resname.NameError
	if !errors.As(spec.Env.engine().Check(), &bad) {
		return nil
	}
	block := "addon.env."
	if bad.Field == "instance" && len(env.Instance) == 0 || bad.Field == "client" && len(env.Client) == 0 {
		block = "dashboard.resource.env."
	}
	return fmt.Errorf("%s: %s%w", ManifestName, block, bad)
}

// refuseTakenEnv refuses a manifest that names variables of an installed
// plugin: the one that was installed first keeps them. own is the app of m, or
// nil.
func (in *Installer) refuseTakenEnv(m *Manifest, own *ct.App) error {
	if m.Addon == nil {
		return nil
	}
	spec := *m.Addon
	spec.useDashboardEnv(m.Dashboard)
	e, ok := spec.engine()
	if !ok {
		return nil
	}
	apps, err := in.Client.AppList()
	if err != nil {
		return fmt.Errorf("list the installed plugins: %w", err)
	}
	for _, app := range apps {
		if app == nil || own != nil && (app.ID == own.ID || byInstall(own, app) < 0) {
			continue
		}
		if other, ok := AddonFromApp(app).engine(); ok && other.Check() == nil && e.Overlaps(other) {
			return fmt.Errorf("%s: addon.env names variables of the installed plugin %s", ManifestName, app.Name)
		}
	}
	return nil
}
