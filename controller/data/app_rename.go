package data

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// Renaming an app (NEW-59). Since CORE-17 a user app may only declare
// discoverd services named "<app>" or "<app>-*", in the controller when a
// release is created and in flynn-host when a job starts. Service names live
// in releases (ProcessType.Service, port services) and in routes, so a
// rename has to keep them consistent:
//
//   - If the current release, or a release that still has processes scaled
//     up, declares a service named after the old name, the rename is
//     refused. Rewriting it would need a new release and a deploy, and the
//     routes would point at no backends until that deploy finished.
//   - Otherwise the rename goes ahead and every live route of the app whose
//     service is named after the old name is moved to the new name in the
//     same transaction. Nothing serves those names yet, so no traffic is
//     lost; the next push (which names its web service after the new name)
//     is routed, and nobody who later takes the old name receives this
//     app's traffic.

// renamedServices maps those of the services that belong to the app under its old
// name to their names under the new one. "<old>" and "<old>-*" belong to it,
// unless a more specific existing app owns them ("shop-admin-web" belongs to an
// app "shop-admin", not to "shop").
func renamedServices(tx *postgres.DBTx, appID, oldName, newName string, services []string) (map[string]string, error) {
	out := map[string]string{}
	var named []string
	for _, service := range services {
		if service == oldName || strings.HasPrefix(service, oldName+"-") {
			named = append(named, service)
		}
	}
	if len(named) == 0 {
		return out, nil
	}
	names := slices.DeleteFunc(ownerNames(named), func(name string) bool { return len(name) <= len(oldName) })
	owners, err := ownersNamed(tx, names)
	if err != nil {
		return nil, err
	}
	// The app itself can have the new name already.
	for name, app := range owners.named {
		if app.ID == appID {
			delete(owners.named, name)
		}
	}
	for _, service := range named {
		if owners.of(service) == nil {
			out[service] = newName + service[len(oldName):]
		}
	}
	return out, nil
}

// releaseRenameConflicts lists the services named after oldName that the
// app's current release, or a release with processes still scaled up,
// declares. It counts a service that a more specific app owns too: that app can go,
// and the job stays (NEW-246).
func releaseRenameConflicts(tx *postgres.DBTx, app *ct.App) ([]string, error) {
	rows, err := tx.Query(`
SELECT r.processes FROM releases r
WHERE r.app_id = $1 AND r.deleted_at IS NULL AND (
  r.release_id::text = $2 OR EXISTS (
    SELECT 1 FROM formations f, jsonb_each_text(COALESCE(f.processes, '{}'::jsonb)) p
    WHERE f.app_id = r.app_id AND f.release_id = r.release_id AND f.deleted_at IS NULL
      AND p.value ~ '^[0-9]+$' AND p.value::bigint > 0))`, app.ID, app.ReleaseID)
	if err != nil {
		return nil, err
	}
	conflicts := map[string]struct{}{}
	add := func(service string) {
		if service == app.Name || strings.HasPrefix(service, app.Name+"-") {
			conflicts[service] = struct{}{}
		}
	}
	for rows.Next() {
		var procs map[string]ct.ProcessType
		if err := rows.Scan(&procs); err != nil {
			rows.Close()
			return nil, err
		}
		for _, proc := range procs {
			add(proc.Service)
			for _, p := range proc.Ports {
				if p.Service != nil {
					add(p.Service.Name)
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(conflicts)), nil
}

// checkRename refuses a rename that would leave live releases declaring
// services the app no longer owns.
func checkRename(tx *postgres.DBTx, app *ct.App, newName string) error {
	if app.System() {
		return nil
	}
	conflicts, err := releaseRenameConflicts(tx, app)
	if err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	quoted := make([]string, len(conflicts))
	for i, c := range conflicts {
		quoted[i] = fmt.Sprintf("%q", c)
	}
	return ct.ValidationError{
		Field: "name",
		Message: fmt.Sprintf(
			"cannot change from %q to %q: its release declares the services %s, and an app may only use services named %q or %q, so the next push, deploy or job restart would be refused. Create a new app named %q and deploy there instead",
			app.Name, newName, strings.Join(quoted, ", "), newName, newName+"-*", newName),
	}
}

// movedRouteError refuses a rename that would lead a route of the app to service.
func movedRouteError(oldName, newName, service string) error {
	return ct.ValidationError{Field: "name", Message: fmt.Sprintf(
		"cannot change from %q to %q: a route of the app moves to the new name too, and the service %q belongs to another app. Delete the route or change its service first",
		oldName, newName, service)}
}

// moveRenamedRoutes points the app's live routes at the services' new names and
// returns these. The caller must lock them (lockServices). It refuses the services that
// the controller gives to no route of a tenant, whether an app owns them or not: those of
// the platform and of the plugins.
func (r *AppRepo) moveRenamedRoutes(tx *postgres.DBTx, app *ct.App, oldName, newName string) ([]string, error) {
	if app.System() {
		return nil, nil
	}
	var moves []appRoute
	var services []string
	for _, typ := range []string{"http", "tcp"} {
		rows, err := tx.Query(fmt.Sprintf(`SELECT id, service FROM %s_routes WHERE parent_ref = $1 AND deleted_at IS NULL`, typ), ct.RouteParentRefPrefix+app.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			m := appRoute{typ: typ, appID: app.ID}
			if err := rows.Scan(&m.id, &m.service); err != nil {
				rows.Close()
				return nil, err
			}
			moves = append(moves, m)
			services = append(services, m.service)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	renamed, err := renamedServices(tx, app.ID, oldName, newName, services)
	if err != nil || len(renamed) == 0 {
		return nil, err
	}
	plugins, err := pluginReleases(tx)
	if err != nil {
		return nil, err
	}
	for _, next := range renamed {
		if netpolicy.SystemServiceName(next) || slices.ContainsFunc(plugins, func(p PluginRelease) bool {
			return slices.Contains(p.Release.ServiceNames(), next)
		}) {
			return nil, movedRouteError(oldName, newName, next)
		}
	}
	// "old-new-web" can become "old-new-new-web" while "old-web" becomes "old-new-web".
	// The one that others move to goes first: the routes of one service must have the
	// same settings at each step.
	slices.SortStableFunc(moves, func(a, b appRoute) int {
		if len(newName) > len(oldName) {
			a, b = b, a
		}
		return len(a.service) - len(b.service)
	})
	for _, m := range moves {
		next, owned := renamed[m.service]
		if !owned {
			continue
		}
		if err := setRouteService(tx, m, next); err != nil {
			return nil, err
		}
	}
	return slices.Sorted(maps.Values(renamed)), nil
}

// appRoute is a route and its app, which is "" when there is no such app.
type appRoute struct{ typ, id, service, appID string }

// setRouteService leads a route to another service, and tells the routers.
func setRouteService(tx *postgres.DBTx, r appRoute, service string) error {
	if err := tx.Exec(fmt.Sprintf(`UPDATE %s_routes SET service = $2, updated_at = now() WHERE id = $1`, r.typ), r.id, service); err != nil {
		return err
	}
	scan := scanHTTPRoute
	if r.typ == "tcp" {
		scan = scanTCPRoute
	}
	route, err := scan(secretsOf(tx), tx.QueryRow(r.typ+"_route_select", r.id))
	if err != nil {
		return err
	}
	return createEventOfRoute(tx, route, r.appID, ct.EventTypeRoute)
}
