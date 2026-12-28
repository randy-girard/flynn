package data

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/name"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

type AppRepo struct {
	routes        *RouteRepo
	defaultDomain string

	db *postgres.DB
}

func NewAppRepo(db *postgres.DB, defaultDomain string, routes *RouteRepo) *AppRepo {
	return &AppRepo{db: db, defaultDomain: defaultDomain, routes: routes}
}

// Add writes a new app. A user that owns it does not have to exist.
func (r *AppRepo) Add(data interface{}) error {
	return r.AddNamed(data.(*ct.App), false, nil)
}

// AddNamed is Add for an app of a tenant. With ownerIsUser it must not be left without
// its owner: a user that it names must exist, and is not deleted meanwhile. names can
// refuse its name.
func (r *AppRepo) AddNamed(app *ct.App, ownerIsUser bool, names NameRule) error {
	// Reject a bad name before taking a pool connection.
	if app.Name != "" {
		if err := utils.ValidateAppName(app.Name, app.System() || app.Plugin()); err != nil {
			return err
		}
	}
	if app.Meta == nil {
		app.Meta = make(map[string]string)
	}
	// This takes a connection of its own, so not while the transaction has one.
	if _, ok := app.Meta["gc.max_inactive_slug_releases"]; !ok {
		app.Meta["gc.max_inactive_slug_releases"] = defaultInactiveSlugReleases(r.db)
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	// Every return below must release the connection; Rollback after Commit
	// is a no-op (CORE-22).
	defer tx.Rollback()
	if app.Name == "" {
		var nameID int64
		if err := tx.QueryRow("app_next_name_id").Scan(&nameID); err != nil {
			return err
		}
		// Safe cast because name_ids is limited to 32 bit size in schema
		app.Name = name.Get(uint32(nameID))
		if err := utils.ValidateAppName(app.Name, app.System() || app.Plugin()); err != nil {
			return err
		}
	}
	if app.ID == "" {
		app.ID = random.UUID()
	}
	if app.Strategy == "" {
		app.Strategy = "all-at-once"
	}
	if app.DeployTimeout == 0 {
		app.DeployTimeout = ct.DefaultDeployTimeout
	}

	if ownerIsUser {
		if err := lockAppOwner(tx, app.OwnerAccount); err != nil {
			return err
		}
	}
	var owner, createdBy *string
	if app.OwnerAccount != "" {
		owner = &app.OwnerAccount
	}
	if app.CreatedBy != "" {
		createdBy = &app.CreatedBy
	}
	if err := tx.QueryRow("app_insert", app.ID, app.Name, app.Meta, app.Strategy, app.DeployTimeout, owner, createdBy).Scan(&app.CreatedAt, &app.UpdatedAt); err != nil {
		tx.Rollback()
		if postgres.IsUniquenessError(err, "apps_name_idx") {
			return httphelper.ObjectExistsErr(fmt.Sprintf("application %q already exists", app.Name))
		}
		if e, ok := err.(pgx.PgError); ok && e.Code == postgres.ForeignKeyViolation && e.ConstraintName == "apps_created_by_fkey" {
			return ct.ValidationError{Field: "created_by", Message: "names a user that does not exist"}
		}
		return err
	}

	if err := CreateEvent(tx, &ct.Event{
		AppID:      app.ID,
		ObjectID:   app.ID,
		ObjectType: ct.EventTypeApp,
		Op:         ct.EventOpCreate,
	}, app); err != nil {
		tx.Rollback()
		return err
	}
	// The last thing before the commit: see serviceNamesLock.
	if err := lockSystemName(tx, app, false); err != nil {
		return err
	}
	if err := lockTenantName(tx, app); err != nil {
		return err
	}
	if err := names.check(tx, app); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if domain := r.DefaultDomain(); !app.System() && domain != "" {
		if err := r.routes.AddOwned(r.newIncludedRoute(app, domain), app); err != nil {
			log.Printf("Error creating default route for %s: %s", app.Name, err)
		}
	}
	return nil
}

func scanApp(s postgres.Scanner) (*ct.App, error) {
	app := &ct.App{}
	var releaseID, owner, createdBy *string
	err := s.Scan(&app.ID, &app.Name, &app.Meta, &app.Strategy, &releaseID, &app.DeployTimeout, &app.CreatedAt, &app.UpdatedAt, &owner, &createdBy)
	if owner != nil {
		app.OwnerAccount = *owner
	}
	if createdBy != nil {
		app.CreatedBy = *createdBy
	}
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if releaseID != nil {
		app.ReleaseID = *releaseID
	}
	if app.Meta == nil {
		// ensure `{}` rather than `null` when serializing to JSON
		app.Meta = map[string]string{}
	}
	return app, err
}

var idPattern = utils.AppIDPattern

func selectApp(db rowQueryer, id string, update bool) (*ct.App, error) {
	var suffix string
	if update {
		suffix = "_for_update"
	}
	var row postgres.Scanner
	if idPattern.MatchString(id) {
		row = db.QueryRow("app_select_by_name_or_id"+suffix, id, id)
	} else {
		row = db.QueryRow("app_select_by_name"+suffix, id)
	}
	return scanApp(row)
}

func (r *AppRepo) Get(id string) (interface{}, error) {
	return r.TxGet(r.db, id)
}

func (r *AppRepo) TxGet(tx rowQueryer, id string) (*ct.App, error) {
	return selectApp(tx, id, false)
}

func (r *AppRepo) Update(id string, data map[string]interface{}) (interface{}, error) {
	return r.UpdateNamed(id, data, nil)
}

// UpdateNamed is Update with a rule for a new name.
func (r *AppRepo) UpdateNamed(id string, data map[string]interface{}, names NameRule) (interface{}, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	app, err := selectApp(tx, id, true)
	if err != nil {
		tx.Rollback()
		return nil, err
	}

	prev := *app
	var movedServices []string
	// The name first: set_former_names must not see an app get the mark of the system
	// before it leaves the name that it had without it.
	for _, k := range []string{"name", "strategy", "meta", "deploy_timeout"} {
		v, ok := data[k]
		if !ok {
			continue
		}
		switch k {
		case "name":
			next, ok := v.(string)
			if !ok {
				tx.Rollback()
				return nil, fmt.Errorf("controller: expected string, got %T", v)
			}
			next = strings.TrimSpace(next)
			if next == "" || next == app.Name {
				continue
			}
			if err := utils.ValidateAppName(next, app.System() || app.Plugin()); err != nil {
				tx.Rollback()
				return nil, err
			}
			// Service names follow the app name (CORE-17, NEW-59): see
			// app_rename.go.
			if err := checkRename(tx, app, next); err != nil {
				tx.Rollback()
				return nil, err
			}
			prevName := app.Name
			app.Name = next
			if err := tx.Exec("app_update_name", app.ID, app.Name); err != nil {
				tx.Rollback()
				if postgres.IsUniquenessError(err, "apps_name_idx") {
					return nil, httphelper.ObjectExistsErr(fmt.Sprintf("application %q already exists", next))
				}
				return nil, err
			}
			if movedServices, err = r.moveRenamedRoutes(tx, app, prevName, next); err != nil {
				tx.Rollback()
				return nil, err
			}
		case "strategy":
			strategy, ok := v.(string)
			if !ok {
				tx.Rollback()
				return nil, fmt.Errorf("controller: expected string, got %T", v)
			}
			app.Strategy = strategy
			if err := tx.Exec("app_update_strategy", app.ID, app.Strategy); err != nil {
				tx.Rollback()
				return nil, err
			}
		case "meta":
			data, ok := v.(map[string]string)
			if !ok {
				datai, ok := v.(map[string]interface{})
				if !ok {
					tx.Rollback()
					return nil, fmt.Errorf("controller: expected map[string]interface{}, got %T", v)
				}
				data = make(map[string]string, len(datai))
				for k, v := range datai {
					s, ok := v.(string)
					if !ok {
						tx.Rollback()
						return nil, fmt.Errorf("controller: expected string, got %T", v)
					}
					data[k] = s
				}
			}
			app.Meta = data
			if err := tx.Exec("app_update_meta", app.ID, app.Meta); err != nil {
				tx.Rollback()
				return nil, err
			}
		case "deploy_timeout":
			timeout, ok := v.(int32)
			if !ok {
				t, ok := v.(json.Number)
				if !ok {
					tx.Rollback()
					return nil, fmt.Errorf("controller: expected json.Number, got %T", v)
				}
				timeout64, err := t.Int64()
				if err != nil {
					tx.Rollback()
					return nil, fmt.Errorf("controller: unable to decode json.Number: %s", err)
				}
				timeout = int32(timeout64)
			}
			app.DeployTimeout = timeout
			if err := tx.Exec("app_update_deploy_timeout", app.ID, app.DeployTimeout); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
	}

	if err := CreateEvent(tx, &ct.Event{
		AppID:      app.ID,
		ObjectID:   app.ID,
		ObjectType: ct.EventTypeApp,
		Op:         ct.EventOpUpdate,
	}, app); err != nil {
		tx.Rollback()
		return nil, err
	}

	// The last thing before the commit: see serviceNamesLock.
	if app.Name != prev.Name || app.System() != prev.System() {
		if err := lockSystemName(tx, app, prev.System()); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	if app.Name != prev.Name {
		if err := lockTenantName(tx, app); err != nil {
			tx.Rollback()
			return nil, err
		}
		if err := names.check(tx, app); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	taken, err := lockServices(tx, app, movedServices...)
	if err == nil && taken != "" {
		err = movedRouteError(prev.Name, app.Name, taken)
	}
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	return app, tx.Commit()
}

func (r *AppRepo) List() (interface{}, error) {
	rows, err := r.db.Query("app_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var apps []*ct.App
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

// ListByOwner lists the live apps owned by account, newest first.
func (r *AppRepo) ListByOwner(account string) ([]*ct.App, error) {
	return r.listApps("app_list_by_owner", account)
}

// ListPlugins lists the live apps installed by flynn-host plugin:install
// (meta flynn-plugin=true), newest first.
func (r *AppRepo) ListPlugins() ([]*ct.App, error) {
	return r.listApps("app_list_plugins")
}

// PluginRelease is an installed plugin with the services and processes of its
// current release.
type PluginRelease struct {
	App     *ct.App
	Release *ct.Release
}

// PluginReleases lists the live plugin apps that have a current release. The
// app has only its id and name, the release only its id and processes.
func (r *AppRepo) PluginReleases() ([]PluginRelease, error) { return pluginReleases(r.db) }

func pluginReleases(db rowsQuerier) ([]PluginRelease, error) {
	rows, err := db.Query(`
SELECT a.app_id, a.name, r.release_id, r.processes FROM apps a
JOIN releases r ON r.release_id = a.release_id
WHERE a.deleted_at IS NULL AND a.meta->>'flynn-plugin' = 'true'
ORDER BY a.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PluginRelease
	for rows.Next() {
		p := PluginRelease{App: &ct.App{}, Release: &ct.Release{}}
		if err := rows.Scan(&p.App.ID, &p.App.Name, &p.Release.ID, &p.Release.Processes); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (r *AppRepo) listApps(query string, args ...interface{}) ([]*ct.App, error) {
	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	apps := []*ct.App{}
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

type ListAppOptions struct {
	PageToken    PageToken
	AppIDs       []string
	LabelFilters []ct.LabelFilter
}

func (r *AppRepo) ListPage(opts ListAppOptions) ([]*ct.App, *PageToken, error) {
	pageSize := DEFAULT_PAGE_SIZE
	if opts.PageToken.Size > 0 {
		pageSize = opts.PageToken.Size
	}
	cursor, err := opts.PageToken.Cursor()
	if err != nil {
		return nil, nil, err
	}
	rows, err := r.db.Query("app_list_page", cursor, opts.AppIDs, opts.LabelFilters, pageSize+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	apps := []*ct.App{}
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, nil, err
		}
		apps = append(apps, app)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var nextPageToken *PageToken
	if len(apps) == pageSize+1 {
		nextPageToken = &PageToken{
			CursorID: toCursorID(apps[pageSize].CreatedAt),
			Size:     pageSize,
		}
		apps = apps[0:pageSize]
	}

	return apps, nextPageToken, nil
}

// AppVisibility is the HTTP list predicate.
// DropInternal hides bootstrap and system apps unless flynn-plugin is set.
// UserScope limits rows to Owner or GrantKeys. Tenancy mode is not an input.
type AppVisibility struct {
	DropInternal  bool
	PlatformNames []string
	UserScope     bool
	Owner         string
	GrantKeys     []string
}

func (r *AppRepo) ListVisiblePage(v AppVisibility, before *time.Time, beforeID string, count int) ([]*ct.App, error) {
	return r.listVisible(v, before, beforeID, &count)
}

// ListVisible is every app of v, newest first.
func (r *AppRepo) ListVisible(v AppVisibility) ([]*ct.App, error) {
	return r.listVisible(v, nil, "", nil)
}

func (r *AppRepo) listVisible(v AppVisibility, before *time.Time, beforeID string, limit *int) ([]*ct.App, error) {
	var ts interface{}
	if before != nil {
		ts = *before
	}
	names := v.PlatformNames
	if names == nil {
		names = []string{}
	}
	grants := v.GrantKeys
	if grants == nil {
		grants = []string{}
	}
	rows, err := r.db.Query("app_visible_list_page", v.DropInternal, names, v.UserScope, v.Owner, grants, ts, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	apps := []*ct.App{}
	for rows.Next() {
		app, err := scanApp(rows)
		if err != nil {
			return nil, err
		}
		apps = append(apps, app)
	}
	return apps, rows.Err()
}

func (r *AppRepo) SetRelease(app *ct.App, releaseID string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if err := r.TxSetRelease(tx, app, releaseID); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (r *AppRepo) TxSetRelease(tx *postgres.DBTx, app *ct.App, releaseID string) error {
	var release *ct.Release
	var prevRelease *ct.Release
	if app.ReleaseID != "" {
		row := tx.QueryRow("release_select", app.ReleaseID)
		var err error
		if prevRelease, err = scanRelease(secretsOf(tx), row); err != nil && err != ErrNotFound {
			return err
		}
	}
	row := tx.QueryRow("release_select", releaseID)
	var err error
	if release, err = scanRelease(secretsOf(tx), row); err != nil {
		return err
	}
	app.ReleaseID = releaseID
	if err := tx.QueryRow("app_update_release", app.ID, app.ReleaseID).Scan(&app.UpdatedAt); err != nil {
		return err
	}
	return CreateEvent(tx, &ct.Event{
		AppID:      app.ID,
		ObjectID:   release.ID,
		ObjectType: ct.EventTypeAppRelease,
	}, &ct.AppRelease{
		PrevRelease: prevRelease,
		Release:     release,
	})
}

// AppReleaseEnv is the env of the current release of the app with this name.
func AppReleaseEnv(db *postgres.DB, name string) (map[string]string, error) {
	var releaseID string
	var stored []byte
	err := db.QueryRow(`SELECT r.release_id, r.env FROM apps a JOIN releases r ON r.release_id = a.release_id
		WHERE a.deleted_at IS NULL AND a.name = $1`, name).Scan(&releaseID, &stored)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var env map[string]string
	if err := secretsOf(db).openJSON(secretReleaseEnv, releaseID, stored, &env); err != nil {
		return nil, err
	}
	return env, nil
}

func (r *AppRepo) GetRelease(id string) (*ct.Release, error) {
	return r.TxGetRelease(r.db, id)
}

func (r *AppRepo) TxGetRelease(tx rowQueryer, id string) (*ct.Release, error) {
	row := tx.QueryRow("app_get_release", id)
	return scanRelease(secretsOf(r.db), row)
}
