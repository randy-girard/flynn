package main

import (
	"fmt"
	"net/http"

	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	router "github.com/randy-girard/flynn/router/types"
	"golang.org/x/net/context"
)

// ListOrphanRoutes is GET /cluster/orphan-routes: the routes that no app has, without
// their private keys. The router serves them, but they are outside of /apps/:id/routes.
// Controllers before CORE-27 let an update of a route take it from its app.
func (c *controllerAPI) ListOrphanRoutes(_ context.Context, w http.ResponseWriter, _ *http.Request) {
	routes, err := c.routeRepo.ListOrphans()
	if err != nil {
		respondWithError(w, err)
		return
	}
	out := make([]*router.Route, len(routes))
	for i, route := range routes {
		out[i] = omitRoutePrivateKey(route)
	}
	httphelper.JSON(w, 200, out)
}

// DeleteOrphanRoute is DELETE /routes/:routes_type/:routes_id. It removes no route of an
// app that exists: DELETE /apps/:id/routes/... knows which of them must stay.
func (c *controllerAPI) DeleteOrphanRoute(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	app, err := c.routeRepo.DeleteOrphan(params.ByName("routes_type"), params.ByName("routes_id"))
	switch {
	case err == data.ErrRouteNotFound:
		respondWithError(w, ErrNotFound)
	case err == data.ErrRouteInvalid:
		httphelper.ConflictError(w, "Route has dependent routes")
	case err != nil:
		respondWithError(w, err)
	case app != "":
		httphelper.ConflictError(w, fmt.Sprintf("the app %s has this route: remove it with flynn -a %s route:remove", app, app))
	default:
		w.WriteHeader(200)
	}
}
