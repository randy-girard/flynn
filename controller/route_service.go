package main

import (
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"golang.org/x/net/context"
)

// Flynn discoverd names for user process types are:
//
//   - gitreceive / buildpack: appName+"-"+type for type "web" and types
//     ending in "-web" (so myapp-web, myapp-admin-web)
//   - docker / container deploys: always appName+"-web", even when the
//     process type is "app"
//
// System apps often register the app name itself (controller, dashboard,
// postgres) or a related name (postgres-api, controller-scheduler,
// status-web). Cluster admins still create those routes; app-scoped
// tokens may not.

type routeServiceDenied string

func (e routeServiceDenied) Error() string { return string(e) }

const (
	errRouteServiceNotOwned routeServiceDenied = "route service must belong to this app"
	errRouteServiceSystem   routeServiceDenied = "cannot create a route to a system app service"
)

// routeServiceMatchesApp reports whether service is owned by appName under
// SEC-007: it matches ^<appName>- (the default <app>-<type> discoverd name)
// or is declared on the current release's process types (ProcessType.Service
// or a port's host.Service.Name).
func routeServiceMatchesApp(appName, service string, release *ct.Release) bool {
	if service == "" || appName == "" {
		return false
	}
	if strings.HasPrefix(service, appName+"-") {
		return true
	}
	return releaseDeclaresService(release, service)
}

func releaseDeclaresService(release *ct.Release, service string) bool {
	if release == nil {
		return false
	}
	for _, proc := range release.Processes {
		if proc.Service == service {
			return true
		}
		for _, p := range proc.Ports {
			if p.Service != nil && p.Service.Name == service {
				return true
			}
		}
	}
	return false
}

func platformAppOwnsService(service string) bool {
	for _, name := range ct.ServiceOwnerNames(service) {
		if authz.IsPlatformAppName(name) {
			return true
		}
	}
	return false
}

func routeServiceCallerIsAdmin(tok *authorizer.Token) bool {
	return tok != nil && tok.HasClusterAdmin()
}

func (c *controllerAPI) currentAppRelease(app *ct.App) (*ct.Release, error) {
	if app == nil || app.ReleaseID == "" {
		return nil, nil
	}
	release, err := c.appRepo.GetRelease(app.ID)
	if err == data.ErrNotFound {
		return nil, nil
	}
	return release, err
}

// lookupServiceOwnerApp returns the app that most specifically owns service
// (longest matching app name), or nil if none exists. A name that a database
// serves for a deleted app is owned by that database, also when a user app got
// the name later.
func (c *controllerAPI) lookupServiceOwnerApp(service string) (*ct.App, error) {
	owners, err := c.appRepo.ServiceOwners(service)
	return owners[service], err
}

func (c *controllerAPI) routeServiceOwnershipError(ctx context.Context, app *ct.App, service string) error {
	if routeServiceCallerIsAdmin(authz.TokenFromContext(ctx)) {
		return nil
	}
	if err := c.pluginServiceError(ctx, "service", service); err != nil {
		return err
	}
	release, err := c.currentAppRelease(app)
	if err != nil {
		return err
	}
	if !routeServiceMatchesApp(app.Name, service, release) {
		return errRouteServiceNotOwned
	}
	owner, err := c.lookupServiceOwnerApp(service)
	if err != nil {
		return err
	}
	if owner != nil && owner.ID != app.ID {
		if owner.System() {
			return errRouteServiceSystem
		}
		return errRouteServiceNotOwned
	}
	if owner == nil && platformAppOwnsService(service) && !authz.IsPlatformAppName(app.Name) {
		return errRouteServiceSystem
	}
	// No release of a user app may declare one of these (releaseServiceError).
	if !app.System() && netpolicy.SystemServiceName(service) {
		return errRouteServiceSystem
	}
	return nil
}

// routeOwner is the app whose services a route of the caller may lead to, or nil for
// a cluster admin, who may use any (RouteRepo.AddOwned).
func (c *controllerAPI) routeOwner(ctx context.Context) *ct.App {
	if routeServiceCallerIsAdmin(authz.TokenFromContext(ctx)) {
		return nil
	}
	return c.getApp(ctx)
}

// enforceRouteServiceOwnership rejects non-admin callers whose route.Service
// is not this app's discoverd name. Returns false if the handler should stop.
func (c *controllerAPI) enforceRouteServiceOwnership(ctx context.Context, w http.ResponseWriter, app *ct.App, service string) bool {
	err := c.routeServiceOwnershipError(ctx, app, service)
	if err == nil {
		return true
	}
	switch err {
	case errRouteServiceNotOwned, errRouteServiceSystem:
		httphelper.Forbidden(w, err.Error())
		return false
	default:
		respondWithError(w, err)
		return false
	}
}
