package data

import (
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/instanceport"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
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

// waitForALock returns when a request waits for a lock, or fails when done has a result first.
func waitForALock(t *testing.T, db *postgres.DB, done <-chan error) {
	t.Helper()
	for start, waiting := time.Now(), 0; waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.QueryRow(pgtestutils.LockWaiters).Scan(&waiting); err != nil {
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
}

// NEW-248: what holds for one app holds for each of several, whichever comes first.
func TestTransferAppsChecksEach(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_apps")
	routes := NewRouteRepo(db)
	apps, tenancy := NewAppRepo(db, "", routes), NewTenancyRepo(db)
	add := func(prefix, name, owner string) *ct.App {
		app := &ct.App{ID: prefix + random.UUID()[8:], Name: name, OwnerAccount: owner}
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
		return app
	}
	const low, high = "00000000", "ffffffff"
	for _, id := range [][2]string{{low, high}, {high, low}} {
		// The account of theirs-web may not get theirs.
		tag := "n248-" + random.String(6)
		plain, theirs := add(id[0], tag+"-plain", "org:a"), add(id[1], tag+"-theirs", "org:a")
		add("88888888", theirs.Name+"-web", "org:a")
		err := tenancy.TransferApps([]string{plain.ID, theirs.ID}, "org:b")
		if _, ok := err.(ct.ValidationError); !ok || !strings.Contains(err.Error(), theirs.Name+`"`) {
			t.Errorf("%v: got %v", id, err)
		}
		for _, app := range []*ct.App{plain, theirs} {
			if got, err := apps.Get(app.ID); err != nil || got.(*ct.App).OwnerAccount != "org:a" {
				t.Errorf("%v: %s was transferred", id, app.Name)
			}
		}
	}
	// A route of an app that stays leads to neither afterwards.
	one, two := add(low, "n248-"+random.String(6), "org:a"), add(high, "n248-"+random.String(6), "org:a")
	stays := add("88888888", "n248-"+random.String(6), "org:a")
	for _, app := range []*ct.App{one, two} {
		if err := routes.Add(domainRoute(stays, app.Name+"-web")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tenancy.TransferApps([]string{one.ID, two.ID}, "org:b"); err != nil {
		t.Fatal(err)
	}
	list, err := routes.List(ct.RouteParentRefPrefix + stays.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if !strings.HasPrefix(r.Service, "refused.") {
			t.Errorf("a route still leads to %s", r.Service)
		}
	}
	if len(list) != 2 {
		t.Errorf("%d routes", len(list))
	}
}

// Two transfers of the same apps take them in the same order, or each waits for the other.
func TestTransferAppsTakesTheAppsInOneOrder(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_order")
	apps := NewAppRepo(db, "", NewRouteRepo(db))
	low := &ct.App{ID: "00000000" + random.UUID()[8:], Name: "low", OwnerAccount: "org:a"}
	high := &ct.App{ID: "ffffffff" + random.UUID()[8:], Name: "high", OwnerAccount: "org:a"}
	for _, app := range []*ct.App{low, high} {
		if err := apps.Add(app); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec("SELECT 1 FROM apps WHERE app_id = $1 FOR UPDATE", low.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- NewTenancyRepo(db).TransferApps([]string{high.ID, low.ID}, "org:b") }()
	waitForALock(t, db, done)
	if err := tx.Exec("SELECT 1 FROM apps WHERE app_id = $1 FOR UPDATE NOWAIT", high.ID); err != nil {
		t.Errorf("it has the second app while it waits for the first: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A route that comes to one of the apps while the transfer waits for the lock of the names is
// refused too.
func TestTransferAppsFindsARouteToEach(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_late")
	routes := NewRouteRepo(db)
	apps := NewAppRepo(db, "", routes)
	for _, late := range []int{0, 1} {
		tag := "n248-" + random.String(6)
		two := []*ct.App{{ID: "00000000" + random.UUID()[8:], Name: tag + "a"}, {ID: "ffffffff" + random.UUID()[8:], Name: tag + "b"}}
		stays := &ct.App{Name: tag + "c", OwnerAccount: "org:c"}
		for _, app := range append(two, stays) {
			if err := apps.Add(app); err != nil {
				t.Fatal(err)
			}
		}
		gate, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Rollback()
		if err := gate.Exec("SELECT pg_advisory_xact_lock_shared($1)", serviceNamesLock); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- NewTenancyRepo(db).TransferApps([]string{two[0].ID, two[1].ID}, "org:b") }()
		waitForALock(t, db, done)
		route := domainRoute(stays, two[late].Name+"-web")
		if err := routes.Add(route); err != nil {
			t.Fatal(err)
		}
		if err := gate.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got, err := routes.Get("http", route.ID); err != nil || !strings.HasPrefix(got.Service, "refused.") {
			t.Errorf("app %d: a route still leads to %+v %v", late, got, err)
		}
	}
}

// attachedResource makes an app of org:a, and a resource for it when attach is set.
func attachedResource(t *testing.T, db *postgres.DB, attach bool) (*ct.App, *ct.Resource) {
	t.Helper()
	app := &ct.App{Name: "n248-" + random.String(6), OwnerAccount: "org:a"}
	if err := NewAppRepo(db, "", NewRouteRepo(db)).Add(app); err != nil {
		t.Fatal(err)
	}
	provider := &ct.Provider{Name: app.Name, URL: "http://" + app.Name + ".example"}
	if err := NewProviderRepo(db).Add(provider); err != nil {
		t.Fatal(err)
	}
	r := &ct.Resource{ProviderID: provider.ID, ExternalID: app.Name, Env: map[string]string{}, OwnerAccount: "org:a"}
	if attach {
		r.Apps = []string{app.ID}
	}
	if err := NewResourceRepo(db).Add(r); err != nil {
		t.Fatal(err)
	}
	return app, r
}

// A resource that goes away writes an event of its app at the end. This must not wait for a
// transfer of the app, which waits for the resource.
func TestTransferAndRemovalOfAResource(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_removal")
	app, r := attachedResource(t, db, true)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec("SELECT 1 FROM resources WHERE resource_id = $1 FOR UPDATE", r.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- NewTenancyRepo(db).TransferApp(app.ID, "org:b") }()
	waitForALock(t, db, done)
	if err := CreateEvent(tx.Exec, &ct.Event{AppID: app.ID, ObjectID: r.ID, ObjectType: ct.EventTypeResourceDeletion}, r); err != nil {
		t.Errorf("the removal: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Errorf("the transfer: %v", err)
	}
}

// A transfer waits for a resource that somebody attaches at the moment, and takes it along.
func TestTransferTakesAResourceThatIsBeingAttached(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_attach")
	resources, tenancy := NewResourceRepo(db), NewTenancyRepo(db)
	for what, attach := range map[string]func(app *ct.App, r *ct.Resource, tx *postgres.DBTx) error{
		"new resource": func(app *ct.App, r *ct.Resource, tx *postgres.DBTx) error {
			return resources.add(tx, &ct.Resource{ProviderID: r.ProviderID, ExternalID: "second", Env: map[string]string{}, OwnerAccount: "org:a", Apps: []string{app.ID}})
		},
		"attached resource": func(app *ct.App, r *ct.Resource, tx *postgres.DBTx) error {
			_, err := resources.addApp(tx, r.ID, app.ID)
			return err
		},
	} {
		app, r := attachedResource(t, db, false)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := attach(app, r, tx); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- tenancy.TransferApp(app.ID, "org:b") }()
		waitForALock(t, db, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		list, err := resources.AppList(app.ID)
		if err != nil || len(list) != 1 || list[0].OwnerAccount != "org:b" {
			t.Errorf("%s: %+v %v", what, list, err)
		}
	}
}

// appsAndResource makes the apps low and high of org:a, in the order of their ids, and a resource of low.
func appsAndResource(t *testing.T, db *postgres.DB) (low, high *ct.App, r *ct.Resource) {
	t.Helper()
	tag := "m3-" + random.String(6)
	low = &ct.App{ID: "00000000" + random.UUID()[8:], Name: tag + "-low", OwnerAccount: "org:a"}
	high = &ct.App{ID: "ffffffff" + random.UUID()[8:], Name: tag + "-high", OwnerAccount: "org:a"}
	for _, app := range []*ct.App{low, high} {
		if err := NewAppRepo(db, "", NewRouteRepo(db)).Add(app); err != nil {
			t.Fatal(err)
		}
	}
	provider := &ct.Provider{Name: tag, URL: "http://" + tag + ".example"}
	if err := NewProviderRepo(db).Add(provider); err != nil {
		t.Fatal(err)
	}
	r = &ct.Resource{ProviderID: provider.ID, ExternalID: tag, Env: map[string]string{}, OwnerAccount: "org:a", Apps: []string{low.ID}}
	if err := NewResourceRepo(db).Add(r); err != nil {
		t.Fatal(err)
	}
	return low, high, r
}

func ownerOf(t *testing.T, db *postgres.DB, table, id string) string {
	t.Helper()
	var owner string
	if err := db.QueryRow(`SELECT owner_account FROM `+table+`s WHERE `+table+`_id = $1::uuid`, id).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	return owner
}

// The resource of one app is attached to the other while both are transferred. The transfer had
// the resource and waited for the second app, and the other way round.
func TestTransferOfBothAppsAndAnAttach(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_d1")
	low, high, r := appsAndResource(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec("SELECT 1 FROM apps WHERE app_id = $1 FOR SHARE", high.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- NewTenancyRepo(db).TransferApps([]string{low.ID, high.ID}, "org:b") }()
	waitForALock(t, db, done)
	if _, err := NewResourceRepo(db).addApp(tx, r.ID, high.ID); err != nil {
		t.Errorf("the attach: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Errorf("the transfer: %v", err)
	}
	if got := ownerOf(t, db, "resource", r.ID); got != "org:b" {
		t.Errorf("the resource is of %s", got)
	}
}

// A resource for two apps takes them in the order in which a transfer of both does.
func TestResourceTakesItsAppsInOneOrder(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_d2")
	low, high, r := appsAndResource(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tx.Exec("SELECT 1 FROM apps WHERE app_id = $1 FOR NO KEY UPDATE", low.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- NewResourceRepo(db).Add(&ct.Resource{ProviderID: r.ProviderID, ExternalID: "both", Env: map[string]string{}, OwnerAccount: "org:a", Apps: []string{high.Name, low.ID}})
	}()
	waitForALock(t, db, done)
	if err := tx.Exec("SELECT 1 FROM apps WHERE app_id = $1 FOR NO KEY UPDATE NOWAIT", high.ID); err != nil {
		t.Errorf("it has the second app while it waits for the first: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// All new add-ons of the cluster wait for the lock of the ports. Nobody has it while they wait
// for an app or for a provider.
func TestInstancePortLockIsTheLastToWaitFor(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_d3")
	low, _, r := appsAndResource(t, db)
	for what, hold := range map[string][2]string{
		"app":      {"SELECT 1 FROM apps WHERE app_id = $1 FOR NO KEY UPDATE", low.ID},
		"provider": {"SELECT 1 FROM providers WHERE provider_id = $1 FOR UPDATE", r.ProviderID},
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.Exec(hold[0], hold[1]); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- NewResourceRepo(db).AddWithInstancePort(&ct.Resource{ProviderID: r.ProviderID, ExternalID: what, OwnerAccount: "org:a", Apps: []string{low.ID}},
				func(map[int]string) (map[string]string, error) { return map[string]string{}, nil })
		}()
		waitForALock(t, db, done)
		var free bool
		if err := tx.QueryRow("SELECT pg_try_advisory_xact_lock($1)", int64(instanceport.AllocLock)).Scan(&free); err != nil {
			t.Fatal(err)
		}
		if !free {
			t.Errorf("%s: it has the lock of the ports while it waits", what)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// Whoever waited for a transfer sees the new owner, and a resource never ends on an app of
// another account.
func TestAttachAndTransferLeaveOneOwner(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_owner")
	resources, tenancy := NewResourceRepo(db), NewTenancyRepo(db)
	for what, tc := range map[string]struct {
		first func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error
		then  func(low, high *ct.App, r *ct.Resource) error
		want  string
	}{
		"attach, after a transfer of the app": {
			func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error {
				return tx.Exec("UPDATE apps SET owner_account = 'org:b' WHERE app_id = $1", high.ID)
			},
			func(low, high *ct.App, r *ct.Resource) error { _, err := resources.AddApp(r.ID, high.ID); return err },
			"same owner_account",
		},
		"attach, after a transfer of the resource": {
			func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error {
				return tx.Exec(moveResources+`resource_id=$1`+moveResourcesTo, r.ID, "org:b")
			},
			func(low, high *ct.App, r *ct.Resource) error { _, err := resources.AddApp(r.ID, high.ID); return err },
			"same owner_account",
		},
		"new resource, after a transfer of its app": {
			func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error {
				return tx.Exec("UPDATE apps SET owner_account = 'org:b' WHERE app_id = $1", high.ID)
			},
			func(low, high *ct.App, r *ct.Resource) error {
				return resources.AddProvisioned(&ct.Resource{ProviderID: r.ProviderID, ExternalID: "late", Env: map[string]string{}, OwnerAccount: "org:a", Apps: []string{high.ID}})
			},
			"same owner_account",
		},
		"new resource with a port, after a transfer of its app": {
			func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error {
				return tx.Exec("UPDATE apps SET owner_account = 'org:b' WHERE app_id = $1", high.ID)
			},
			func(low, high *ct.App, r *ct.Resource) error {
				return resources.AddWithInstancePort(&ct.Resource{ProviderID: r.ProviderID, ExternalID: "late", OwnerAccount: "org:a", Apps: []string{high.ID}},
					func(map[int]string) (map[string]string, error) { return map[string]string{}, nil })
			},
			"same owner_account",
		},
		"transfer, after an attach": {
			func(tx *postgres.DBTx, low, high *ct.App, r *ct.Resource) error {
				_, err := resources.addApp(tx, r.ID, high.ID)
				return err
			},
			func(low, high *ct.App, r *ct.Resource) error { return tenancy.TransferApp(low.ID, "org:b") },
			"shared with another account",
		},
	} {
		low, high, r := appsAndResource(t, db)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tc.first(tx, low, high, r); err != nil {
			t.Fatal(what, err)
		}
		done := make(chan error, 1)
		go func() { done <- tc.then(low, high, r) }()
		waitForALock(t, db, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", what, err)
		}
		var mixed int
		if err := db.QueryRow(`SELECT count(*)::int FROM app_resources ar JOIN apps a USING (app_id) JOIN resources r USING (resource_id)
			WHERE ar.deleted_at IS NULL AND r.owner_account <> a.owner_account AND a.app_id IN ($1, $2)`, low.ID, high.ID).Scan(&mixed); err != nil {
			t.Fatal(err)
		}
		if mixed != 0 && what != "attach, after a transfer of the resource" { // low stays there
			t.Errorf("%s: %d resources with an app of another account", what, mixed)
		}
	}
}

// An attach takes the app before the resource, and a transfer takes its resources in the order of
// their ids. Otherwise each can have what the other one waits for.
func TestAppsBeforeResourcesInOneOrder(t *testing.T) {
	db := smallPoolDB(t, "controllertest_transfer_order2")
	_, high, r := appsAndResource(t, db)
	resources := NewResourceRepo(db)
	var ids []string
	for _, prefix := range []string{"ffffffff", "88888888", "00000000"} {
		r := &ct.Resource{ID: prefix + random.UUID()[8:], ProviderID: r.ProviderID, ExternalID: prefix, Env: map[string]string{}, OwnerAccount: "org:a", Apps: []string{high.ID}}
		if err := resources.Add(r); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	for what, tc := range map[string]struct {
		hold, holdID string
		do           func() error
		free         []string
	}{
		"attach":   {"SELECT 1 FROM apps WHERE app_id = $1 FOR NO KEY UPDATE", high.ID, func() error { _, err := resources.AddApp(r.ID, high.ID); return err }, []string{r.ID}},
		"transfer": {"SELECT 1 FROM resources WHERE resource_id = $1 FOR UPDATE", ids[2], func() error { return NewTenancyRepo(db).TransferApp(high.ID, "org:a") }, ids[:2]},
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := tx.Exec(tc.hold, tc.holdID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- tc.do() }()
		waitForALock(t, db, done)
		for _, id := range tc.free {
			if err := tx.Exec("SELECT 1 FROM resources WHERE resource_id = $1 FOR UPDATE NOWAIT", id); err != nil {
				t.Errorf("%s: it has the resource %s while it waits: %v", what, id[:8], err)
				break
			}
		}
		tx.Rollback()
		if err := <-done; err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// Attaching again changes nothing, but a resource without an account gets that of the app.
func TestAttachAgainSetsTheOwner(t *testing.T) {
	db := smallPoolDB(t, "controllertest_attach_again")
	low, _, r := appsAndResource(t, db)
	if err := db.Exec("UPDATE resources SET owner_account = NULL, owner_app = NULL WHERE resource_id = $1", r.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, err := NewResourceRepo(db).AddApp(r.ID, low.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := NewResourceRepo(db).Get(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []*ct.Resource{got, stored} {
			if r.OwnerAccount != "org:a" || r.OwnerApp != low.ID || len(r.Apps) != 1 || r.Apps[0] != low.ID {
				t.Errorf("attach %d: got %+v", i+1, r)
			}
		}
	}
}
