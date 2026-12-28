package datastoreguard

import "testing"

// The app of a tenant can have the name of a plain value in the add-on of somebody else
// (FLYNN_REDIS_ROLE=primary). It holds no data of theirs, so it can be deleted, and the
// error does not name their app.
func TestAnAppNamedLikeAValueOfAnAddOn(t *testing.T) {
	env := map[string]string{"FLYNN_REDIS": "redis-lagoon-04896", "FLYNN_REDIS_ROLE": "primary"}
	shop := AppRef{ID: "shop", Name: "shop-of-a", OwnerAccount: "user:a", Env: env, ResourceEnvs: []map[string]string{env}}
	for _, c := range []struct {
		name string
		app  AppRef
		want string
	}{
		{"an app of another account", AppRef{OwnerAccount: "user:b"}, ""},
		{"an app that says it is an instance", AppRef{OwnerAccount: "user:b", Meta: map[string]string{"flynn-system-app": "yes"}}, ""},
		{"an app of the same account", AppRef{OwnerAccount: "user:a"}, "shop-of-a"},
		{"an instance", AppRef{Meta: map[string]string{"flynn-system-app": "true"}}, "shop-of-a"},
		{"an instance that has an owner", AppRef{OwnerAccount: "user:b", Meta: map[string]string{"flynn-system-app": "true"}}, "shop-of-a"},
		{"an old instance without the mark", AppRef{}, "shop-of-a"},
	} {
		c.app.ID, c.app.Name = "mine", "primary"
		who, err := ReferencingApp(&memRefs{refs: []AppRef{c.app, shop}}, "primary")
		if who != c.want || err != nil {
			t.Errorf("%s: %q, %v, want %q", c.name, who, err, c.want)
		}
	}
}
