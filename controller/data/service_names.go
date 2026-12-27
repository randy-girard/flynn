package data

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// serviceNamesLock is the transaction advisory lock of the names that discoverd
// answers (NEW-190). The app frobdb-harbor may declare the service
// frobdb-harbor-48291, and a plugin may create an app with this name for an
// engine. Whoever asks for the service would then get the wrong one, and a
// route to it would lead to the engine. A release or a route takes the lock shared
// and looks at the apps, an app of the system takes it alone and looks at the
// releases and routes. So the second one of two always sees the first, also when
// both run at the same time.
//
// A transaction writes everything first and takes the lock as the last thing
// before it commits. So whoever has the lock waits for nothing else, and no two
// can wait for each other. All others wait for the lock, so what is done under it
// must be short and must not grow with what a tenant sends.
const serviceNamesLock int64 = 83420190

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
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock_shared($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return "", err
	}
	apps, err := appsNamed(tx, names)
	if err != nil {
		return "", err
	}
	for _, service := range services {
		if owner := ownerOf(apps, service); owner != nil && owner.ID != app.ID {
			return service, nil
		}
	}
	return "", nil
}

// ServiceOwners maps the services to the apps that own them: of the apps that may,
// the one with the longest name. A service without an owner is not in the map.
func (r *AppRepo) ServiceOwners(services ...string) (map[string]*ct.App, error) {
	apps, err := appsNamed(r.db, ownerNames(services))
	if err != nil {
		return nil, err
	}
	out := map[string]*ct.App{}
	for _, service := range services {
		if owner := ownerOf(apps, service); owner != nil {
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

// appsNamed reads the apps with these names in one query.
func appsNamed(db rowsQueryer, names []string) (map[string]*ct.App, error) {
	apps, err := listApps(db, "app_list_by_refs", []string{}, names)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*ct.App, len(apps))
	for _, app := range apps {
		out[app.Name] = app
	}
	return out, nil
}

func ownerOf(apps map[string]*ct.App, service string) *ct.App {
	for _, name := range ct.ServiceOwnerNames(service) {
		if app := apps[name]; app != nil {
			return app
		}
	}
	return nil
}

// lockSystemName locks the name of an app of the system, which is new, has a new
// name or was an app of a tenant. It refuses a name that another app uses for a
// service: "<name>" or "<name>-*" in a release that can still run or in a route.
func lockSystemName(tx *postgres.DBTx, app *ct.App) error {
	if !app.System() {
		return nil
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return err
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
	rows, err := tx.Query("release_list_processes_by_app_names", names, app.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var release ct.Release
		if err := rows.Scan(&release.Processes); err != nil {
			return err
		}
		for _, service := range release.ServiceNames() {
			if service == app.Name || strings.HasPrefix(service, app.Name+"-") {
				// A plugin can show this to a tenant, so it does not name the
				// other app.
				return ct.ValidationError{Field: "name", Message: fmt.Sprintf("%q is in use as a service name of another app", app.Name)}
			}
		}
	}
	return rows.Err()
}
