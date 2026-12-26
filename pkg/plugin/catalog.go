package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/resname"
)

// catalogSource is the controller surface LoadCatalog needs. The full
// controller.Client satisfies it; tests can stub just these two calls.
type catalogSource interface {
	AppList() ([]*ct.App, error)
	ProviderList() ([]*ct.Provider, error)
}

// Catalog is the cluster's installed plugin CLI commands published on the
// user flynn CLI. Resource-provider and scheduler plugins are included;
// kind: app system plugins are not unless cli.user is true.
type Catalog struct {
	Commands []CLI `json:"commands"`
	// Addons are in the order of the installs. Of two with one type the first
	// has it (AddonByType). The other is there for its names (Engines).
	Addons []AddonSpec `json:"addons,omitempty"`
	// AttachedEnv has only the names of add-ons that are attached to an app of
	// the caller, when the caller may not see the add-on type.
	AttachedEnv []AddonEnv `json:"attached_env,omitempty"`
}

func (c *Catalog) HasCommand(name string) bool {
	return c.Lookup(name) != nil
}

func (c *Catalog) Lookup(name string) *CLI {
	if c == nil {
		return nil
	}
	for i := range c.Commands {
		if c.Commands[i].Command == name {
			return &c.Commands[i]
		}
	}
	return nil
}

// AddonByType returns the installed add-on type, including aliases.
func (c *Catalog) AddonByType(name string) *AddonSpec {
	if c == nil {
		return nil
	}
	for i := range c.Addons {
		if c.Addons[i].MatchesType(name) {
			return &c.Addons[i]
		}
	}
	return nil
}

// AddonByProvider returns the resource-backend add-on for a provider name.
func (c *Catalog) AddonByProvider(name string) *AddonSpec {
	if c == nil {
		return nil
	}
	return addonOfProvider(slices.DeleteFunc(slices.Clone(c.Addons), func(a AddonSpec) bool { return a.Backend != BackendResource }), name)
}

// SupportsVerb reports whether any installed add-on declares verb.
func (c *Catalog) SupportsVerb(verb string) bool {
	if c == nil {
		return false
	}
	for i := range c.Addons {
		if c.Addons[i].Supports(verb) {
			return true
		}
	}
	return false
}

func (c *Catalog) HasProvider(name string) bool {
	if c == nil {
		return false
	}
	for _, cmd := range c.Commands {
		if cmd.Command == name {
			return true
		}
	}
	return false
}

// userCatalogSource is GET /plugin-catalog. The controller client decodes
// into out; it cannot import this package.
type userCatalogSource interface {
	GetPluginCatalog(out interface{}) error
}

var _ userCatalogSource = controller.Client(nil)

// LoadCatalog is the plugin commands and add-on types the caller may use on
// the laptop flynn CLI (UserVisible plugins). It asks the controller for
// GET /plugin-catalog: a tenant's GET /apps lists only its own apps, never
// plugin apps, so a catalog built from it is empty. A controller that has no
// such route (404, or 403 for a user token) gets the old app-list catalog.
func LoadCatalog(client catalogSource) (*Catalog, error) {
	if src, ok := client.(userCatalogSource); ok {
		if cat, err := userCatalog(src); cat != nil || err != nil {
			return cat, err
		}
	}
	return loadCatalog(client, false)
}

// userCatalog is nil without an error when the controller has no such route.
func userCatalog(src userCatalogSource) (*Catalog, error) {
	var cat Catalog
	err := src.GetPluginCatalog(&cat)
	if err == nil {
		return &cat, nil
	}
	if catalogRouteMissing(err) {
		return nil, nil
	}
	return nil, err
}

// ErrNoEngine is that no installed plugin names the variables of an add-on.
var ErrNoEngine = errors.New("no installed plugin names the variables of this add-on (addon.env in its manifest)")

// EnginesFor are the engines of the installed plugins, for a resource with this
// env. It asks the controller only when flynn does not know the engine by
// itself. Then one of the engines is that of the resource, or the error is
// ErrNoEngine: without the names an app would get nothing, and a detach would
// take what another add-on needs.
func EnginesFor(client any, env map[string]string) (resname.Engines, error) {
	if !resname.NeedsEngines(env) {
		return nil, nil
	}
	src, ok := client.(userCatalogSource)
	if !ok {
		return nil, ErrNoEngine
	}
	cat, err := userCatalog(src)
	if err != nil {
		return nil, fmt.Errorf("read the plugin catalog: %w", err)
	}
	engines := cat.Engines() // none from a controller without the catalog
	if name, _ := engines.Identity(env); name == "" {
		return nil, ErrNoEngine
	}
	return engines, nil
}

func catalogRouteMissing(err error) bool {
	if errors.Is(err, controller.ErrNotFound) {
		return true
	}
	var jsonErr httphelper.JSONError
	if errors.As(err, &jsonErr) {
		switch jsonErr.Code {
		case httphelper.NotFoundErrorCode, httphelper.ForbiddenErrorCode:
			return true
		}
	}
	return false
}

// UserCatalog is the GET /plugin-catalog body: the catalog LoadCatalog used
// to build from every app and provider, less what allow refuses. A provider
// allow refuses drops out with the add-on type and the CLI of the plugin app
// that serves it, so a tenant is not shown a type addons:create would
// refuse. A nil allow keeps every provider.
func UserCatalog(apps []*ct.App, providers []*ct.Provider, allow func(*ct.Provider) bool) *Catalog {
	if allow == nil {
		return catalogFromOpts(apps, providers, false)
	}
	refused := map[string]struct{}{}
	var allowed []*ct.Provider
	for _, p := range providers {
		if p == nil {
			continue
		}
		if !allow(p) {
			refused[strings.ToLower(p.Name)] = struct{}{}
			continue
		}
		allowed = append(allowed, p)
	}
	var kept []*ct.App
	for _, app := range apps {
		if app == nil || !app.Plugin() {
			continue
		}
		if _, ok := refused[strings.ToLower(appProvider(app))]; ok {
			continue
		}
		kept = append(kept, app)
	}
	return catalogFromOpts(kept, allowed, false)
}

// appProvider is the resource provider a plugin app serves, or "".
func appProvider(app *ct.App) string {
	if spec := AddonFromApp(app); spec != nil && spec.Backend == BackendResource && spec.Provider != "" {
		return spec.Provider
	}
	return RecordFromApp(app).Provider
}

// LoadHostCatalog lists every plugin CLI, including kind: app system plugins
// that are not on the user flynn CLI. flynn-host uses this for cluster-scoped
// operator commands.
func LoadHostCatalog(client catalogSource) (*Catalog, error) {
	return loadCatalog(client, true)
}

func loadCatalog(client catalogSource, allPlugins bool) (*Catalog, error) {
	apps, err := client.AppList()
	if err != nil {
		return nil, err
	}
	providers, err := client.ProviderList()
	if err != nil {
		return catalogFromOpts(apps, nil, allPlugins), nil
	}
	return catalogFromOpts(apps, providers, allPlugins), nil
}

func catalogFrom(apps []*ct.App, providers []*ct.Provider) *Catalog {
	return catalogFromOpts(apps, providers, false)
}

func catalogFromOpts(apps []*ct.App, providers []*ct.Provider, allPlugins bool) *Catalog {
	cat := &Catalog{}
	cat.Addons = InstalledAddons(apps)
	seen := map[string]struct{}{}

	// The first of two plugins with one type has the command too.
	for _, app := range installOrder(apps) {
		if app == nil || !app.Plugin() {
			continue
		}
		raw := app.Meta[MetaPluginCLI]
		if raw == "" {
			continue
		}
		var cli CLI
		if err := json.Unmarshal([]byte(raw), &cli); err != nil || cli.Command == "" {
			continue
		}
		kind := app.Meta[MetaPluginKind]
		if kind == "" {
			kind = RecordFromApp(app).Kind
		}
		if !allPlugins && !cli.UserVisible(kind) {
			continue
		}
		if _, ok := seen[cli.Command]; ok {
			continue
		}
		seen[cli.Command] = struct{}{}
		cli.App = app.Name
		cat.Commands = append(cat.Commands, cli)
	}

	if allPlugins {
		return cat
	}

	for _, p := range providers {
		if p == nil || p.Name == "" {
			continue
		}
		if _, ok := seen[p.Name]; ok {
			continue
		}
		// Providers without a cli block still unlock a same-named flynn command
		// for compiled-in handlers. Fully extracted plugins must stamp a
		// runnable CLI spec (doc + actions) at install.
		seen[p.Name] = struct{}{}
		cat.Commands = append(cat.Commands, CLI{Command: p.Name})
	}
	return cat
}

// CorePluginCommands are compiled-in flynn handlers for plugins that are not
// yet fully extracted. Every first-party appliance CLI now lives on the plugin
// and is fetched from the cluster catalog after flynn-host plugin:install.
var CorePluginCommands []string

func IsCorePluginCommand(name string) bool {
	for _, cmd := range CorePluginCommands {
		if cmd == name {
			return true
		}
	}
	return false
}

func CLIFromApp(app *ct.App) *CLI {
	if app == nil || app.Meta == nil {
		return nil
	}
	raw := app.Meta[MetaPluginCLI]
	if raw == "" {
		return nil
	}
	var cli CLI
	if err := json.Unmarshal([]byte(raw), &cli); err != nil {
		return nil
	}
	return &cli
}
