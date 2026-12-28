package data

import (
	"fmt"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// serviceNamesLock is the transaction advisory lock of the names that discoverd
// answers (NEW-190). The app frobdb-harbor may declare the service
// frobdb-harbor-48291, and a plugin may create an app with this name for an
// engine. Whoever asks for the service would then get the wrong one, and a
// route to it would lead to the engine. A release or a route takes the lock shared
// and looks at the apps, a new app takes it alone and looks at the releases and routes. So the second one of two always sees the first,
// also when both run at the same time.
//
// A transaction writes everything first and takes the lock as the last thing
// before it commits. So whoever has the lock waits for nothing else, and no two
// can wait for each other. All others wait for the lock, so what is done under it
// must be short and must not grow with what a tenant sends or has.
//
// An app of the system keeps the names that it had (apps.former_names) until it is
// deleted. An upgrade or a switchover of a database gives its name to another app,
// and back when it fails (NEW-199): no tenant can get the name in between, and what
// leads there is what a cluster admin made.
const serviceNamesLock int64 = 83420190

// checkBeforeNames runs the deferred checks of tx now and not at the commit, where tx has
// the lock: http_route_concurrency_check reads the routes once for each changed route.
func checkBeforeNames(tx *postgres.DBTx) error {
	return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE")
}

// Limits of a new release of an app that is not of the system. The part of a
// service name after the app is at most as long as a DNS label. The whole name can
// be longer, because the name of an app can.
const (
	maxReleaseServices = 500
	maxServiceSuffix   = 63
)

// checkServiceLimits refuses a new release with too many or too long service names.
// A release that exists already goes on working.
func checkServiceLimits(app *ct.App, release *ct.Release) error {
	if app.System() {
		return nil
	}
	services := release.ServiceNames()
	if len(services) > maxReleaseServices {
		return ct.ValidationError{Field: "processes", Message: fmt.Sprintf(
			"a release can declare at most %d services, this one has %d", maxReleaseServices, len(services))}
	}
	for _, service := range services {
		if n := len(service) - len(app.Name) - 1; n > maxServiceSuffix {
			return ct.ValidationError{Field: "processes", Message: fmt.Sprintf(
				"service %q may have at most %d characters after %q, and has %d", service[:len(app.Name)+20]+"...", maxServiceSuffix, app.Name+"-", n)}
		}
	}
	return nil
}

// lockReleaseServices locks the services of a new release and refuses one that
// belongs to another app.
func lockReleaseServices(tx *postgres.DBTx, release *ct.Release) error {
	services := release.ServiceNames()
	if len(services) == 0 {
		return nil
	}
	app, err := selectApp(tx, release.AppID, false)
	if err != nil {
		return err
	}
	if err := checkServiceLimits(app, release); err != nil {
		return err
	}
	taken, err := lockServices(tx, app, services...)
	if err != nil {
		return err
	}
	if taken != "" {
		return ct.ValidationError{Field: "processes", Message: fmt.Sprintf("service %q belongs to another app", taken)}
	}
	return nil
}

// lockServices locks services that app wants to use and returns the first one that
// belongs to another app, or an empty string. The apps of the system use what they
// want.
func lockServices(tx *postgres.DBTx, app *ct.App, services ...string) (taken string, err error) {
	if app.System() || len(services) == 0 {
		return "", nil
	}
	names := ownerNames(services)
	if err := checkBeforeNames(tx); err != nil {
		return "", err
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock_shared($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return "", err
	}
	owners, err := ownersNamed(tx, names)
	if err != nil {
		return "", err
	}
	for _, service := range services {
		if owner := owners.of(service); owner != nil && owner.ID != app.ID {
			return service, nil
		}
	}
	return "", nil
}

// ServiceOwners maps the services to the apps that own them: of the apps that may,
// the one with the longest name, or the one that serves that name (see serviceOwners).
// A service without an owner is not in the map.
func (r *AppRepo) ServiceOwners(services ...string) (map[string]*ct.App, error) {
	owners, err := ownersNamed(r.db, ownerNames(services))
	if err != nil {
		return nil, err
	}
	out := map[string]*ct.App{}
	for _, service := range services {
		if owner := owners.of(service); owner != nil {
			out[service] = owner
		}
	}
	return out, nil
}

// ownerNames lists the names of all apps that may own one of the services.
func ownerNames(services []string) []string {
	seen := map[string]struct{}{}
	names := []string{}
	for _, service := range services {
		for _, name := range ct.ServiceOwnerNames(service) {
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				names = append(names, name)
			}
		}
	}
	return names
}

// serviceOwners are the apps that have one of the names, and those of the system that
// had one or serve one for another app. After a failover that keeps the service name, the new primary
// of a database answers on the name of the old one, and its current release says so in a
// *_SERVICE_ALIAS variable. When the old app is deleted, no app has the name any more, but
// the clients of the database still use it (NEW-174).
type serviceOwners struct{ named, serving map[string]*ct.App }

// serviceAliases are the services that a release with this env serves for another app, for
// releases.service_aliases: SQL cannot read an env that is sealed. nil is NULL.
func serviceAliases(env map[string]string) interface{} {
	var out []string
	for k, v := range env {
		if v = strings.Trim(v, " "); v != "" && strings.HasSuffix(k, "_SERVICE_ALIAS") {
			out = append(out, v)
		}
	}
	if out == nil {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ownersNamed reads them in one query.
func ownersNamed(db rowsQuerier, names []string) (serviceOwners, error) {
	owners := serviceOwners{map[string]*ct.App{}, map[string]*ct.App{}}
	rows, err := db.Query("app_list_service_owners", names)
	if err != nil {
		return owners, err
	}
	defer rows.Close()
	for rows.Next() {
		var serves *string
		app, err := scanApp(withColumn{rows, &serves})
		if err != nil {
			return owners, err
		}
		if serves != nil {
			owners.serving[*serves] = app
		} else {
			owners.named[app.Name] = app
		}
	}
	return owners, rows.Err()
}

// withColumn is a row with one more column at the end.
type withColumn struct {
	postgres.Scanner
	last interface{}
}

func (c withColumn) Scan(dest ...interface{}) error {
	return c.Scanner.Scan(append(slices.Clip(dest), c.last)...)
}

// of is the app that owns service, or nil. An app of a tenant that got a name that a
// database serves does not own the service with this name.
func (o serviceOwners) of(service string) *ct.App {
	for _, name := range ct.ServiceOwnerNames(service) {
		app := o.named[name]
		if by := o.serving[name]; by != nil && (app == nil || name == service && !app.System()) {
			return by
		}
		if app != nil {
			return app
		}
	}
	return nil
}

// lockSystemName locks the name of an app of the system, which is new, has a new
// name or was an app of a tenant. It refuses a name that another app uses for a
// service: "<name>" or "<name>-*" in a release that can still run or in a route. An
// app that is only renamed may have a name that one of the system had or serves.
func lockSystemName(tx *postgres.DBTx, app *ct.App, renamed bool) error {
	if !app.System() {
		return nil
	}
	if err := checkBeforeNames(tx); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return err
	}
	if renamed {
		owners, err := ownersNamed(tx, []string{app.Name})
		if err != nil {
			return err
		}
		if owners.serving[app.Name] != nil {
			return nil
		}
	}
	var routed bool
	if err := tx.QueryRow("route_leads_to_app_name", app.Name).Scan(&routed); err != nil {
		return err
	}
	if routed {
		return ct.ValidationError{Field: "name", Message: fmt.Sprintf("%q is in use by a route of another app", app.Name)}
	}
	// Only an app with a shorter name can have such a service.
	names := ct.ServiceOwnerNames(app.Name)[1:]
	if len(names) == 0 {
		return nil
	}
	var declared bool
	if err := tx.QueryRow("apps_declare_service", names, app.Name).Scan(&declared); err != nil {
		return err
	}
	if declared {
		// A plugin can show this to a tenant, so it does not name the other app.
		return ct.ValidationError{Field: "name", Message: fmt.Sprintf("%q is in use as a service name of another app", app.Name)}
	}
	return nil
}

// lockTenantName locks the name of an app of a tenant, which is new or has a new name. It
// refuses a name that an app of another account uses for a service (NEW-246): the services
// "<name>" and "<name>-*" belong to the app with the name, so its jobs would get what is
// sent to that app. "<app>-web" counts before the first release: the route that an app
// gets by itself leads there.
func lockTenantName(tx *postgres.DBTx, app *ct.App) error {
	if app.System() {
		return nil
	}
	if err := lockNamesRefusingRoutes(tx, app); err != nil {
		return err
	}
	used, err := tenantNameInUse(tx, app)
	if err == nil && used {
		// It does not say whose service it is.
		err = ct.ValidationError{Field: "name", Message: fmt.Sprintf("%q is in use as a service name of another app", app.Name)}
	}
	return err
}

// tenantNameInUse needs the lock. Only an app with a shorter name can have such a service.
func tenantNameInUse(tx *postgres.DBTx, app *ct.App) (used bool, err error) {
	if names := ct.ServiceOwnerNames(app.Name)[1:]; len(names) > 0 {
		err = tx.QueryRow("other_accounts_use_name", names, app.Name, app.OwnerAccount).Scan(&used)
	}
	return used, err
}

// lockTransferredNames is lockTenantName for apps that go to another account together. The
// services of each can also have the name of an app that stays.
func lockTransferredNames(tx *postgres.DBTx, apps []*ct.App) error {
	apps = slices.DeleteFunc(slices.Clone(apps), (*ct.App).System)
	if len(apps) == 0 {
		return nil
	}
	if err := lockNamesRefusingRoutes(tx, apps...); err != nil {
		return err
	}
	for _, app := range apps {
		used, err := tenantNameInUse(tx, app)
		if err == nil && !used {
			err = tx.QueryRow("app_uses_names_of_other_accounts", app.ID, app.OwnerAccount).Scan(&used)
		}
		if err != nil {
			return err
		}
		if used {
			return ct.ValidationError{Field: "owner_account", Message: fmt.Sprintf("cannot take over %q: an app that does not come with it uses the same service name. Transfer both together (flynn apps:transfer --with), or delete one of them; releases that are not current count too", app.Name)}
		}
	}
	return nil
}

// lockNamesRefusingRoutes takes the lock alone when no route of another account leads to one of
// apps, which have a new name or a new account. A route can wait for a service that nobody has yet.
// From now on it would show the app, and the owner of the app cannot know (NEW-242). So it
// leads to refusedService.
//
// Whoever changes a route has it and then waits for the lock. So the routes of all apps come
// first, and one that was committed meanwhile is found under the lock, which is given back then.
func lockNamesRefusingRoutes(tx *postgres.DBTx, apps ...*ct.App) error {
	names := make([]string, len(apps))
	for i, app := range apps {
		names[i] = app.Name
	}
	owners, err := ownersNamed(tx, names)
	if err != nil {
		return err
	}
	args := make([][]interface{}, len(apps))
	for i, app := range apps {
		// The service with the name itself can be that of a database: see serviceOwners.of.
		args[i] = []interface{}{app.Name, app.OwnerAccount, owners.serving[app.Name] != nil}
	}
	for i := 0; i < 20; i++ {
		for _, a := range args {
			if err := refuseRoutes(tx, a); err != nil {
				return err
			}
		}
		if err := checkBeforeNames(tx); err != nil {
			return err
		}
		if err := tx.Exec("SAVEPOINT service_names"); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
			return err
		}
		more := false
		for _, a := range args {
			if err := tx.QueryRow("routes_of_others_to_name", a...).Scan(&more); err != nil {
				return err
			}
			if more {
				break
			}
		}
		if !more {
			return nil
		}
		if err := tx.Exec("ROLLBACK TO SAVEPOINT service_names"); err != nil {
			return err
		}
	}
	return httphelper.JSONError{Code: httphelper.ConflictErrorCode, Message: "routes to this name are being made at the moment, try again", Retry: true}
}

func refuseRoutes(tx *postgres.DBTx, args []interface{}) error {
	for _, typ := range []string{"http", "tcp"} {
		rows, err := tx.Query(typ+"_routes_of_others_to_name", args...)
		if err != nil {
			return err
		}
		var routes []appRoute
		for rows.Next() {
			r := appRoute{typ: typ}
			if err := rows.Scan(&r.id, &r.service, &r.appID); err != nil {
				rows.Close()
				return err
			}
			routes = append(routes, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range routes {
			if err := setRouteService(tx, r, refusedService(r)); err != nil {
				return err
			}
		}
	}
	return nil
}

// refusedService is the service of a refused route. discoverd takes no name with a dot, so
// nothing can ever answer there. It is another one for each route, because the routes to
// one service must agree on drain_backends. A column with a mark would not do: an older
// controller or router would not know it.
func refusedService(r appRoute) string {
	service := []rune("refused." + r.id[:8] + "." + r.service)
	return string(service[:min(len(service), 255)]) // the column has no room for more
}

// NameRule refuses the name of an app of a tenant because of owner, the app that has,
// had or serves that name or the start of it. nil refuses nothing.
type NameRule func(owner *ct.App) error

// check asks the rule about the name of app, which is new in tx and has the lock
// (lockTenantName). The owner can be as new.
func (refuse NameRule) check(tx *postgres.DBTx, app *ct.App) error {
	if refuse == nil || app.System() {
		return nil
	}
	owners, err := ownersNamed(tx, ownerNames([]string{app.Name}))
	if err != nil {
		return err
	}
	delete(owners.named, app.Name) // app itself
	if owner := owners.of(app.Name); owner != nil {
		return refuse(owner)
	}
	return nil
}
