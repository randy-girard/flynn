package main

import (
	"fmt"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

func engineApp(name string) *ct.App {
	return &ct.App{Name: name, Meta: map[string]string{"flynn-system-app": "true", "flynn-datastore": "true"}}
}

// NEW-190: the app frobdb-harbor may use every service name that starts with
// frobdb-harbor-, also that of an engine instance that does not exist yet. The
// name of an app of the system and a service of a tenant are never the same,
// whichever comes first.
func (s *S) TestSystemAppCannotGetATenantsServiceName(c *C) {
	tag := "n190-" + random.String(6)
	tenant := s.createTestApp(c, &ct.App{Name: tag})
	name := func(n string) string { return tag + "-" + n }
	release := func(app *ct.App, proc ct.ProcessType) (*ct.Release, error) {
		r := &ct.Release{AppID: app.ID, Processes: map[string]ct.ProcessType{"web": {}, "db": proc}}
		return r, s.c.CreateRelease(app.ID, r)
	}
	port := func(service string) ct.ProcessType {
		return ct.ProcessType{Ports: []ct.Port{{Port: 7654, Proto: "tcp", Service: &host.Service{Name: service}}}}
	}

	// The service first. It counts in every release that can still run, not only
	// in the current one.
	first, err := release(tenant, port(name("48291")))
	c.Assert(err, IsNil)
	_, err = release(tenant, ct.ProcessType{Service: name("48292-api")})
	c.Assert(err, IsNil)
	last, err := release(tenant, ct.ProcessType{Service: name("web")})
	c.Assert(err, IsNil)
	c.Assert(s.c.SetAppRelease(tenant.ID, last.ID), IsNil)
	// The message is for the tenant that asked for the add-on too.
	refused := func(name string) string {
		return fmt.Sprintf(`.*name "%s" is in use as a service name of another app`, name)
	}
	c.Assert(s.c.CreateApp(engineApp(name("48291"))), ErrorMatches, refused(name("48291")))
	c.Assert(s.c.CreateApp(engineApp(name("48292"))), ErrorMatches, refused(name("48292")))
	_, err = s.c.GetApp(name("48291"))
	c.Assert(err, NotNil)

	// Another name is free, also one that only starts the same.
	free := engineApp(name("4829"))
	c.Assert(s.c.CreateApp(free), IsNil)
	c.Assert(s.c.UpdateApp(&ct.App{ID: free.ID, Name: name("48291")}), ErrorMatches, refused(name("48291")))
	c.Assert(s.c.UpdateApp(&ct.App{ID: free.ID, Name: name("48293")}), IsNil)

	// An app gets the marks of the system later.
	late := s.createTestApp(c, &ct.App{Name: name("48292")})
	c.Assert(s.c.UpdateApp(&ct.App{ID: late.ID, Meta: map[string]string{"note": "x"}}), IsNil)
	c.Assert(s.c.UpdateAppMeta(&ct.App{ID: late.ID, Meta: map[string]string{"flynn-system-app": "true"}}), ErrorMatches, refused(name("48292")))

	// The app first.
	_, err = release(tenant, port(name("48293")))
	c.Assert(err, ErrorMatches, ".*belongs to another app.*")

	// The release or the app of the tenant is gone.
	c.Assert(s.hc.db.Exec("UPDATE releases SET deleted_at = now() WHERE release_id = $1", first.ID), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48291"))), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id IN ($1, $2)", tenant.ID, late.ID), IsNil)
	c.Assert(s.c.CreateApp(engineApp(name("48292"))), IsNil)

	// A system app may declare what it wants.
	system := s.createTestApp(c, engineApp(tag+"s"))
	_, err = release(system, port(tag+"s-48291"))
	c.Assert(err, IsNil)
	c.Assert(s.c.CreateApp(engineApp(tag+"s-48291")), IsNil)
	// So does an instance that serves the name of the one it replaced.
	_, err = release(system, port(tag+"s-48291"))
	c.Assert(err, IsNil)
}

// Both requests are in the database before one of them commits. The second one
// must wait for the first and see it.
func (s *S) TestSystemAppAndTenantsServiceAtTheSameTime(c *C) {
	// Each of them writes an event before it commits, and waits there while the
	// test holds the lock.
	const gateLock = 190190
	c.Assert(s.hc.db.Exec(fmt.Sprintf(`CREATE FUNCTION n190_gate() RETURNS TRIGGER AS $$ BEGIN PERFORM pg_advisory_xact_lock(%d); RETURN NEW; END $$ LANGUAGE plpgsql`, gateLock)), IsNil)
	defer s.hc.db.Exec("DROP FUNCTION n190_gate() CASCADE")
	c.Assert(s.hc.db.Exec(`CREATE TRIGGER n190_gate BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.object_type IN ('app', 'release')) EXECUTE PROCEDURE n190_gate()`), IsNil)
	// The gate is no connection of the pool, which the requests need.
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest")
	c.Assert(err, IsNil)
	conn, err := pgx.Connect(cfg)
	c.Assert(err, IsNil)
	defer conn.Close()
	for _, releaseFirst := range []bool{true, false} {
		tag := "n190r-" + random.String(6)
		tenant := s.createTestApp(c, &ct.App{Name: tag})
		service := tag + "-48291"
		release := func() error {
			return s.c.CreateRelease(tenant.ID, &ct.Release{AppID: tenant.ID, Processes: map[string]ct.ProcessType{"db": {Service: service}}})
		}
		app := func() error { return s.c.CreateApp(engineApp(service)) }
		order := []func() error{app, release}
		want := ".*belongs to another app.*"
		if releaseFirst {
			order = []func() error{release, app}
			want = ".*in use as a service name.*"
		}

		_, err := conn.Exec("SELECT pg_advisory_lock($1)", int64(gateLock))
		c.Assert(err, IsNil)
		var results []chan error
		for i, do := range order {
			done := make(chan error, 1)
			go func() { done <- do() }()
			results = append(results, done)
			for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
				var waiting int
				c.Assert(conn.QueryRow("SELECT count(DISTINCT pid)::int FROM pg_locks WHERE locktype = 'advisory' AND NOT granted").Scan(&waiting), IsNil)
				if waiting == i+1 {
					break
				}
				select {
				case err := <-done:
					c.Fatalf("request %d did not wait: %v", i+1, err)
				default:
				}
				c.Assert(time.Since(start) < 20*time.Second, Equals, true, Commentf("%d requests wait", waiting))
			}
		}
		_, err = conn.Exec("SELECT pg_advisory_unlock($1)", int64(gateLock))
		c.Assert(err, IsNil)
		c.Assert(<-results[0], IsNil, Commentf("release first: %v", releaseFirst))
		c.Assert(<-results[1], ErrorMatches, want, Commentf("release first: %v", releaseFirst))
	}
}
