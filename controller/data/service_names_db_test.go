package data

import (
	"fmt"
	"net"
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
