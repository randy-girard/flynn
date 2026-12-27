package main

import (
	"fmt"
	"strings"

	. "github.com/flynn/go-check"
	controller "github.com/randy-girard/flynn/controller/client"
	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

// NEW-246: the app with the name of a service gets what is sent there. A tenant could
// make "shop-web" while the app "shop" of another tenant served shop-web, and got a
// part of its requests; the next release of "shop" was refused.
func (s *S) TestATenantCannotTakeTheServiceOfAnotherTenant(c *C) {
	a, ownerA, admin := s.tenantAndAdmin(c)
	b, ownerB, _ := s.tenantAndAdmin(c)
	tag := "n246-" + random.String(6)
	shop := &ct.App{Name: tag}
	c.Assert(a.CreateApp(shop), IsNil)
	c.Assert(a.CreateRelease(shop.ID, &ct.Release{AppID: shop.ID, Processes: map[string]ct.ProcessType{
		"db": {Service: tag + "-db"}, "admin": {Service: tag + "-admin-web"},
	}}), IsNil)

	late := &ct.App{Name: tag + "-late"}
	c.Assert(b.CreateApp(late), IsNil)
	refused := func(name string, err error, what string) {
		c.Assert(err, ErrorMatches, fmt.Sprintf(`.*name "%s" is in use as a service name of another app`, name), Commentf(what))
		c.Assert(httphelper.IsValidationError(err), Equals, true)
		c.Assert(strings.Contains(err.Error(), ownerA), Equals, false)
	}
	// "-web" is where the route leads that an app gets by itself, so it counts before the
	// first release.
	for _, suffix := range []string{"-web", "-db", "-admin", "-admin-web"} {
		name := tag + suffix
		refused(name, b.CreateApp(&ct.App{Name: name}), "a tenant")
		refused(name, b.UpdateApp(&ct.App{ID: late.ID, Name: name}), "a rename")
		refused(name, admin.CreateApp(&ct.App{Name: name}), "a cluster admin")
		refused(name, s.c.CreateApp(&ct.App{Name: name}), "the cluster key")
		refused(name, s.c.CreateApp(&ct.App{Name: name, OwnerAccount: ownerB}), "the cluster key for a tenant")
	}
	for _, suffix := range []string{"-d", "-dbx", "-adm", "-web-2", "-admin-api"} {
		c.Assert(b.CreateApp(&ct.App{Name: tag + suffix}), IsNil, Commentf(suffix))
	}
	got, err := b.GetApp(late.ID)
	c.Assert(err, IsNil)
	c.Assert(got.Name, Equals, late.Name)

	// The apps of one account may share a name, as before.
	for _, client := range []controller.Client{a, s.c} {
		own := &ct.App{Name: tag + "-admin", OwnerAccount: ownerA}
		c.Assert(client.CreateApp(own), IsNil)
		c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", own.ID), IsNil)
	}
	org := "org:" + random.UUID()
	c.Assert(s.c.CreateApp(&ct.App{Name: tag + "o", OwnerAccount: org}), IsNil)
	c.Assert(s.c.CreateApp(&ct.App{Name: tag + "o-web", OwnerAccount: org}), IsNil)

	// A deleted app has no names.
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", shop.ID), IsNil)
	c.Assert(b.CreateApp(&ct.App{Name: tag + "-web"}), IsNil)
	c.Assert(b.UpdateApp(&ct.App{ID: late.ID, Name: tag + "-db"}), IsNil)
}

// The other direction (NEW-190): the app is there, and then somebody declares its name. No
// formation can run such a service, because there is no release with it.
func (s *S) TestATenantCannotDeclareTheNameOfAnotherTenantsApp(c *C) {
	a, _, _ := s.tenantAndAdmin(c)
	b, _, _ := s.tenantAndAdmin(c)
	tag := "n246d-" + random.String(6)
	shop := &ct.App{Name: tag}
	c.Assert(a.CreateApp(shop), IsNil)
	c.Assert(b.CreateApp(&ct.App{Name: tag + "-admin"}), IsNil)
	const taken = ".*belongs to another app.*"
	for _, service := range []string{"-admin", "-admin-web"} {
		c.Assert(a.CreateRelease(shop.ID, serviceRelease(shop, tag+service)), ErrorMatches, taken)
		c.Assert(s.c.CreateRelease(shop.ID, serviceRelease(shop, tag+service)), ErrorMatches, taken, Commentf("the cluster key"))
	}
	c.Assert(a.CreateRelease(shop.ID, serviceRelease(shop, tag+"-adm")), IsNil)
}

func (s *S) transferApp(app *ct.App, owner string) error {
	return s.c.(*v1controller.Client).Post("/apps/"+app.ID+"/transfer", &ct.TransferRequest{OwnerAccount: owner}, nil)
}

// Two apps of one account can share a name. A transfer of one of them would give the
// requests for it to another account.
func (s *S) TestATransferSharesNoServiceName(c *C) {
	a, ownerA, _ := s.tenantAndAdmin(c)
	_, ownerB, _ := s.tenantAndAdmin(c)
	owner := func(app *ct.App) string {
		got, err := s.c.GetApp(app.ID)
		c.Assert(err, IsNil)
		return got.OwnerAccount
	}
	for suffix, tc := range map[string]struct {
		declared string
		shared   bool
	}{
		"-web": {"", true}, "-admin": {"-admin-web", true}, "-db": {"-db", true},
		"-api": {"-apix", false}, "-other": {"", false},
	} {
		comment := Commentf(suffix)
		tag := "n246t-" + random.String(6)
		shop, second := &ct.App{Name: tag}, &ct.App{Name: tag + suffix}
		c.Assert(a.CreateApp(shop), IsNil)
		if tc.declared != "" {
			c.Assert(a.CreateRelease(shop.ID, serviceRelease(shop, tag+tc.declared)), IsNil)
		}
		c.Assert(a.CreateApp(second), IsNil)
		if tc.shared {
			for _, app := range []*ct.App{shop, second} {
				c.Assert(s.transferApp(app, ownerB), ErrorMatches, ".*uses the same service name.*", comment)
				c.Assert(owner(app), Equals, ownerA, comment)
			}
			// The second of the two may follow the first.
			c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", second.ID, ownerB), IsNil)
			c.Assert(s.transferApp(shop, ownerB), IsNil, comment)
			c.Assert(s.hc.db.Exec("UPDATE apps SET owner_account = $2 WHERE app_id = $1", second.ID, ownerA), IsNil)
			c.Assert(s.transferApp(second, ownerB), IsNil, comment)
			c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", second.ID), IsNil)
			c.Assert(s.transferApp(shop, ownerA), IsNil, comment)
			continue
		}
		c.Assert(s.transferApp(shop, ownerB), IsNil, comment)
		c.Assert(s.transferApp(second, ownerB), IsNil, comment)
		c.Assert(owner(shop), Equals, ownerB, comment)
	}
	// Apps of nobody are like those of another account.
	tag := "n246u-" + random.String(6)
	shop, second := &ct.App{Name: tag}, &ct.App{Name: tag + "-web"}
	c.Assert(s.c.CreateApp(shop), IsNil)
	c.Assert(s.c.CreateApp(second), IsNil)
	c.Assert(transfer(shop, ownerB), ErrorMatches, ".*uses the same service name.*")
	c.Assert(transfer(second, ownerB), ErrorMatches, ".*uses the same service name.*")
}
