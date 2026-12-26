package data

import (
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/random"
)

// An app and its resources change their account together, or not at all.
func TestTransferAppIsOneTransaction(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_app")
	app, provider, resource := random.UUID(), random.UUID(), random.UUID()
	for _, q := range [][]interface{}{
		{`INSERT INTO apps (app_id, name, owner_account) VALUES ($1::uuid, 'moves', 'user:old')`, app},
		{`INSERT INTO providers (provider_id, name, url) VALUES ($1::uuid, 'transfer', 'http://transfer.example')`, provider},
		{`INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account) VALUES ($1::uuid, $2::uuid, 'ext', '{}', 'user:old')`, resource, provider},
		{`INSERT INTO app_resources (app_id, resource_id) VALUES ($1::uuid, $2::uuid)`, app, resource},
		{`ALTER TABLE resources ADD CONSTRAINT stays CHECK (owner_account = 'user:old')`},
	} {
		if err := db.Exec(q[0].(string), q[1:]...); err != nil {
			t.Fatal(q[0], err)
		}
	}
	owners := func() string {
		var a, r string
		if err := db.QueryRow(`SELECT a.owner_account, r.owner_account FROM apps a, resources r WHERE a.app_id = $1::uuid AND r.resource_id = $2::uuid`, app, resource).Scan(&a, &r); err != nil {
			t.Fatal(err)
		}
		return a + " " + r
	}
	tenancy := NewTenancyRepo(db)
	if err := tenancy.TransferApp(app, "org:new"); err == nil || !strings.Contains(err.Error(), "stays") {
		t.Fatalf("got %v", err)
	}
	if got := owners(); got != "user:old user:old" {
		t.Errorf("after a failed transfer: %s", got)
	}
	if err := db.Exec(`ALTER TABLE resources DROP CONSTRAINT stays`); err != nil {
		t.Fatal(err)
	}
	if err := tenancy.TransferApp(app, "org:new"); err != nil {
		t.Fatal(err)
	}
	if got := owners(); got != "org:new org:new" {
		t.Errorf("after a transfer: %s", got)
	}
}
