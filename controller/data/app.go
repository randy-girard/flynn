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

func (r *AppRepo) Add(data interface{}) error {
	app := data.(*ct.App)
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

	if err := lockAppOwner(tx, app.OwnerAccount); err != nil {
		return err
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
		return err
	}

	if err := CreateEvent(tx.Exec, &ct.Event{
		AppID:      app.ID,
		ObjectID:   app.ID,
		ObjectType: ct.EventTypeApp,
		Op:         ct.EventOpCreate,
	}, app); err != nil {
		tx.Rollback()
		return err
	}
	// The last thing before the commit: see serviceNamesLock.
	if err := lockSystemName(tx, app); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if !app.System() && r.defaultDomain != "" {
		if err := r.routes.AddOwned(r.newIncludedRoute(app), app); err != nil {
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
	for k, v := range data {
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

	if err := CreateEvent(tx.Exec, &ct.Event{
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
		if err := lockSystemName(tx, app); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	taken, err := lockServices(tx, app, movedServices...)
	if err == nil && taken != "" {
		err = ct.ValidationError{Field: "name", Message: fmt.Sprintf(
			"cannot change from %q to %q: a route of the app moves to the new name too, and the service %q belongs to another app. Delete the route or change its service first",
			prev.Name, app.Name, taken)}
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
func (r *AppRepo) PluginReleases() ([]PluginRelease, error) {
	rows, err := r.db.Query(`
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

// GetMany resolves app references the way Get does, in one query: a ref
// shaped like an app id matches that id first, then a name. The result maps
// each ref that resolved to its app; missing and deleted apps are left out.
func (r *AppRepo) GetMany(refs []string) (map[string]*ct.App, error) {
	out := make(map[string]*ct.App, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	ids := []string{}
	for _, ref := range refs {
		if idPattern.MatchString(ref) {
			ids = append(ids, ref)
		}
	}
	apps, err := r.listApps("app_list_by_refs", ids, refs)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*ct.App, len(apps))
	byName := make(map[string]*ct.App, len(apps))
	for _, app := range apps {
		byID[compactAppID(app.ID)] = app
		byName[app.Name] = app
	}
	for _, ref := range refs {
		if idPattern.MatchString(ref) {
			if app, ok := byID[compactAppID(ref)]; ok {
				out[ref] = app
				continue
			}
		}
		if app, ok := byName[ref]; ok {
			out[ref] = app
		}
	}
	return out, nil
}

func compactAppID(id string) string {
	return strings.ReplaceAll(strings.ToLower(id), "-", "")
}

func (r *AppRepo) listApps(query string, args ...interface{}) ([]*ct.App, error) {
	return listApps(r.db, query, args...)
}

func listApps(db rowsQueryer, query string, args ...interface{}) ([]*ct.App, error) {
	rows, err := db.Query(query, args...)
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

// AppVisibility is the HTTP list predicate. It matches filterVisibleApps.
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
	rows, err := r.db.Query("app_visible_list_page", v.DropInternal, names, v.UserScope, v.Owner, grants, ts, beforeID, count)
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
		prevRelease, _ = scanRelease(row)
	}
	row := tx.QueryRow("release_select", releaseID)
	var err error
	if release, err = scanRelease(row); err != nil {
		return err
	}
	app.ReleaseID = releaseID
	if err := tx.QueryRow("app_update_release", app.ID, app.ReleaseID).Scan(&app.UpdatedAt); err != nil {
		return err
	}
	return CreateEvent(tx.Exec, &ct.Event{
		AppID:      app.ID,
		ObjectID:   release.ID,
		ObjectType: ct.EventTypeAppRelease,
	}, &ct.AppRelease{
		PrevRelease: prevRelease,
		Release:     release,
	})
}

func (r *AppRepo) GetRelease(id string) (*ct.Release, error) {
	return r.TxGetRelease(r.db, id)
}

func (r *AppRepo) TxGetRelease(tx rowQueryer, id string) (*ct.Release, error) {
	row := tx.QueryRow("app_get_release", id)
	return scanRelease(row)
}
