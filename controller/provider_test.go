package main

import (
	"fmt"
	"time"

	. "github.com/flynn/go-check"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// platformProvider is the provider of the database of the platform. A test
// cannot make a second one with this URL.
func (s *S) platformProvider(c *C) *ct.Provider {
	const url = "http://postgres-api.discoverd/databases"
	list, err := s.c.ProviderList()
	c.Assert(err, IsNil)
	for _, p := range list {
		if p.URL == url {
			return p
		}
	}
	return s.createTestProvider(c, &ct.Provider{URL: url, Name: "platform-postgres"})
}

// NEW-191: a plugin that is installed again can have another URL.
func (s *S) TestUpdateProviderURL(c *C) {
	tag := "n191-" + random.String(6)
	url := func(n string) string { return "http://" + tag + "-" + n + ".discoverd/things" }
	p := s.createTestProvider(c, &ct.Provider{URL: url("a"), Name: tag, TenantSafe: true})
	other := s.createTestProvider(c, &ct.Provider{URL: url("other"), Name: tag + "-other"})
	check := func(id, name, url string, safe bool) {
		got, err := s.c.GetProvider(id)
		c.Assert(err, IsNil)
		c.Assert([]any{got.Name, got.URL, got.TenantSafe}, DeepEquals, []any{name, url, safe})
	}

	sent := &ct.Provider{ID: p.ID, Name: "ignored", URL: url("b"), TenantSafe: true}
	c.Assert(s.c.UpdateProvider(sent), IsNil)
	c.Assert(sent.URL, Equals, url("b"))
	check(p.ID, tag, url("b"), true)
	// An older flynn-host sends the flag alone.
	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: p.ID}), IsNil)
	check(p.ID, tag, url("b"), false)

	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: p.ID, URL: other.URL}), ErrorMatches, ".*url.*another provider.*")
	for _, bad := range []string{"//" + tag + ".discoverd/things", "http:///things", "http://%zz"} {
		c.Assert(s.c.UpdateProvider(&ct.Provider{ID: p.ID, URL: bad}), ErrorMatches, ".*url.*must be the full URL.*", Commentf("%s", bad))
	}
	platform := s.platformProvider(c)
	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: platform.ID, URL: url("c")}), ErrorMatches, ".*url.*platform.*")
	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: p.ID, URL: "http://postgres-api.discoverd:80/databases"}), ErrorMatches, ".*url.*platform.*")
	c.Assert(s.c.UpdateProvider(&ct.Provider{ID: platform.ID, URL: platform.URL, TenantSafe: platform.TenantSafe}), IsNil)
	check(platform.ID, platform.Name, platform.URL, platform.TenantSafe)
	check(p.ID, tag, url("b"), false)
}

func (s *S) TestDeleteProvider(c *C) {
	tag := "n191d-" + random.String(6)
	newProvider := func() *ct.Provider {
		return s.createTestProvider(c, &ct.Provider{URL: "http://" + tag + ".discoverd/things", Name: tag})
	}
	p := newProvider()
	app := s.createTestApp(c, &ct.App{Name: tag})
	resource := func(p *ct.Provider, apps ...string) *ct.Resource {
		r := &ct.Resource{ID: random.UUID(), ProviderID: p.ID, ExternalID: "/things/" + random.String(8), Env: map[string]string{"A": "b"}, Apps: apps}
		c.Assert(s.c.PutResource(r), IsNil)
		return r
	}
	remove := func(r *ct.Resource) {
		c.Assert(s.hc.db.Exec("UPDATE resources SET deleted_at = now() WHERE resource_id = $1", r.ID), IsNil)
	}
	const inUse = ".*still has .*resource.*"

	// A resource without an app is in use too: it has data.
	alone, attached := resource(p), resource(p, app.ID)
	c.Assert(s.c.DeleteProvider(p.ID), ErrorMatches, inUse)
	remove(alone)
	c.Assert(s.c.DeleteProvider(p.Name), ErrorMatches, inUse)
	// The resource is gone, but an app still has it.
	remove(attached)
	c.Assert(s.c.DeleteProvider(p.ID), ErrorMatches, inUse)
	c.Assert(s.hc.db.Exec("UPDATE app_resources SET deleted_at = now() WHERE resource_id = $1", attached.ID), IsNil)
	got, err := s.c.GetProvider(p.ID)
	c.Assert(err, IsNil)
	c.Assert(got.URL, Equals, p.URL)

	c.Assert(s.c.DeleteProvider(p.Name), IsNil)
	for _, id := range []string{p.ID, p.Name} {
		_, err := s.c.GetProvider(id)
		c.Assert(err, Equals, controller.ErrNotFound)
		c.Assert(s.c.DeleteProvider(id), Equals, controller.ErrNotFound)
	}
	list, err := s.c.ProviderList()
	c.Assert(err, IsNil)
	for _, other := range list {
		c.Assert(other.ID, Not(Equals), p.ID)
	}
	// What is left of a deleted resource still knows the name of its provider.
	var name string
	c.Assert(s.hc.db.QueryRow("SELECT p.name FROM resources r JOIN providers p USING (provider_id) WHERE resource_id = $1", alone.ID).Scan(&name), IsNil)
	c.Assert(name, Equals, tag)

	// The plugin comes back with the same name and URL.
	again := newProvider()
	c.Assert(again.ID, Not(Equals), p.ID)
	resource(again)

	platform := s.platformProvider(c)
	c.Assert(s.c.DeleteProvider(platform.ID), ErrorMatches, ".*platform.*")
	_, err = s.c.GetProvider(platform.ID)
	c.Assert(err, IsNil)
}

// A provider is deleted while a resource of it is created. Whichever comes first,
// no resource is left without a provider.
func (s *S) TestDeleteProviderAndNewResourceAtTheSameTime(c *C) {
	const gateLock = 190191
	c.Assert(s.hc.db.Exec(fmt.Sprintf(`CREATE FUNCTION n191_gate() RETURNS TRIGGER AS $$ BEGIN PERFORM pg_advisory_xact_lock(%d); RETURN NEW; END $$ LANGUAGE plpgsql`, gateLock)), IsNil)
	defer s.hc.db.Exec("DROP FUNCTION n191_gate() CASCADE")
	c.Assert(s.hc.db.Exec(`CREATE TRIGGER n191_gate BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.object_type IN ('resource', 'provider_deletion')) EXECUTE PROCEDURE n191_gate()`), IsNil)
	for i := 0; i < 4; i++ {
		resourceFirst, byName := i%2 == 0, i > 1
		tag := "n191r-" + random.String(6)
		p := s.createTestProvider(c, &ct.Provider{URL: "http://" + tag + ".discoverd/things", Name: tag})
		remove := func() error {
			if byName {
				return s.c.DeleteProvider(p.Name)
			}
			return s.c.DeleteProvider(p.ID)
		}
		add := func() error {
			return s.c.PutResource(&ct.Resource{ID: random.UUID(), ProviderID: p.ID, ExternalID: "/things/1", Env: map[string]string{"A": "b"}})
		}
		order, want := []func() error{remove, add}, ".*not found.*"
		if resourceFirst {
			order, want = []func() error{add, remove}, ".*still has .*resource.*"
		}
		gate, err := s.hc.db.Begin()
		c.Assert(err, IsNil)
		defer gate.Rollback()
		c.Assert(gate.Exec("SELECT pg_advisory_xact_lock($1)", int64(gateLock)), IsNil)
		var results []chan error
		for i, do := range order {
			done := make(chan error, 1)
			go func() { done <- do() }()
			results = append(results, done)
			for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
				var waiting int
				c.Assert(s.hc.db.QueryRow(pgtestutils.LockWaiters).Scan(&waiting), IsNil)
				if waiting == i+1 {
					break
				}
				select {
				case err := <-done:
					c.Fatalf("resource first %v, by name %v: request %d did not wait: %v", resourceFirst, byName, i+1, err)
				default:
				}
				c.Assert(time.Since(start) < 20*time.Second, Equals, true, Commentf("%d requests wait", waiting))
			}
		}
		c.Assert(gate.Rollback(), IsNil)
		comment := Commentf("resource first: %v, by name: %v", resourceFirst, byName)
		c.Assert(<-results[0], IsNil, comment)
		c.Assert(<-results[1], ErrorMatches, want, comment)
	}
}
