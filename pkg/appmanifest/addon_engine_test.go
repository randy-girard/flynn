package appmanifest

import (
	"maps"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

type rabbitBackend struct{ *fakeBackend }

func (b rabbitBackend) Provision(req *ct.ResourceReq) (*ct.Resource, error) {
	b.provisions++
	return &ct.Resource{ID: "rabbit", ProviderID: req.ProviderID, Env: map[string]string{
		"FLYNN_RABBITMQ": "rabbitmq-harbor-48291", "FLYNN_RABBITMQ_BLUE_URL": "amqp://q", "RABBITMQ_URL": "amqp://q",
	}}, nil
}

// NEW-148: an add-on of flynn-app.json whose engine only the manifest of its
// plugin describes. The app got no variable, and DATABASE_URL said whether a
// blueprint had made it already.
func TestAddonOfAManifestEngine(t *testing.T) {
	cat := testCatalog()
	cat.Addons = append(cat.Addons, plugin.AddonSpec{
		Type: "rabbitmq", Backend: plugin.BackendResource, Provider: "rabbitmq", Verbs: []string{plugin.VerbCreate},
		Env: &plugin.AddonEnv{Prefix: "FLYNN_RABBITMQ_", Conventional: "RABBITMQ_URL"},
	})
	m := &Manifest{Addons: []Addon{{Type: "rabbitmq"}}}
	fake := rabbitBackend{newFakeBackend()}
	fake.head = &ct.Release{ID: "rel", Env: map[string]string{"DATABASE_URL": "postgres://db"}}
	fake.resources = []*ct.Resource{{ID: "old", ProviderID: "rabbitmq"}}
	a := &Applier{b: fake, Catalog: cat, Log: ioDiscard(), blueprint: true}
	if err := a.provisionAddons(fake.apps["app"], m); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DATABASE_URL": "postgres://db", "RABBITMQ_URL": "amqp://q", "FLYNN_RABBITMQ_BLUE_URL": "amqp://q"}
	if !maps.Equal(fake.head.Env, want) || fake.provisions != 1 {
		t.Fatalf("provisions %d env %v, want %v", fake.provisions, fake.head.Env, want)
	}
	// RABBITMQ_URL is there now, so the blueprint's own is kept.
	delete(fake.apps["app"].Meta, MetaAddons)
	if err := a.provisionAddons(fake.apps["app"], m); err != nil {
		t.Fatal(err)
	}
	if fake.provisions != 1 {
		t.Fatalf("provisions %d", fake.provisions)
	}
}
