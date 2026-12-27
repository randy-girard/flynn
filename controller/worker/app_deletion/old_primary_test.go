package app_deletion

import (
	"errors"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit"
)

// databasePlugin answers a DELETE of a resource as the plugins for Postgres, MySQL and
// Redis do.
type databasePlugin struct {
	*fakeClient
	fx  *fixture
	env map[string]string
	at  pluginkit.Places
	// before2026_12_27 is a controller that does not mark an app.
	before2026_12_27 bool
}

func (p *databasePlugin) GetApp(id string) (*ct.App, error) {
	if id != p.fx.app.ID {
		return p.fakeClient.GetApp(id)
	}
	app := p.fx.live()
	if app == nil {
		return nil, controller.ErrNotFound
	}
	if p.before2026_12_27 {
		delete(app.Meta, ct.AppMetaDeleting)
	}
	return app, nil
}

func (p *databasePlugin) GetAppRelease(string) (*ct.Release, error) {
	return &ct.Release{Env: p.env}, nil
}

func (p *databasePlugin) DeleteResource(provider, id string) (*ct.Resource, error) {
	if err := (pluginkit.AddOns{AppKey: "FLYNN_MYSQL"}).Destroy(p.resources, id).InUse(p, p.at); err != nil {
		return nil, err
	}
	return p.fakeClient.DeleteResource(provider, id)
}

// A plugin keeps the add-on of an old primary while an app has its URL. That must not
// stop the deletion of this app, which has the URL until its end (NEW-222).
func TestAnOldPrimaryDoesNotStopTheDeletion(t *testing.T) {
	for _, older := range []bool{false, true} {
		fx := newFixture(t)
		const url = "mysql://a:p@leader.mysql-old-11111.discoverd:3306/db"
		own := []string{fx.app.ID}
		fx.client.resources = []*ct.Resource{
			{ID: "res-old", ProviderID: "p1", Apps: own, Env: map[string]string{"FLYNN_MYSQL": "mysql-old-11111", "FLYNN_MYSQL_LEADER": "mysql-new-22222", "DATABASE_URL": url}},
			{ID: "res-new", ProviderID: "p1", Apps: own, Env: map[string]string{"FLYNN_MYSQL": "mysql-new-22222", "DATABASE_URL": "mysql://b:p@leader.mysql-new-22222.discoverd:3306/db"}},
			{ID: "res-cache", ProviderID: "p2", Apps: own, Env: map[string]string{"FLYNN_REDIS": "redis-pond-33333"}},
		}
		plugin := &databasePlugin{
			fakeClient: fx.client, fx: fx, before2026_12_27: older,
			env: map[string]string{"DATABASE_URL": url},
			at: pluginkit.Places{
				{App: "mysql-old-11111", Leader: "mysql-new-22222", Replica: true, Retired: true},
				{App: "mysql-new-22222", Serves: "mysql-old-11111"},
			},
		}
		if _, err := plugin.DeleteResource("p1", "res-old"); err == nil {
			t.Fatal("setup: the plugin does not keep the add-on")
		}
		fx.ctx.client = plugin
		err := fx.run()
		if older {
			var used *pluginkit.InUseError
			if !errors.As(err, &used) || len(fx.client.destructive()) != 0 {
				t.Fatalf("the first attempt: %v, deleted %v", err, fx.client.destructive())
			}
			err = fx.run() // que tries again after 4 seconds.
		}
		if err != nil || fx.live() != nil || len(fx.client.resources) != 0 {
			t.Errorf("older controller %v: %v, left %d resources", older, err, len(fx.client.resources))
		}
	}
}

// The mark is there before the first resource goes, and it stays while attempts fail.
func TestADeletionMarksTheAppFirst(t *testing.T) {
	fx := newFixture(t)
	fx.client.fail["list_resources"] = true
	if err := fx.run(); err == nil {
		t.Fatal("setup: the attempt did not fail")
	}
	if fx.live().Meta[ct.AppMetaDeleting] == "" {
		t.Fatalf("no mark: %v", fx.live().Meta)
	}
	// It stays the time of the first attempt.
	const since = "2026-01-02T03:04:05Z"
	if err := fx.db.Exec("app_update_meta", fx.app.ID, map[string]string{ct.AppMetaDeleting: since, "note": "mine"}); err != nil {
		t.Fatal(err)
	}
	if meta := fx.live().Meta; fx.run() == nil || fx.live().Meta[ct.AppMetaDeleting] != since || fx.live().Meta["note"] != "mine" {
		t.Errorf("the mark was %v: %v", meta, fx.live().Meta)
	}
	delete(fx.client.fail, "list_resources")
	if err := fx.run(); err != nil {
		t.Fatal(err)
	}
	fx.assertCompleted()
}
