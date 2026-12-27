package main

import (
	"strings"

	. "github.com/flynn/go-check"
	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

// tenancyLeftovers are those of the apps whose names start with prefix.
func (s *S) tenancyLeftovers(c *C, prefix string) map[ct.TenancyLeftover]bool {
	var rows []*ct.TenancyLeftover
	c.Assert(s.c.(*v1controller.Client).Get("/cluster/tenancy-leftovers", &rows), IsNil)
	found := map[ct.TenancyLeftover]bool{}
	for _, row := range rows {
		if strings.HasPrefix(row.App, prefix) {
			c.Assert(found[*row], Equals, false, Commentf("twice: %v", *row))
			found[*row] = true
		}
	}
	return found
}

func (s *S) handleOf(c *C, account string) string {
	var handle string
	c.Assert(s.hc.db.QueryRow("SELECT handle FROM handles WHERE account = $1", account).Scan(&handle), IsNil)
	return handle
}

// CORE-30-F3: before CORE-30 a tenant could make an app in any account.
func (s *S) TestListAppsCreatedOutsideOwner(c *C) {
	tenant, a, _ := s.tenantAndAdmin(c)
	_, b, _ := s.tenantAndAdmin(c)
	operator := s.createLoginUser(c, "op-"+random.String(6)+"@flynn.test", "op-"+random.String(6), "pw-c30f3", true)
	userA := strings.TrimPrefix(a, "user:")
	tag := "c30f3-" + random.String(6)
	org := func(role string) string {
		account := "org:" + random.UUID()
		if role != "" {
			c.Assert(s.hc.db.Exec("INSERT INTO memberships (user_id, subject, role) VALUES ($1, $2, $3)", userA, account, role), IsNil)
		}
		return account
	}
	collab := func(role string) string {
		_, account, _ := s.tenantAndAdmin(c)
		c.Assert(s.hc.db.Exec("INSERT INTO account_collaborators (account, user_id, role) VALUES ($1, $2, $3)", account, userA, role), IsNil)
		return account
	}
	orgs := map[string]string{"owner": org("owner"), "admin": org("admin"), "member": org("member"), "billing": org("billing"), "none": org("")}
	manage := collab("manage")
	want := map[ct.TenancyLeftover]bool{}
	apps := map[string]*ct.App{}
	for name, tc := range map[string]struct {
		owner, creator string
		listed         bool
	}{
		"own": {a, userA, false}, "foreign": {b, userA, true}, "transferred": {b, userA, false}, "again": {b, userA, true},
		"org-owner": {orgs["owner"], userA, false}, "org-admin": {orgs["admin"], userA, false},
		"org-member": {orgs["member"], userA, true}, "org-billing": {orgs["billing"], userA, true}, "org-none": {orgs["none"], userA, true},
		"collab-admin": {collab("admin"), userA, false}, "collab-manage": {manage, userA, true},
		"operator": {b, operator.ID, false}, "nobody": {b, "", false}, "unowned": {"", userA, false},
		"deleted": {b, userA, false}, "system": {b, userA, false},
	} {
		app := &ct.App{Name: tag + "-" + name}
		if name == "system" {
			app.Meta = map[string]string{"flynn-system-app": "true"}
		}
		c.Assert(s.c.CreateApp(app), IsNil)
		c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = NULLIF($2, ''), created_by = NULLIF($3, '')::uuid WHERE app_id = $1", app.ID, tc.owner, tc.creator), IsNil)
		apps[name] = app
		if tc.listed {
			account := tc.owner
			if strings.HasPrefix(account, "user:") {
				account = s.handleOf(c, account)
			}
			want[ct.TenancyLeftover{Kind: ct.TenancyAppOfNoAdmin, App: app.Name, Account: account, Other: s.handleOf(c, a)}] = true
		}
	}
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", apps["deleted"].ID), IsNil)
	// Somebody who may do it gave the app to the account. Only the last time counts.
	c.Assert(s.transferApp(apps["transferred"], b), IsNil)
	c.Assert(s.transferApp(apps["again"], b), IsNil)
	c.Assert(s.transferApp(apps["again"], a), IsNil)
	c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", apps["again"].ID, b), IsNil)
	c.Assert(s.tenancyLeftovers(c, tag), DeepEquals, want)

	// The remedies: give it to its creator, or confirm the account that has it.
	c.Assert(s.transferApp(apps["foreign"], a), IsNil)
	c.Assert(s.transferApp(apps["org-none"], orgs["none"]), IsNil)
	left := s.tenancyLeftovers(c, tag)
	c.Assert(left, HasLen, len(want)-2)
	for row := range left {
		c.Assert(row.App, Not(Equals), apps["foreign"].Name)
		c.Assert(row.App, Not(Equals), apps["org-none"].Name)
	}

	err := tenant.(*v1controller.Client).Get("/cluster/tenancy-leftovers", nil)
	c.Assert(httphelper.IsForbidden(err), Equals, true, Commentf("%v", err))
}

// What NEW-246 and NEW-242 refuse now stays when it is older.
func (s *S) TestListNamesAndRoutesAcrossAccounts(c *C) {
	_, a, _ := s.tenantAndAdmin(c)
	_, b, _ := s.tenantAndAdmin(c)
	ha, hb := s.handleOf(c, a), s.handleOf(c, b)
	tag := "n242l-" + random.String(6)
	apps := map[string]*ct.App{}
	add := func(name, owner string, services ...string) *ct.App {
		app := &ct.App{Name: tag + name, OwnerAccount: a}
		c.Assert(s.c.CreateApp(app), IsNil)
		for _, service := range services {
			c.Assert(s.c.CreateRelease(app.ID, serviceRelease(app, tag+service)), IsNil)
		}
		c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = NULLIF($2, '') WHERE app_id = $1", app.ID, owner), IsNil)
		apps[name] = app
		return app
	}
	shop := add("", a, "-db", "-api-x-web", "-same", "-gone")
	for name, owner := range map[string]string{"-web": b, "-db": b, "-api": b, "-api-x": "", "-apix": b, "-same": a, "-gone": b, "k": a, "k-web": b} {
		add(name, owner)
	}
	routes := map[string]string{}
	for _, service := range []string{"-web", "-db-web", "-api-x-y", "-api-z", "-same-web", "-gone-web", "-free"} {
		r := httpRoute(tag + service)
		c.Assert(s.c.CreateRoute(shop.ID, r), IsNil)
		routes[service] = r.FormattedID() + " to " + r.Service
	}
	tcp := tcpRoute(tag + "-db")
	c.Assert(s.c.CreateRoute(shop.ID, tcp), IsNil)
	for _, name := range []string{"-gone", "k"} {
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", apps[name].ID), IsNil)
	}
	system := s.createInstance(c, tag+"-48291", "")
	c.Assert(s.c.CreateRoute(shop.ID, httpRoute(system.Name)), IsNil)
	c.Assert(s.c.CreateRoute(system.ID, httpRoute(tag+"-db-web")), IsNil)

	want := map[ct.TenancyLeftover]bool{}
	for app, owner := range map[string]string{"-web": hb, "-db": hb, "-api": hb, "-api-x": ""} {
		want[ct.TenancyLeftover{Kind: ct.TenancySharedName, App: tag + app, Account: owner, Subject: tag + app, Other: tag, OtherAccount: ha}] = true
	}
	for service, to := range map[string]string{"-web": "-web", "-db-web": "-db", "-api-x-y": "-api-x", "-api-z": "-api"} {
		owner := hb
		if to == "-api-x" {
			owner = ""
		}
		want[ct.TenancyLeftover{Kind: ct.TenancyForeignRoute, App: tag, Account: ha, Subject: routes[service], Other: tag + to, OtherAccount: owner}] = true
	}
	want[ct.TenancyLeftover{Kind: ct.TenancyForeignRoute, App: tag, Account: ha, Subject: tcp.FormattedID() + " to " + tcp.Service, Other: tag + "-db", OtherAccount: hb}] = true
	got := s.tenancyLeftovers(c, tag)
	for row := range want {
		c.Check(got[row], Equals, true, Commentf("missing: %v", row))
	}
	for row := range got {
		c.Check(want[row], Equals, true, Commentf("too much: %v", row))
	}
}
