package data

import (
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	router "github.com/randy-girard/flynn/router/types"
)

// ListOrphans lists the routes that name no app, or one that is not there (CORE-27-F1).
func (r *RouteRepo) ListOrphans() ([]*router.Route, error) {
	var routes []*router.Route
	for _, typ := range []string{"http", "tcp"} {
		var ids []string
		if err := r.db.QueryRow(typ + "_route_orphan_ids").Scan(&ids); err != nil {
			return nil, err
		}
		list := r.listHTTPByIDs
		if typ == "tcp" {
			list = r.listTCPByIDs
		}
		found, err := list(ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if route := found[id]; route != nil {
				routes = append(routes, route)
			}
		}
	}
	return routes, nil
}

// DeleteOrphan deletes a route that ListOrphans lists. For another one it only returns
// the name of its app.
func (r *RouteRepo) DeleteOrphan(typ, id string) (appName string, err error) {
	if typ != "http" && typ != "tcp" {
		return "", ErrRouteNotFound
	}
	tx, err := r.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var appID string
	var live bool
	err = tx.QueryRow(typ+"_route_app_for_update", id).Scan(&appID, &appName, &live)
	if err == pgx.ErrNoRows {
		return "", ErrRouteNotFound
	}
	if err != nil || live {
		return appName, err
	}
	scan := scanHTTPRoute
	if typ == "tcp" {
		scan = scanTCPRoute
	}
	route, err := scan(secretsOf(tx), tx.QueryRow(typ+"_route_select", id))
	if err != nil {
		return "", err
	}
	if err := tx.Exec(typ+"_route_delete", id); postgres.IsPostgresCode(err, postgres.RaiseException) {
		return "", ErrRouteInvalid
	} else if err != nil {
		return "", err
	}
	if err := createEventOfRoute(tx, route, appID, ct.EventTypeRouteDeletion); err != nil {
		return "", err
	}
	return "", tx.Commit()
}
