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
	"github.com/randy-girard/flynn/pkg/dbruntime"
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
	return Engines(InstalledAddons(apps)...)
}

// InstalledAddons are the add-ons of the plugins in apps, the one that was
// installed first at the front. Two can have one type when an older flynn-host
// installed them: the first has it (NEW-166).
func InstalledAddons(apps []*ct.App) []AddonSpec {
	var specs []AddonSpec
	for _, app := range installOrder(apps) {
		if spec := AddonFromApp(app); spec != nil {
			specs = append(specs, *spec)
		}
	}
	return specs
}

// AddonOfProvider is the add-on of the plugin that serves the provider name.
func AddonOfProvider(apps []*ct.App, name string) *AddonSpec {
	return addonOfProvider(InstalledAddons(apps), name)
}

// addonOfProvider prefers the add-on that names the provider to one that only
// has the name as its type.
func addonOfProvider(specs []AddonSpec, name string) *AddonSpec {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, match := range []func(*AddonSpec) bool{
		func(a *AddonSpec) bool { return name != "" && a.Provider == name },
		func(a *AddonSpec) bool { return a.MatchesType(name) },
	} {
		for i := range specs {
			if match(&specs[i]) {
				return &specs[i]
			}
		}
	}
	return nil
}

// installOrder is apps in the order of the installs. The controller lists the
// newest first.
func installOrder(apps []*ct.App) []*ct.App {
	apps = slices.Clone(apps)
	slices.SortStableFunc(apps, byInstall)
	return apps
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
	e, ok := AddonOfProvider(apps, provider).engine()
	if !ok || !slices.ContainsFunc(InstalledEngines(apps), func(used resname.Engine) bool { return reflect.DeepEqual(used, e) }) {
		return nil
	}
	return &AddonEnv{Prefix: e.Prefix, Conventional: e.URL, Instance: e.Instance, Client: e.Client}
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

// validateBuiltinOnly refuses what works for the engines that Flynn knows only:
// the sizes of the cluster's catalog (pkg/dbruntime) and addons:expose
// (pkg/resourceexpose). Every create or expose would fail (NEW-162).
func (a *AddonSpec) validateBuiltinOnly() error {
	if a == nil {
		return nil
	}
	if rt := a.Runtimes; rt != nil && rt.Source == "catalog" {
		if _, err := dbruntime.NormalizeEngine(rt.Engine); err != nil {
			return fmt.Errorf("%s: addon.runtimes.engine %q has no sizes in Flynn's catalog (%s); name the sizes of the plugin with \"source\": \"list\"", ManifestName, rt.Engine, strings.Join(dbruntime.Engines, ", "))
		}
	}
	if _, ok := a.engine(); ok && a.Supports(VerbExpose) {
		return fmt.Errorf("%s: addon.verbs: Flynn cannot expose an engine with an addon.env of its own; remove %q and addon.expose", ManifestName, VerbExpose)
	}
	return nil
}

// refuseTakenNames refuses a manifest that takes the add-on type, the provider
// or the variables of an installed plugin. own is the installed app of m, or nil.
func (in *Installer) refuseTakenNames(m *Manifest, own *ct.App) error {
	if m.Addon == nil && m.Provider == nil {
		return nil
	}
	apps, err := in.Client.AppList()
	if err != nil {
		return fmt.Errorf("list the installed plugins: %w", err)
	}
	var others []*ct.App
	for _, app := range installOrder(apps) {
		if app != nil && app.Plugin() && (own == nil || app.ID != own.ID) {
			others = append(others, app)
		}
	}
	if err := m.refuseTakenType(own, others); err != nil {
		return err
	}
	return m.refuseTakenEnv(own, others)
}

// refuseTakenType refuses a type, an alias or a provider of another plugin:
// addons:create goes by them. A name that own has already stays possible, so an
// update works where an older flynn-host installed two plugins with one type.
func (m *Manifest) refuseTakenType(own *ct.App, others []*ct.App) error {
	var had []string
	if own != nil {
		had = typeNames(AddonFromApp(own), RecordFromApp(own).Provider)
	}
	for _, name := range typeNames(m.Addon, m.Record().Provider) {
		if slices.Contains(had, name) {
			continue
		}
		for _, app := range others {
			if slices.Contains(typeNames(AddonFromApp(app), RecordFromApp(app).Provider), name) {
				return fmt.Errorf("%s: the add-on type or provider %q belongs to the installed plugin %s; two plugins cannot have the same one", ManifestName, name, app.Name)
			}
		}
	}
	return nil
}

// typeNames is every name that leads to an add-on type or its provider.
func typeNames(a *AddonSpec, provider string) []string {
	var names []string
	if a != nil {
		names = append([]string{a.Type, a.Provider}, a.Aliases...)
	}
	if provider = strings.ToLower(strings.TrimSpace(provider)); provider != "" {
		names = append(names, provider)
	}
	return names
}

// refuseTakenEnv refuses variables of another plugin. Of two that have the same
// ones already, the one that was installed first keeps them and can be updated.
func (m *Manifest) refuseTakenEnv(own *ct.App, others []*ct.App) error {
	if m.Addon == nil {
		return nil
	}
	spec := *m.Addon
	spec.useDashboardEnv(m.Dashboard)
	e, ok := spec.engine()
	if !ok {
		return nil
	}
	had, ok := AddonFromApp(own).engine()
	ok = ok && had.Check() == nil
	for _, app := range others {
		other, valid := AddonFromApp(app).engine()
		if !valid || other.Check() != nil || !e.Overlaps(other) {
			continue
		}
		if ok && byInstall(own, app) < 0 && had.Overlaps(other) {
			continue
		}
		return fmt.Errorf("%s: addon.env names variables of the installed plugin %s", ManifestName, app.Name)
	}
	return nil
}
