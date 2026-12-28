package datastoreguard

import (
	"maps"
	"testing"
)

// The apps keep the name of the first primary, and the promoted one serves it. An app
// that has only that name uses the promoted primary, the only one with its data. Before,
// the first primary held the promoted one back; a destroyed one does not any more.
func TestAPrimaryIsUsedByTheNameThatItServes(t *testing.T) {
	const oldName, newName = "redis-lagoon-04896", "redis-estuary-39405"
	url := map[string]string{"CACHE_URL": "redis://:pw@leader." + oldName + ".discoverd:6379"}
	row := map[string]string{"FLYNN_REDIS": newName, "REDIS_URL": url["CACHE_URL"]}
	for _, tc := range []struct {
		name   string
		app    AppRef
		change func(promoted *AppRef)
		who    string
	}{
		{"an app of the operator", AppRef{ID: "blog-id", Name: "blog", Env: url}, nil, "blog"},
		{"an app without a name", AppRef{ID: "blog-id", Env: url}, nil, "blog-id"},
		{"an instance from before the roles", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { delete(p.Env, "FLYNN_REDIS_ROLE") }, "blog"},
		{"a tenant's app with the add-on", AppRef{ID: "shop", Name: "shop", OwnerAccount: "user:a", Env: url, ResourceEnvs: []map[string]string{row}}, nil, "shop"},
		{"a tenant's app with an add-on that has only that name", AppRef{ID: "shop", Name: "shop", OwnerAccount: "user:a", Env: url, ResourceEnvs: []map[string]string{url}}, nil, "shop"},
		// Release env is tenant input: nobody can hold back the database of another account.
		{"a tenant's app without the add-on", AppRef{ID: "evil", Name: "evil", OwnerAccount: "user:b", Env: url}, nil, ""},
		{"it is retired, and another one has the data", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { p.Env["FLYNN_REDIS_ROLE"] = "deposed" }, ""},
		{"it is a follower", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { p.Env["FLYNN_REDIS_ROLE"] = "follower" }, ""},
		{"it serves another name", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { p.Env["FLYNN_REDIS_SERVICE_ALIAS"] = "redis-lagoon-0" }, ""},
		// An upgrade put it aside, with the env that it had: the new one has its data.
		{"it was put aside", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { p.Meta["flynn-retired-at"] = "2026-12-28T12:34:34Z" }, ""},
		// Then its env is tenant input, and the answer would tell who uses that database.
		{"it is no instance", AppRef{ID: "blog-id", Name: "blog", Env: url}, func(p *AppRef) { p.Meta = nil }, ""},
		// Not a user of it: the first primary names itself. What it follows is in *_LEADER.
		{"the first primary, replaced twice", AppRef{ID: "old", Name: oldName, Env: map[string]string{"FLYNN_REDIS": oldName, "FLYNN_REDIS_ROLE": "deposed", "FLYNN_REDIS_LEADER": "redis-middle-1"}}, nil, ""},
	} {
		for _, source := range []string{"database", "controller"} {
			t.Run(tc.name+", "+source, func(t *testing.T) {
				promoted := failedOverRedisPair().refs[1]
				if tc.change != nil {
					tc.change(&promoted)
				}
				refs := []AppRef{tc.app, promoted}
				var src Source = &memRefs{refs: refs}
				if source == "controller" {
					src = NewControllerSource(controllerOf(refs))
				}
				if who, err := ReferencingApp(src, newName); err != nil || who != tc.who {
					t.Fatalf("who=%q err=%v, want %q", who, err, tc.who)
				}
			})
		}
	}
}

// The order in which a plugin deletes a database that failed over twice: what was
// replaced goes, and the primary stays for the app that nobody asked.
func TestTheLastPrimaryStaysForAnAppOnTheFirstName(t *testing.T) {
	const first, second, last = "redis-lagoon-04896", "redis-middle-1", "redis-estuary-39405"
	mark := map[string]string{"flynn-system-app": "true", "flynn-redis-deleting": "2026-12-28T12:34:34Z"}
	node := func(name, role string, more map[string]string) AppRef {
		env := map[string]string{"FLYNN_REDIS": name, "FLYNN_REDIS_ROLE": role}
		maps.Copy(env, more)
		return AppRef{ID: name, Name: name, Env: env, Meta: mark}
	}
	refs := []AppRef{
		node(first, "deposed", map[string]string{"FLYNN_REDIS_LEADER": second}),
		node(second, "deposed", map[string]string{"FLYNN_REDIS_LEADER": last, "FLYNN_REDIS_SERVICE_ALIAS": first}),
		node(last, "primary", map[string]string{"FLYNN_REDIS_SERVICE_ALIAS": first}),
		{ID: "blog", Name: "blog", Env: map[string]string{"CACHE_URL": "redis://:pw@leader." + first + ".discoverd:6379"}},
	}
	for _, step := range []struct {
		name string
		stay bool
	}{{first, false}, {second, false}, {last, true}} {
		err := RefuseIfReferenced(&memRefs{refs: refs}, step.name)
		if (err != nil) != step.stay {
			t.Fatalf("%s: %v, want it to stay: %v", step.name, err, step.stay)
		}
		refs = refs[1:]
	}
}
