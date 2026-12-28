package datastoreguard

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// DATA-132: a plugin creates its instances with the controller key, so they have no owner.
// The accounts of a database are those of its add-ons. An app of one of them that names
// the database by hand did not hold it back.
func TestAnAppOfAnAccountOfTheAddOnCounts(t *testing.T) {
	const db, first = "redis-harbor-48291", "redis-lagoon-04896"
	url := func(name string) string { return "redis://:pw@leader." + name + ".discoverd:6379" }
	row := map[string]string{"FLYNN_REDIS": db, "REDIS_URL": url(db)}
	served := map[string]string{"FLYNN_REDIS": db, "REDIS_URL": url(first)}
	for _, tc := range []struct {
		name     string
		instance map[string]string // more env of the instance
		owner    string            // of the instance
		app      AppRef
		add      map[string]string // the env of the add-on of shop
		who      string
	}{
		{name: "a second app of that person", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(db)}}, add: row, who: "blog"},
		{name: "it has another add-on", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(db)}, ResourceEnvs: []map[string]string{{"FLYNN_REDIS": "redis-cove-11111"}}}, add: row, who: "blog"},
		{name: "by the name that the instance serves", instance: map[string]string{"FLYNN_REDIS_SERVICE_ALIAS": first}, app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(first)}}, add: served, who: "blog"},
		{name: "the add-on has only that name", instance: map[string]string{"FLYNN_REDIS_SERVICE_ALIAS": first}, app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(first)}}, add: map[string]string{"REDIS_URL": url(first)}, who: "blog"},
		{name: "an app of another person", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:b", Env: map[string]string{"MY_URL": url(db)}}, add: row},
		{name: "the add-on is of another database", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(db)}}, add: map[string]string{"FLYNN_REDIS": "redis-cove-11111"}},
		// Then the owner says it, and an add-on for somebody else gives them no say.
		{name: "the instance has an owner", owner: "user:c", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": url(db)}}, add: row},
		{name: "it does not name the database", app: AppRef{ID: "b", Name: "blog", OwnerAccount: "user:a", Env: map[string]string{"MY_URL": "x"}}, add: row},
	} {
		for _, source := range []string{"database", "controller"} {
			t.Run(tc.name+", "+source, func(t *testing.T) {
				instance := AppRef{ID: "ds", Name: db, OwnerAccount: tc.owner, Meta: map[string]string{"flynn-system-app": "true"}, Env: map[string]string{"FLYNN_REDIS": db, "FLYNN_REDIS_ROLE": "primary"}}
				for k, v := range tc.instance {
					instance.Env[k] = v
				}
				// shop has the add-on and names the database no more: only its account counts.
				shop := AppRef{ID: "s", Name: "shop", OwnerAccount: "user:a", ResourceEnvs: []map[string]string{tc.add}}
				refs := []AppRef{tc.app, shop, instance}
				var src Source = &memRefs{refs: refs}
				if source == "controller" {
					src = NewControllerSource(controllerOf(refs))
				}
				if who, err := ReferencingApp(src, db); err != nil || who != tc.who {
					t.Fatalf("who=%q err=%v, want %q", who, err, tc.who)
				}
			})
		}
	}
}

// An add-on without an app has its own account.
func TestTheAccountOfAnAddOnWithoutAnApp(t *testing.T) {
	c := harborCluster()
	c.resources = []*ct.Resource{{ID: "res-a", Env: map[string]string{"FLYNN_REDIS": harbor}, OwnerAccount: "user:b"}}
	if who, err := ReferencingApp(NewControllerSource(c), harbor); err != nil || who != "b-web" {
		t.Fatalf("who=%q err=%v, want the app of the add-on's account", who, err)
	}
}
