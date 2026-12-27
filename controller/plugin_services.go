package main

import (
	"fmt"
	"strings"

	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// The controller calls a plugin at http://<service>.discoverd and tells it who
// the user is (forwardToPlugin). The service is not always named after the
// plugin's app: pipeline-plugin serves "pipeline". A user app of that name
// would own the service too, and discoverd would send some calls there
// (NEW-92).

// pluginServices maps every service that an installed plugin's current release
// declares to the plugin app.
func (c *controllerAPI) pluginServices() (map[string]*ct.App, error) {
	plugins, err := c.appRepo.PluginReleases()
	if err != nil {
		return nil, err
	}
	out := map[string]*ct.App{}
	for _, p := range plugins {
		for _, name := range p.Release.ServiceNames() {
			out[name] = p.App
		}
	}
	return out, nil
}

// pluginServiceError refuses names that are a service of an installed plugin,
// unless the caller is a cluster admin. what is the kind of name, for the
// message.
func (c *controllerAPI) pluginServiceError(ctx context.Context, what string, names ...string) error {
	if len(names) == 0 || routeServiceCallerIsAdmin(authz.TokenFromContext(ctx)) {
		return nil
	}
	services, err := c.pluginServices()
	if err != nil {
		return err
	}
	for _, name := range names {
		if p := services[strings.TrimSpace(name)]; p != nil {
			return httphelper.JSONError{
				Code:    httphelper.ForbiddenErrorCode,
				Message: fmt.Sprintf("%s %q is a service of the plugin %s: use another name", what, name, p.Name),
			}
		}
	}
	return nil
}

// appNameError refuses a name for an app of a tenant when something else answers
// on it: a plugin (pluginServiceError), or a database instance, which has the
// name that it took over in a failover (NEW-174) and every "<app>-*" name.
func (c *controllerAPI) appNameError(ctx context.Context, name string) error {
	if routeServiceCallerIsAdmin(authz.TokenFromContext(ctx)) {
		return nil
	}
	name = strings.TrimSpace(name)
	if err := c.pluginServiceError(ctx, "app name", name); err != nil {
		return err
	}
	owner, err := c.lookupServiceOwnerApp(name)
	if err != nil || owner == nil || owner.Name == name || !databaseInstance(owner) {
		return err
	}
	// The message does not name the instance: it can be another account's.
	return ct.ValidationError{Field: "name", Message: "belongs to a database: use another name"}
}

// databaseInstance tells whether a plugin made app for one resource. The
// databases that all apps share have reserved names (mongodb).
func databaseInstance(app *ct.App) bool {
	return app.Datastore() && !app.Plugin() && !utils.ReservedAppName(app.Name)
}

// pluginServiceTaken returns the user app that may also serve service, which
// belongs to pluginApp: one with its name, of which a release declares it. Such
// an app is older than the plugin. A job of an old release can still run.
func (c *controllerAPI) pluginServiceTaken(pluginApp *ct.App, service string) (*ct.App, error) {
	owner, err := c.lookupServiceOwnerApp(service)
	if err != nil || owner == nil || owner.ID == pluginApp.ID || owner.System() {
		return nil, err
	}
	releases, err := c.releaseRepo.AppList(owner.ID)
	if err != nil {
		return nil, err
	}
	for _, rel := range releases {
		if releaseDeclaresService(rel, service) {
			return owner, nil
		}
	}
	return nil, nil
}
