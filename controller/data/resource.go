package data

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/instanceport"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

type ResourceRepo struct {
	db *postgres.DB
}

func NewResourceRepo(db *postgres.DB) *ResourceRepo {
	return &ResourceRepo{db}
}

func (rr *ResourceRepo) Add(r *ct.Resource) error {
	tx, err := rr.db.Begin()
	if err != nil {
		return err
	}
	if err := rr.add(tx, r); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// AddProvisioned adds a resource that a provider made for apps of r.OwnerAccount. It refuses
// one whose app was transferred meanwhile.
func (rr *ResourceRepo) AddProvisioned(r *ct.Resource) error {
	tx, err := rr.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := holdForResource(tx, r); err != nil {
		return err
	}
	if err := rr.add(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

// holdForResource takes what r needs, and checks that its apps are still of its account.
func holdForResource(tx *postgres.DBTx, r *ct.Resource) error {
	if err := holdProvider(tx, r.ProviderID); err != nil {
		return err
	}
	if err := holdApps(tx, r.Apps...); err != nil {
		return err
	}
	for _, ref := range r.Apps {
		if _, err := checkResourceOwner(tx, r, ref); err != nil {
			return err
		}
	}
	return nil
}

// checkResourceOwner returns the app, and refuses one of another account. The caller holds the
// app, and also r when it is in the database: each of them can be transferred until then.
func checkResourceOwner(tx *postgres.DBTx, r *ct.Resource, appRef string) (*ct.App, error) {
	app, err := selectApp(tx, appRef, false)
	if err != nil {
		return nil, err
	}
	if r.OwnerAccount != "" && app.OwnerAccount != r.OwnerAccount {
		return nil, httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "a resource can only be attached to an app with the same owner_account"}
	}
	return app, nil
}

// add inserts r in tx. The caller rolls back on error.
func (rr *ResourceRepo) add(tx *postgres.DBTx, r *ct.Resource) error {
	if r.ID == "" {
		r.ID = random.UUID()
	}
	var owner *string
	if r.OwnerAccount != "" {
		owner = &r.OwnerAccount
	}
	var ownerApp *string
	if r.OwnerApp != "" {
		ownerApp = &r.OwnerApp
	}
	if err := holdProvider(tx, r.ProviderID); err != nil {
		return err
	}
	if err := holdApps(tx, r.Apps...); err != nil {
		return err
	}
	port := envInstancePort(r.Env)
	env, err := sealOne(tx, secretResourceEnv, r.ID, r.Env)
	if err != nil {
		return err
	}
	if err := tx.QueryRow("resource_insert", r.ID, r.ProviderID, r.ExternalID, env, owner, ownerApp, port, port).Scan(&r.CreatedAt); err != nil {
		return instancePortError(err, port)
	}
	for i, appID := range r.Apps {
		var row postgres.Scanner
		if idPattern.MatchString(appID) {
			row = tx.QueryRow("app_resource_insert_app_by_name_or_id", appID, appID, r.ID)
		} else {
			row = tx.QueryRow("app_resource_insert_app_by_name", appID, r.ID)
		}
		if err := row.Scan(&r.Apps[i]); err != nil {
			return err
		}
	}
	if r.OwnerApp == "" && len(r.Apps) > 0 {
		r.OwnerApp = r.Apps[0]
		if err := tx.Exec("resource_set_owner_app", r.ID, r.OwnerApp); err != nil {
			return err
		}
	}
	for _, appID := range r.Apps {
		if err := CreateEvent(tx, &ct.Event{
			AppID:      appID,
			ObjectID:   r.ID,
			ObjectType: ct.EventTypeResource,
		}, r); err != nil {
			return err
		}
	}
	if len(r.Apps) == 0 {
		// Ensure an event is created if there are no associated apps
		if err := CreateEvent(tx, &ct.Event{
			ObjectID:   r.ID,
			ObjectType: ct.EventTypeResource,
		}, r); err != nil {
			return err
		}
	}
	return nil
}

func (rr *ResourceRepo) Update(r *ct.Resource) error {
	if r == nil || r.ID == "" {
		return ErrNotFound
	}
	tx, err := rr.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldEnvPort, held *int
	err = tx.QueryRow("resource_instance_port_for_update", r.ID).Scan(&oldEnvPort, &held)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if _, named := r.Env[instanceport.EnvPort]; held != nil && !named {
		// The instance still listens there. An empty value gives the port free (CORE-39-F2).
		env := make(map[string]string, len(r.Env)+1)
		for k, v := range r.Env {
			env[k] = v
		}
		env[instanceport.EnvPort] = strconv.Itoa(*held)
		r.Env = env
	}
	envPort := envInstancePort(r.Env)
	port := envPort
	if held == nil && port != nil && oldEnvPort != nil {
		// A row that shared its port before allocation was atomic keeps
		// sharing it; a plugin PUT that leaves the port alone still works.
		if *oldEnvPort == *port {
			port = nil
		}
	}
	if port != nil && (held == nil || *held != *port) {
		// A new port waits for any allocation in flight.
		if err := lockInstancePorts(tx); err != nil {
			return err
		}
	}
	env, err := sealOne(tx, secretResourceEnv, r.ID, r.Env)
	if err != nil {
		return err
	}
	err = tx.QueryRow("resource_update", r.ID, env, r.ExternalID, port, envPort).Scan(&r.CreatedAt)
	if err == pgx.ErrNoRows {
		return ErrNotFound
	} else if err != nil {
		return instancePortError(err, port)
	}
	return tx.Commit()
}

// holdApps makes a transfer of one of the apps wait for tx, so it finds the resource that tx
// attaches. It comes before the resource and before lockInstancePorts, and takes the apps in
// the order of their ids: TransferApps takes all of its apps in this order, then the resources.
func holdApps(tx *postgres.DBTx, refs ...string) error {
	var ids []string
	for _, ref := range refs {
		app, err := selectApp(tx, ref, false)
		if err == ErrNotFound {
			continue // the insert says so
		}
		if err != nil {
			return err
		}
		ids = append(ids, app.ID)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := tx.QueryRow("app_hold", id).Scan(new(string)); err != nil {
			return err
		}
	}
	return nil
}

// AddApp attaches the resource. One without an account or an app that owns it (a resource of the
// platform) gets those of the app: the caller checks that the user may do that.
func (rr *ResourceRepo) AddApp(resourceID, appID string) (*ct.Resource, error) {
	tx, err := rr.db.Begin()
	if err != nil {
		return nil, err
	}
	r, err := rr.addApp(tx, resourceID, appID)
	if err != nil {
		tx.Rollback()
		if err == errAppHasResource { // an older controller has attached it at the same time
			return rr.Get(resourceID)
		}
		return nil, err
	}
	return r, tx.Commit()
}

var errAppHasResource = errors.New("controller: the app has this resource already")

// addApp attaches the resource in tx. The caller rolls back on error.
func (rr *ResourceRepo) addApp(tx *postgres.DBTx, resourceID, appID string) (*ct.Resource, error) {
	if err := holdApps(tx, appID); err != nil {
		return nil, err
	}
	if err := tx.Exec("resource_hold", resourceID); err != nil {
		return nil, err
	}
	r, err := scanResource(secretsOf(tx), tx.QueryRow("resource_select", resourceID))
	if err != nil {
		return nil, err
	}
	app, err := checkResourceOwner(tx, r, appID)
	if err != nil {
		return nil, err
	}
	if r.OwnerAccount == "" && app.OwnerAccount != "" {
		if err := setResourceOwner(tx.Exec, r.ID, app.OwnerAccount); err != nil {
			return nil, err
		}
		r.OwnerAccount = app.OwnerAccount
	}
	if r.OwnerApp == "" {
		if err := tx.Exec("resource_set_owner_app", r.ID, app.ID); err != nil {
			return nil, err
		}
		r.OwnerApp = app.ID
	}
	if slices.Contains(r.Apps, app.ID) {
		// Attaching again (another --as name on an app that already has
		// this resource) is not a second membership row.
		return r, nil
	}
	r.Apps = append(r.Apps, appID)
	var row postgres.Scanner
	if idPattern.MatchString(appID) {
		row = tx.QueryRow("app_resource_insert_app_by_name_or_id", appID, appID, r.ID)
	} else {
		row = tx.QueryRow("app_resource_insert_app_by_name", appID, r.ID)
	}
	if err := row.Scan(&r.Apps[len(r.Apps)-1]); err != nil {
		if postgres.IsUniquenessError(err, "") {
			return nil, errAppHasResource
		}
		return nil, err
	}
	return r, CreateEvent(tx, &ct.Event{
		AppID:      appID,
		ObjectID:   r.ID,
		ObjectType: ct.EventTypeResource,
	}, r)
}

func (rr *ResourceRepo) RemoveApp(resourceID, appID string) (*ct.Resource, error) {
	tx, err := rr.db.Begin()
	if err != nil {
		return nil, err
	}

	row := tx.QueryRow("resource_select", resourceID)
	r, err := scanResource(secretsOf(tx), row)
	if err != nil {
		tx.Rollback()
		return nil, err
	}

	if err := tx.Exec("app_resource_delete_by_resource_and_app", resourceID, appID, appID); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := CreateEvent(tx, &ct.Event{
		AppID:      appID,
		ObjectID:   r.ID,
		ObjectType: ct.EventTypeResourceAppDeletion,
	}, r); err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rr.Get(resourceID)
}

func scanResource(secrets *Secrets, s postgres.Scanner) (*ct.Resource, error) {
	r := &ct.Resource{}
	var env []byte
	var appIDs string
	var owner *string
	var ownerApp *string
	err := s.Scan(&r.ID, &r.ProviderID, &r.ExternalID, &env, &appIDs, &r.CreatedAt, &owner, &ownerApp)
	if owner != nil {
		r.OwnerAccount = *owner
	}
	if ownerApp != nil {
		r.OwnerApp = *ownerApp
	}
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if err := secrets.openJSON(secretResourceEnv, r.ID, env, &r.Env); err != nil {
		return nil, err
	}
	if appIDs != "" {
		r.Apps = split(appIDs[1:len(appIDs)-1], ",")
	}
	return r, err
}

func (r *ResourceRepo) Get(id string) (*ct.Resource, error) {
	row := r.db.QueryRow("resource_select", id)
	return scanResource(secretsOf(r.db), row)
}

func (r *ResourceRepo) List() ([]*ct.Resource, error) {
	rows, err := r.db.Query("resource_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return resourceList(secretsOf(r.db), rows)
}

func (r *ResourceRepo) ProviderList(providerID string) ([]*ct.Resource, error) {
	rows, err := r.db.Query("resource_list_by_provider", providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return resourceList(secretsOf(r.db), rows)
}

// ListOwnedBy lists the resources owned by one of owners, newest first. A
// non-empty providerID limits it to that provider. No owners, no rows.
func (r *ResourceRepo) ListOwnedBy(providerID string, owners []string) ([]*ct.Resource, error) {
	if len(owners) == 0 {
		return []*ct.Resource{}, nil
	}
	var rows *pgx.Rows
	var err error
	if providerID == "" {
		rows, err = r.db.Query("resource_list_by_owners", owners)
	} else {
		rows, err = r.db.Query("resource_list_by_provider_and_owners", providerID, owners)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return resourceList(secretsOf(r.db), rows)
}

// AttachedProviders is which of the providers have a resource that is attached to
// one of the apps. It starts from the apps, so it reads no resource of another
// one.
func (r *ResourceRepo) AttachedProviders(appIDs, providerIDs []string) (map[string]bool, error) {
	appIDs = slices.DeleteFunc(slices.Clone(appIDs), func(id string) bool { return !idPattern.MatchString(id) })
	if len(appIDs) == 0 || len(providerIDs) == 0 {
		return nil, nil
	}
	rows, err := r.db.Query("provider_list_attached", fmt.Sprintf("{%s}", strings.Join(appIDs, ",")), fmt.Sprintf("{%s}", strings.Join(providerIDs, ",")))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func resourceList(secrets *Secrets, rows *pgx.Rows) ([]*ct.Resource, error) {
	var resources []*ct.Resource
	for rows.Next() {
		resource, err := scanResource(secrets, rows)
		if err != nil {
			return nil, err
		}
		resources = append(resources, resource)
	}
	return resources, rows.Err()
}

func (r *ResourceRepo) AppList(appID string) ([]*ct.Resource, error) {
	rows, err := r.db.Query("resource_list_by_app", appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return resourceList(secretsOf(r.db), rows)
}

func (rr *ResourceRepo) Remove(r *ct.Resource) error {
	tx, err := rr.db.Begin()
	if err != nil {
		return err
	}
	var port *int
	err = tx.QueryRow("resource_delete", r.ID).Scan(&port)
	if err != nil && err != pgx.ErrNoRows {
		tx.Rollback()
		return err
	}
	if port != nil {
		if err := tx.Exec("resource_instance_port_handover", *port); err != nil {
			tx.Rollback()
			return err
		}
	}
	err = tx.Exec("app_resource_delete_by_resource", r.ID)
	if err != nil {
		tx.Rollback()
		return err
	}
	for _, appID := range r.Apps {
		if err := CreateEvent(tx, &ct.Event{
			AppID:      appID,
			ObjectID:   r.ID,
			ObjectType: ct.EventTypeResourceDeletion,
		}, r); err != nil {
			tx.Rollback()
			return err
		}
	}
	if len(r.Apps) == 0 {
		// Ensure an event is created if there are no associated apps
		if err := CreateEvent(tx, &ct.Event{
			ObjectID:   r.ID,
			ObjectType: ct.EventTypeResourceDeletion,
		}, r); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}
