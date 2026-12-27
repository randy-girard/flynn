package data

import (
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	router "github.com/randy-girard/flynn/router/types"
)

func servicesRelease(app *ct.App, services ...string) *ct.Release {
	var ports []ct.Port
	for _, name := range services {
		ports = append(ports, ct.Port{Port: 8080, Proto: "tcp", Service: &host.Service{Name: name}})
	}
	return &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{"web": {Ports: ports}}}
}

func domainRoute(app *ct.App, service string) *router.Route {
	r := (&router.HTTPRoute{Domain: random.String(10) + ".example.com", Service: service}).ToRoute()
	r.ParentRef = ct.RouteParentRefPrefix + app.ID
	return r
}

// A transfer and a new app at once: each alone is right, and both would leave two accounts
// with one name (NEW-246).
func TestATransferTakesTheLockOfTheNames(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_lock")
	apps, releases, tenancy := NewAppRepo(db, "", NewRouteRepo(db)), NewReleaseRepo(db, nil, nil), NewTenancyRepo(db)
	for i := 0; i < 40; i++ {
		app := &ct.App{Name: "tl-" + random.String(8), OwnerAccount: "org:a"}
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
		if err := releases.Add(servicesRelease(app, app.Name+"-api")); err != nil {
			t.Fatal(err)
		}
		moved := make(chan error)
		go func() { moved <- tenancy.TransferApp(app.ID, "org:b") }()
		time.Sleep(time.Duration(i%8) * 200 * time.Microsecond)
		made := apps.Add(&ct.App{Name: app.Name + "-api", OwnerAccount: "org:a"})
		if err := <-moved; (err == nil) == (made == nil) {
			t.Fatalf("round %d: transfer %v, new app %v", i, err, made)
		}
	}
}

// Whoever has the lock of the names (NEW-190) waits for nothing else. If not, two
// requests can wait for each other, and one that waits stops the whole cluster.
func TestServiceNamesLockIsTheLastOne(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_lock")
	routes := NewRouteRepo(db)
	apps, releases := NewAppRepo(db, "", routes), NewReleaseRepo(db, nil, nil)
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest_names_lock")
	if err != nil {
		t.Fatal(err)
	}
	other, err := pgx.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	const lockApp = "SELECT 1 FROM apps WHERE app_id = $1 FOR UPDATE"
	const addName = "INSERT INTO apps (app_id, name) VALUES ($2, $1)"
	for _, tc := range []struct {
		what string
		// do waits for something that the statement keeps.
		do func(app *ct.App) (statement string, args []interface{}, do func() error)
	}{
		{"release", func(app *ct.App) (string, []interface{}, func() error) {
			return lockApp, []interface{}{app.ID}, func() error { return releases.Add(servicesRelease(app, app.Name+"-db")) }
		}},
		{"route", func(app *ct.App) (string, []interface{}, func() error) {
			return lockApp, []interface{}{app.ID}, func() error { return routes.AddOwned(domainRoute(app, app.Name+"-db"), app) }
		}},
		{"changed route", func(app *ct.App) (string, []interface{}, func() error) {
			r := domainRoute(app, app.Name+"-db")
			if err := routes.Add(r); err != nil {
				t.Fatal(err)
			}
			return lockApp, []interface{}{app.ID}, func() error { return routes.UpdateOwned(r, app) }
		}},
		{"renamed app", func(app *ct.App) (string, []interface{}, func() error) {
			for _, s := range []string{"-a", "-b"} {
				if err := routes.Add(domainRoute(app, app.Name+s)); err != nil {
					t.Fatal(err)
				}
			}
			return "SELECT 1 FROM http_routes WHERE service = $1 FOR UPDATE", []interface{}{app.Name + "-b"}, func() error {
				_, err := apps.Update(app.ID, map[string]interface{}{"name": app.Name + "x"})
				return err
			}
		}},
		{"new app", func(app *ct.App) (string, []interface{}, func() error) {
			return addName, []interface{}{app.Name + "-48291", random.UUID()}, func() error {
				return apps.Add(&ct.App{Name: app.Name + "-48291"})
			}
		}},
		{"new app with the name of a route", func(app *ct.App) (string, []interface{}, func() error) {
			if err := routes.Add(domainRoute(app, app.Name+"-48291")); err != nil {
				t.Fatal(err)
			}
			return "SELECT 1 FROM http_routes WHERE service = $1 FOR UPDATE", []interface{}{app.Name + "-48291"}, func() error {
				return apps.Add(&ct.App{Name: app.Name + "-48291", OwnerAccount: "org:n242"})
			}
		}},
		{"transferred app", func(app *ct.App) (string, []interface{}, func() error) {
			return lockApp, []interface{}{app.ID}, func() error { return NewTenancyRepo(db).TransferApp(app.ID, "org:n246") }
		}},
		{"the second of two transferred apps", func(app *ct.App) (string, []interface{}, func() error) {
			first := &ct.App{ID: "00000000" + random.UUID()[8:], Name: app.Name + "x"}
			stays := &ct.App{Name: app.Name + "y"}
			for _, a := range []*ct.App{first, stays} {
				if err := apps.Add(a); err != nil {
					t.Fatal(err)
				}
			}
			if err := routes.Add(domainRoute(stays, app.Name+"-48291")); err != nil {
				t.Fatal(err)
			}
			return "SELECT 1 FROM http_routes WHERE service = $1 FOR UPDATE", []interface{}{app.Name + "-48291"}, func() error {
				return NewTenancyRepo(db).TransferApps([]string{app.ID, first.ID}, "org:n248")
			}
		}},
		{"new system app", func(app *ct.App) (string, []interface{}, func() error) {
			return addName, []interface{}{app.Name + "-48291", random.UUID()}, func() error {
				return apps.Add(&ct.App{Name: app.Name + "-48291", Meta: map[string]string{"flynn-system-app": "true"}})
			}
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			app := &ct.App{Name: "n190l-" + random.String(8)}
			if err := apps.Add(app); err != nil {
				t.Fatal(err)
			}
			statement, args, do := tc.do(app)
			tx, err := other.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(statement, args...); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- do() }()
			for start, waiting := time.Now(), 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
				if err := tx.QueryRow("SELECT count(*)::int FROM pg_locks WHERE NOT granted").Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					t.Fatalf("it did not wait: %v", err)
				default:
				}
				if time.Since(start) > 10*time.Second {
					t.Fatal("nobody waits")
				}
			}
			var free bool
			if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", serviceNamesLock).Scan(&free); err != nil {
				t.Fatal(err)
			}
			if !free {
				t.Error("it has the lock of the names while it waits for something else")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// countingConn counts the round trips to the database.
type countingConn struct {
	net.Conn
	writes *int64
}

func (c countingConn) Write(b []byte) (int, error) {
	atomic.AddInt64(c.writes, 1)
	return c.Conn.Write(b)
}

// All requests that take the lock of the names wait for one another, so the time
// under it must not grow with what a tenant sends. One release with 60 services of
// 1000 dashes each stopped the controller for 8 s, with one query per dash.
func TestServiceOwnersInOneQuery(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_query")
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest_names_query")
	if err != nil {
		t.Fatal(err)
	}
	var writes int64
	dial := (&net.Dialer{}).Dial
	cfg.Dial = func(network, addr string) (net.Conn, error) {
		conn, err := dial(network, addr)
		return countingConn{conn, &writes}, err
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, AfterConnect: PrepareStatements, MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	counted := postgres.New(pool, nil)
	routes := NewRouteRepo(counted)
	apps, releases := NewAppRepo(counted, "", routes), NewReleaseRepo(counted, nil, nil)

	many := func(app *ct.App, n int) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, app.Name+strings.Repeat("-a", 20)+"-"+random.String(8))
		}
		return out
	}
	for _, tc := range []struct {
		what string
		do   func(app *ct.App, services []string) error
	}{
		{"release", func(app *ct.App, services []string) error { return releases.Add(servicesRelease(app, services...)) }},
		{"route", func(app *ct.App, services []string) error { return routes.AddOwned(domainRoute(app, services[0]), app) }},
		{"changed route", func(app *ct.App, services []string) error {
			r := domainRoute(app, app.Name+"-web")
			if err := NewRouteRepo(db).Add(r); err != nil {
				return err
			}
			r.Service = services[0]
			return routes.UpdateOwned(r, app)
		}},
		{"renamed app", func(app *ct.App, services []string) error {
			if err := NewRouteRepo(db).Add(domainRoute(app, services[0])); err != nil {
				return err
			}
			if err := NewReleaseRepo(db, nil, nil).Add(servicesRelease(app, services...)); err != nil {
				return err
			}
			_, err := apps.Update(app.ID, map[string]interface{}{"name": app.Name + "x"})
			return err
		}},
		{"refused rename", func(app *ct.App, services []string) error {
			r := servicesRelease(app, services...)
			if err := NewReleaseRepo(db, nil, nil).Add(r); err != nil {
				return err
			}
			if err := db.Exec("UPDATE apps SET release_id = $1 WHERE app_id = $2", r.ID, app.ID); err != nil {
				return err
			}
			_, err := apps.Update(app.ID, map[string]interface{}{"name": app.Name + "x"})
			if err == nil || !strings.Contains(err.Error(), "its release declares the services") {
				return fmt.Errorf("the rename: %v", err)
			}
			return nil
		}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			var got [2]int64
			for i, large := range []bool{false, true} {
				app := &ct.App{Name: "n190q-" + random.String(8)}
				if err := NewAppRepo(db, "", nil).Add(app); err != nil {
					t.Fatal(err)
				}
				services := []string{app.Name + "-web"}
				if large {
					services = many(app, 100)
				}
				before := atomic.LoadInt64(&writes)
				if err := tc.do(app, services); err != nil {
					t.Fatal(err)
				}
				got[i] = atomic.LoadInt64(&writes) - before
			}
			if got[0] == 0 || got[0] != got[1] {
				t.Errorf("one short service takes %d messages to the database, 100 services with many dashes take %d", got[0], got[1])
			}
		})
	}
}

// A rename moves the routes of its app. One that is created or changed meanwhile would
// go on leading to the old name, which somebody else can take. The rename has the app
// and then takes the routes, so a route that is taken before its app is a deadlock.
func TestARouteWaitsForTheRenameOfItsApp(t *testing.T) {
	const dbname = "controllertest_names_rename"
	db := smallPoolDB(t, dbname)
	routes := NewRouteRepo(db)
	apps := NewAppRepo(db, "", routes)
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pgx.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	for _, typ := range []string{"http", "tcp"} {
		for what, tc := range map[string]struct {
			do   func(app *ct.App, r *router.Route, newRoute func(service string) *router.Route) error
			want error
		}{
			"new": {func(app *ct.App, r *router.Route, newRoute func(string) *router.Route) error {
				return routes.AddOwned(newRoute(app.Name+"-api"), app)
			}, ErrRouteServiceTaken},
			"new, with the new name": {func(app *ct.App, r *router.Route, newRoute func(string) *router.Route) error {
				return routes.AddOwned(newRoute(app.Name+"-new-api"), app)
			}, nil},
			"changed": {func(app *ct.App, r *router.Route, _ func(string) *router.Route) error {
				r.Leader = true
				return routes.UpdateOwned(r, app)
			}, ErrRouteServiceTaken},
			"changed by an admin": {func(app *ct.App, r *router.Route, _ func(string) *router.Route) error {
				r.Service = "postgres"
				return routes.Update(r)
			}, nil},
			"deleted": {func(app *ct.App, r *router.Route, _ func(string) *router.Route) error { return routes.Delete(r) }, nil},
		} {
			t.Run(typ+" "+what, func(t *testing.T) {
				app := &ct.App{Name: "n199r-" + random.String(8)}
				if err := apps.Add(app); err != nil {
					t.Fatal(err)
				}
				newRoute := func(service string) *router.Route {
					r := domainRoute(app, service)
					if typ == "tcp" {
						r = (&router.TCPRoute{Service: service}).ToRoute()
						r.ParentRef = ct.RouteParentRefPrefix + app.ID
					}
					return r
				}
				r := newRoute(app.Name + "-web")
				if err := routes.Add(r); err != nil {
					t.Fatal(err)
				}
				// What AppRepo.Update does.
				tx, err := other.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				run := func(statement string, args ...interface{}) {
					t.Helper()
					if _, err := tx.Exec(statement, args...); err != nil {
						t.Fatal(err)
					}
				}
				run("SELECT 1 FROM apps WHERE app_id = $1 FOR UPDATE", app.ID)
				run("UPDATE apps SET name = name || '-new' WHERE app_id = $1", app.ID)
				done := make(chan error, 1)
				go func() { done <- tc.do(app, r, newRoute) }()
				for start, waiting := time.Now(), 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
					if err := tx.QueryRow("SELECT count(*)::int FROM pg_locks WHERE NOT granted").Scan(&waiting); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-done:
						t.Fatalf("it did not wait: %v", err)
					default:
					}
					if time.Since(start) > 10*time.Second {
						t.Fatal("nobody waits")
					}
				}
				run("SET LOCAL lock_timeout = '2s'")
				run(fmt.Sprintf("UPDATE %s_routes SET service = $2 WHERE id = $1", typ), r.ID, app.Name+"-new-web")
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != tc.want {
					t.Errorf("got %v, want %v", err, tc.want)
				}
				var old int
				if err := db.QueryRow(fmt.Sprintf("SELECT count(*)::int FROM %s_routes WHERE deleted_at IS NULL AND service IN ($1::text || '-web', $1::text || '-api')", typ), app.Name).Scan(&old); err != nil {
					t.Fatal(err)
				}
				if old != 0 {
					t.Errorf("%d routes lead to the old name", old)
				}
			})
		}
	}
}

// The name of a new system app is looked up while everybody else waits. A tenant can
// have any number of releases of 16 MiB, so the lookup must not read them.
func TestSystemNameIsCheckedWithoutTheReleases(t *testing.T) {
	const dbname = "controllertest_names_scan"
	db := smallPoolDB(t, dbname)
	routes := NewRouteRepo(db)
	apps, releases := NewAppRepo(db, "", routes), NewReleaseRepo(db, nil, nil)
	tag := "n190q-" + random.String(6)
	tenant := &ct.App{Name: tag}
	if err := apps.Add(tenant); err != nil {
		t.Fatal(err)
	}
	if err := releases.Add(servicesRelease(tenant, tag+"-web", tag+"-1-web", tag+"-20")); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pgx.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec("LOCK TABLE releases IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"-1": "in use as a service name", "-20": "in use as a service name", "-2": "", "-3": ""} {
		done := make(chan error, 1)
		go func() {
			tx, err := db.Begin()
			if err == nil {
				err = lockSystemName(tx, &ct.App{Name: tag + name, Meta: map[string]string{"flynn-system-app": "true"}}, false)
				tx.Rollback() // The next one gets this connection: a new one waits too.
			}
			done <- err
		}()
		select {
		case err := <-done:
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%s: %v, want %q", name, err, want)
			}
		case <-time.After(3 * time.Second):
			var waits string
			if err := lock.QueryRow("SELECT string_agg(query, '; ') FROM pg_stat_activity WHERE wait_event_type = 'Lock'").Scan(&waits); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("%s: it reads the releases: %s", name, waits)
		}
	}
}

// The database keeps the services of each release that can run, whoever writes it.
func TestReleaseServicesFollowTheReleases(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_services")
	apps, releases := NewAppRepo(db, "", NewRouteRepo(db)), NewReleaseRepo(db, nil, nil)
	app := &ct.App{Name: "n190v-" + random.String(6)}
	if err := apps.Add(app); err != nil {
		t.Fatal(err)
	}
	check := func(release *ct.Release, want ...string) {
		t.Helper()
		if got := storedServices(t, db, release.ID); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	release := servicesRelease(app, app.Name+"-b", app.Name+"-c", app.Name+"-b", "")
	release.Processes["db"] = ct.ProcessType{Service: app.Name}
	release.Processes["none"] = ct.ProcessType{}
	if err := releases.Add(release); err != nil {
		t.Fatal(err)
	}
	check(release, app.Name+"-", app.Name+"-b-", app.Name+"-c-")
	if err := releases.UpdateProcesses(release.ID, map[string]ct.ProcessType{"db": {Service: app.Name + "-d"}}); err != nil {
		t.Fatal(err)
	}
	check(release, app.Name+"-d-")
	if err := db.Exec("UPDATE releases SET deleted_at = now() WHERE release_id = $1", release.ID); err != nil {
		t.Fatal(err)
	}
	check(release)
	// A name has at most 100 characters, so more of a service is of no use, and an
	// index takes no value of any length.
	long := &ct.Release{ID: random.UUID(), AppID: app.ID, Processes: map[string]ct.ProcessType{"a": {Service: strings.Repeat("a", 9000)}, "b": {Service: strings.Repeat("a", 101)}, "c": {Service: strings.Repeat("a", 100)}}}
	if err := db.Exec("INSERT INTO releases (release_id, app_id, processes) VALUES ($1, $2, $3)", long.ID, app.ID, long.Processes); err != nil {
		t.Fatal(err)
	}
	check(long, strings.Repeat("a", 100)+"-", strings.Repeat("a", 101))
}

func storedServices(t testing.TB, db *postgres.DB, release string) []string {
	t.Helper()
	var out []string
	rows, err := db.Query("SELECT service FROM release_services WHERE release_id = $1 ORDER BY service", release)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var service string
		if err := rows.Scan(&service); err != nil {
			t.Fatal(err)
		}
		out = append(out, service)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// What was there before the migration counts too: also a switch that the update of the
// controller interrupts.
func TestMigrateServiceNames(t *testing.T) {
	const dbname = "controllertest_migrate_names"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	db := postgres.New(pool, nil)
	at := slices.IndexFunc(*migrations, func(m postgres.Migration) bool { return m.ID == 113 })
	if at < 0 {
		t.Fatal("no migration 113")
	}
	if err := (*migrations)[:at].Migrate(db); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...interface{}) {
		t.Helper()
		if err := db.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	system := map[string]string{"flynn-system-app": "true"}
	former := map[string]string{
		"redis-harbor-48291-retired1":       "redis-harbor-48291",
		"redis-harbor-48292-retired1-12345": "redis-harbor-48292",
		"redis-harbor-48293":                "",
		"redis-harbor-48294-retired1-x":     "",
	}
	for name := range former {
		exec("INSERT INTO apps (app_id, name, meta) VALUES ($1, $2, $3)", random.UUID(), name, system)
	}
	tenant := random.UUID()
	exec("INSERT INTO apps (app_id, name) VALUES ($1, 'shop-retired1')", tenant)
	former["shop-retired1"] = ""
	releases := map[string]string{
		`{"web": {"service": "shop-web", "ports": [{"port": 1}, {"service": {"name": "shop-db"}}, {"service": null}]}, "b": {}}`: "shop-db- shop-web-",
		`{"web": {"service": 3, "ports": {"service": {"name": "x"}}}, "b": null, "c": [1]}`:                                      "x-",
		`null`: "",
		`[]`:   "",
	}
	ids := map[string]string{}
	for processes := range releases {
		ids[processes] = random.UUID()
		exec("INSERT INTO releases (release_id, app_id, processes) VALUES ($1, $2, $3::text::jsonb)", ids[processes], tenant, processes)
	}
	deleted := random.UUID()
	exec(`INSERT INTO releases (release_id, app_id, processes, deleted_at) VALUES ($1, $2, '{"web": {"service": "shop-old"}}', now())`, deleted, tenant)

	if err := (*migrations)[at : at+1].Migrate(db); err != nil {
		t.Fatal(err)
	}
	for name, want := range former {
		var got string
		if err := db.QueryRow("SELECT array_to_string(former_names, ' ') FROM apps WHERE name = $1", name).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s had the names %q, want %q", name, got, want)
		}
	}
	for processes, want := range releases {
		if got := strings.Join(storedServices(t, db, ids[processes]), " "); got != want {
			t.Errorf("%s: %q, want %q", processes, got, want)
		}
	}
	if got := storedServices(t, db, deleted); len(got) != 0 {
		t.Errorf("a deleted release has the services %q", got)
	}
}

// A route can be made while the new app waits for the lock, and somebody can be changing it
// when the app has the lock (NEW-242). Each would wait for the other, if the app kept the lock.
func TestANewAppWaitsForARouteWithoutTheLock(t *testing.T) {
	const name = "controllertest_refuse_wait"
	db := smallPoolDB(t, name)
	routes := NewRouteRepo(db)
	apps := NewAppRepo(db, "", routes)
	cfg, err := pgtestutils.ConnConfigForDatabase(name)
	if err != nil {
		t.Fatal(err)
	}
	var conns [2]*pgx.Conn
	for i := range conns {
		if conns[i], err = pgx.Connect(cfg); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Close()
	}
	gate, change := conns[0], conns[1]
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	waiting := func(n int) {
		t.Helper()
		for start, got := time.Now(), 0; got != n; time.Sleep(10 * time.Millisecond) {
			must(gate.QueryRow("SELECT count(DISTINCT pid)::int FROM pg_locks WHERE NOT granted").Scan(&got))
			if time.Since(start) > 10*time.Second {
				t.Fatalf("%d wait, not %d", got, n)
			}
		}
	}
	app := &ct.App{Name: "n242w-" + random.String(8)}
	must(apps.Add(app))

	_, err = gate.Exec("SELECT pg_advisory_lock_shared($1)", serviceNamesLock)
	must(err)
	added := make(chan error, 1)
	go func() { added <- apps.Add(&ct.App{Name: app.Name + "-admin", OwnerAccount: "org:n242"}) }()
	waiting(1)
	route := domainRoute(app, app.Name+"-admin-web")
	must(routes.Add(route))
	tx, err := change.Begin()
	must(err)
	defer tx.Rollback()
	_, err = tx.Exec("SELECT 1 FROM http_routes WHERE id = $1 FOR UPDATE", route.ID)
	must(err)
	changed := make(chan error, 1)
	go func() {
		_, err := tx.Exec("SELECT pg_advisory_xact_lock_shared($1)", serviceNamesLock)
		if err == nil {
			err = tx.Commit()
		}
		changed <- err
	}()
	waiting(2)
	_, err = gate.Exec("SELECT pg_advisory_unlock_shared($1)", serviceNamesLock)
	must(err)
	must(<-changed)
	must(<-added)
	got, err := routes.Get("http", route.ID)
	must(err)
	if want := "refused." + route.ID[:8] + "." + app.Name + "-admin-web"; got.Service != want {
		t.Fatalf("got %q, want %q", got.Service, want)
	}
}

// NEW-242: a deferred check of a route runs at the commit, once for each changed route, and
// reads all routes. Under the lock of the names it stopped every new app, route and release of
// the cluster for seconds.
func TestDeferredChecksRunBeforeTheNamesAreLocked(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_deferred")
	routes := NewRouteRepo(db)
	apps := NewAppRepo(db, "", routes)
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE FUNCTION names_are_free() RETURNS trigger AS $$
BEGIN
	IF EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND objid = %d AND pid = pg_backend_pid()) THEN
		RAISE EXCEPTION 'a check runs under the lock of the names';
	END IF;
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`, serviceNamesLock),
		`CREATE CONSTRAINT TRIGGER names_are_free AFTER INSERT OR UPDATE ON http_routes
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE PROCEDURE names_are_free()`,
	} {
		if err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for what, do := range map[string]func(app *ct.App, name string) error{
		"new app": func(_ *ct.App, name string) error {
			return apps.Add(&ct.App{Name: name + "-new", OwnerAccount: "org:other"})
		},
		"renamed app": func(app *ct.App, name string) error {
			_, err := apps.Update(app.ID, map[string]interface{}{"name": name + "-b"})
			return err
		},
		"transferred app": func(app *ct.App, name string) error {
			theirs := &ct.App{Name: name + "-t", OwnerAccount: "org:other"}
			if err := apps.Add(theirs); err != nil {
				return err
			}
			if err := routes.Add(domainRoute(theirs, app.Name)); err != nil {
				return err
			}
			return NewTenancyRepo(db).TransferApp(app.ID, "org:third")
		},
		"renamed app that becomes one of the system": func(app *ct.App, name string) error {
			_, err := apps.Update(app.ID, map[string]interface{}{"name": name + "-sys", "meta": map[string]interface{}{"flynn-system-app": "true"}})
			return err
		},
		"new route": func(app *ct.App, _ string) error { return routes.AddOwned(domainRoute(app, app.Name+"-db"), app) },
	} {
		name := "n242d-" + random.String(8)
		app := &ct.App{Name: name + "-a", OwnerAccount: "org:one"}
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
		for _, service := range []string{name + "-new-web", app.Name + "-web"} {
			if err := routes.Add(domainRoute(app, service)); err != nil {
				t.Fatal(err)
			}
		}
		if err := do(app, name); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// The check of the limit says the same when it runs before the lock of the names.
func TestTwoRoutesWithDifferentLimitsAtOnce(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_limits")
	routes := NewRouteRepo(db)
	apps := NewAppRepo(db, "", routes)
	app := &ct.App{Name: "n242l-" + random.String(8), OwnerAccount: "org:one"}
	if err := apps.Add(app); err != nil {
		t.Fatal(err)
	}
	limited := func(limit int) *router.Route {
		r := domainRoute(app, app.Name+"-web")
		r.MaxConcurrentRequests = limit
		return r
	}
	r := limited(10)
	// The route waits for its domain, and another one of the app comes meanwhile.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const insert = `INSERT INTO http_routes (parent_ref, service, domain, path, max_concurrent_requests) VALUES ($1, $2, $3, '/', $4)`
	if err := tx.Exec(insert, "other", app.Name+"-web", r.Domain, 10); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- routes.AddOwned(r, app) }()
	for start, waiting := time.Now(), 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.QueryRow("SELECT count(*)::int FROM pg_locks WHERE NOT granted").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("it does not wait")
		}
	}
	if err := db.Exec(insert, r.ParentRef, r.Service, "other-"+r.Domain, 20); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != ErrHTTPConcurrencyMismatch {
		t.Errorf("got %v", err)
	}
}

// planOf is the plan of a query that must use indexes where it can.
func planOf(t *testing.T, db *postgres.DB, query string) string {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec("SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query("EXPLAIN " + query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "\n")
}

// The triggers run these for each changed route, up to thousands of times for one new app.
func TestTheChecksOfARouteUseAnIndex(t *testing.T) {
	db := smallPoolDB(t, "controllertest_names_index")
	for _, stmt := range []string{
		`INSERT INTO http_routes (parent_ref, service, domain, path) SELECT 'p' || i, 's' || i, i || '.example.com', '/' FROM generate_series(1, 1000) i`,
		`ANALYZE http_routes`,
	} {
		if err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for index, where := range map[string]string{
		"http_routes_parent_ref_idx":    "parent_ref = 'x' AND deleted_at IS NULL AND max_concurrent_requests <> 1",
		"http_routes_exact_service_idx": "service = 'x' AND deleted_at IS NULL AND drain_backends <> true",
	} {
		if plan := planOf(t, db, "SELECT 1 FROM http_routes WHERE "+where); !strings.Contains(plan, index) {
			t.Errorf("no %s in:\n%s", index, plan)
		}
	}
}

// CORE-30-F3: the list asks for the last transfer of each app that somebody else owns. With
// 3,000 of them it took 14 s, on one of the few connections.
func TestTheLastTransferOfAnAppUsesAnIndex(t *testing.T) {
	db := smallPoolDB(t, "controllertest_leftovers_index")
	for _, stmt := range []string{
		`INSERT INTO core_audit (actor, action, app_id) SELECT 'a', CASE i % 10 WHEN 0 THEN 'app.transfer' ELSE 'app.create' END, gen_random_uuid() FROM generate_series(1, 5000) i`,
		`ANALYZE core_audit`,
	} {
		if err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range tenancyLeftoverQueries {
		plan := planOf(t, db, q.query)
		if q.kind == ct.TenancyAppOfNoAdmin && !strings.Contains(plan, "core_audit_transfer_idx") {
			t.Errorf("%s reads the whole audit log for each app:\n%s", q.kind, plan)
		}
	}
}
