package data

import (
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	router "github.com/randy-girard/flynn/router/types"
)

// IncludedHTTPRouteDomain is the cluster hostname created with a user app.
func IncludedHTTPRouteDomain(appName, defaultDomain string) string {
	appName = strings.TrimSpace(appName)
	defaultDomain = strings.TrimSpace(defaultDomain)
	if appName == "" || defaultDomain == "" {
		return ""
	}
	return appName + "." + defaultDomain
}

// HTTPRoutePath normalizes an empty HTTP path to "/".
func HTTPRoutePath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

// IsIncludedHTTPRoute reports whether route is the undeletable cluster hostname
// for app ({app}.{DEFAULT_ROUTE_DOMAIN} at path /).
func IsIncludedHTTPRoute(route *router.Route, app *ct.App, defaultDomain string) bool {
	if route == nil || app == nil || app.System() {
		return false
	}
	want := IncludedHTTPRouteDomain(app.Name, defaultDomain)
	if want == "" {
		return false
	}
	typ := route.Type
	if typ == "" {
		typ = "http"
	}
	if typ != "http" {
		return false
	}
	if HTTPRoutePath(route.Path) != "/" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(route.Domain), want)
}

// MarkIncludedRoutes sets Route.Included on each matching route.
func MarkIncludedRoutes(app *ct.App, defaultDomain string, routes ...*router.Route) {
	for _, route := range routes {
		if route == nil {
			continue
		}
		route.Included = IsIncludedHTTPRoute(route, app, defaultDomain)
	}
}

// DefaultDomain is the hostname suffix for new app routes. An operator override
// in cluster_settings wins; otherwise this is DEFAULT_ROUTE_DOMAIN from the
// controller environment, which defaults to the Flynn cluster domain.
func (r *AppRepo) DefaultDomain() string {
	if r == nil {
		return ""
	}
	if r.db != nil {
		var override string
		err := r.db.QueryRow(`SELECT app_domain FROM cluster_settings WHERE id = 1`).Scan(&override)
		if err == nil {
			if d := strings.TrimSpace(override); d != "" {
				return d
			}
		}
	}
	return r.defaultDomain
}

func (r *AppRepo) newIncludedRoute(app *ct.App, domain string) *router.Route {
	return (&router.HTTPRoute{
		ParentRef:     ct.RouteParentRefPrefix + app.ID,
		Domain:        IncludedHTTPRouteDomain(app.Name, domain),
		Service:       app.Name + "-web",
		DrainBackends: true,
	}).ToRoute()
}

// IsIncludedRoute is IsIncludedHTTPRoute for the domains of this cluster. An app from
// before "flynn-host domain:apps" keeps its hostname under the cluster domain, which is
// the included one until the app has one under the new domain (EDGE-59).
func (r *AppRepo) IsIncludedRoute(app *ct.App, route *router.Route) (bool, error) {
	domain := r.DefaultDomain()
	if IsIncludedHTTPRoute(route, app, domain) {
		return true, nil
	}
	if domain == r.defaultDomain || !IsIncludedHTTPRoute(route, app, r.defaultDomain) {
		return false, nil
	}
	var newer bool
	err := r.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM http_routes WHERE parent_ref = $1 AND lower(domain) = lower($2) AND path = '/' AND deleted_at IS NULL)`,
		ct.RouteParentRefPrefix+app.ID, IncludedHTTPRouteDomain(app.Name, domain)).Scan(&newer)
	return !newer, err
}

// EnsureIncludedRoute marks the included route in routes, all routes of app, and creates
// it when it is missing. System apps and a cluster without a domain are skipped.
func (r *AppRepo) EnsureIncludedRoute(app *ct.App, routes []*router.Route) ([]*router.Route, error) {
	domain := r.DefaultDomain()
	if app == nil || app.System() || domain == "" {
		MarkIncludedRoutes(app, domain, routes...)
		return routes, nil
	}
	for _, d := range []string{domain, r.defaultDomain} {
		for _, route := range routes {
			if IsIncludedHTTPRoute(route, app, d) {
				MarkIncludedRoutes(app, d, routes...)
				return routes, nil
			}
		}
	}
	route := r.newIncludedRoute(app, domain)
	if err := r.routes.AddOwned(route, app); err != nil {
		if err == ErrRouteConflict || err == ErrRouteServiceTaken {
			MarkIncludedRoutes(app, domain, routes...)
			return routes, nil
		}
		return routes, err
	}
	routes = append(routes, route)
	MarkIncludedRoutes(app, domain, routes...)
	return routes, nil
}
