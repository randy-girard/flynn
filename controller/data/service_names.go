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
// engine. Whoever asks for the service would then get the wrong one. A release
// takes the lock shared and looks at the apps, an app of the system takes it alone
// and looks at the releases. So the second one of two always sees the first, also
// when both run at the same time.
const serviceNamesLock int64 = 83420190

// lockServices locks the services of a new release and refuses one that belongs
// to another app. The apps of the system declare what they want.
func lockServices(tx *postgres.DBTx, release *ct.Release) error {
	services := release.ServiceNames()
	if len(services) == 0 {
		return nil
	}
	app, err := selectApp(tx, release.AppID, false)
	if err != nil {
		return err
	}
	if app.System() {
		return nil
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock_shared($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return err
	}
	for _, service := range services {
		for _, name := range ct.ServiceOwnerNames(service) {
			owner, err := selectApp(tx, name, false)
			if err == ErrNotFound {
				continue
			}
			if err != nil {
				return err
			}
			if owner.ID != app.ID {
				return ct.ValidationError{Field: "processes", Message: fmt.Sprintf("service %q belongs to another app", service)}
			}
			break
		}
	}
	return nil
}

// lockSystemName locks the name of an app of the system, which is new, has a new
// name or was an app of a tenant. It refuses a name that another app uses for a
// service: "<name>" or "<name>-*" in a release that can still run.
func lockSystemName(tx *postgres.DBTx, app *ct.App) error {
	if !app.System() {
		return nil
	}
	if err := tx.QueryRow("SELECT pg_advisory_xact_lock($1)::text", serviceNamesLock).Scan(new(string)); err != nil {
		return err
	}
	// Only an app with a shorter name can have such a service.
	names := ct.ServiceOwnerNames(app.Name)[1:]
	if len(names) == 0 {
		return nil
	}
	rows, err := tx.Query("release_list_processes_by_app_names", "{"+strings.Join(names, ",")+"}")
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
