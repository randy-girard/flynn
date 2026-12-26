package plugin

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

// engine is the names of addon.env for attach, detach and destroy. ok is false
// for a type that names none, and for one with the names of an engine that
// flynn has rules for.
func (a *AddonSpec) engine() (e resname.Engine, ok bool) {
	if a == nil || a.Backend != BackendResource || a.Env == nil || a.Env.Prefix == "" || resname.BuiltIn(a.Env.Prefix) {
		return e, false
	}
	e = resname.Engine{Prefix: a.Env.Prefix, Instance: a.Env.Instance, URL: a.Env.Conventional, Client: a.Env.Client}
	if len(e.Instance) == 0 {
		e.Instance = []string{strings.TrimSuffix(e.Prefix, "_")}
	}
	return e, true
}

// Engines are the engines that these add-on types describe. A manifest that
// claims names of another engine or of Flynn is left out. Installing one is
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
	return Engines(c.Addons...)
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

// validateEnv refuses addon.env with names that are not the plugin's own.
func (m *Manifest) validateEnv() error {
	if m.Addon == nil || m.Addon.Env == nil || m.Addon.Backend != BackendResource {
		return nil
	}
	spec := *m.Addon
	spec.useDashboardEnv(m.Dashboard)
	if resname.BuiltIn(spec.Env.Prefix) {
		for _, p := range mustOfficial().Plugins {
			if p.Addon != nil && p.Addon.Env != nil && p.Addon.Env.Prefix == spec.Env.Prefix && !spec.MatchesType(p.Addon.Type) {
				return fmt.Errorf("%s: addon.env.prefix %s belongs to %s", ManifestName, spec.Env.Prefix, p.Addon.Type)
			}
		}
		return nil
	}
	if e, ok := spec.engine(); ok {
		if err := e.Check(); err != nil {
			return fmt.Errorf("%s: addon.env: %w", ManifestName, err)
		}
	}
	return nil
}

// refuseTakenEnv refuses a manifest that names variables of an installed
// plugin. With both installed neither would work. own is the app of m, or nil.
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
		return err
	}
	for _, app := range apps {
		if app == nil || own != nil && app.ID == own.ID {
			continue
		}
		if other, ok := AddonFromApp(app).engine(); ok && e.Overlaps(other) {
			return fmt.Errorf("%s: addon.env names variables of the installed plugin %s", ManifestName, app.Name)
		}
	}
	return nil
}
