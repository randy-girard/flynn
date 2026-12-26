package data

import (
	"fmt"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/random"
)

// NEW-153: `limit:set`, `limit:runtime` and the dashboard change only the
// limits of the process. A datastore takes its settings from the FLYNN_DB_* of
// its release, so it went on with those of the old limit.
func TestReleaseOfADatastoreHasTheSettingsOfItsMemoryLimit(t *testing.T) {
	const mib = int64(1) << 20
	db := smallPoolDB(t, "controllertest_release_engine_env")
	releases := NewReleaseRepo(db, NewArtifactRepo(db), nil)
	app := func(name, meta string) string {
		t.Helper()
		id := random.UUID()
		if err := db.Exec(`INSERT INTO apps (app_id, name, meta) VALUES ($1, $2, $3::jsonb)`, id, name, meta); err != nil {
			t.Fatal(err)
		}
		return id
	}
	memory := func(n int64) resource.Resources {
		return resource.Resources{resource.TypeMemory: resource.Spec{Limit: &n}}
	}
	env := func() map[string]string {
		e := dbruntime.EngineMemoryEnv(dbruntime.EngineRedis, 256*mib)
		e["FLYNN_REDIS"] = "redis-harbor-48291"
		return e
	}
	instance := app("redis-harbor-48291", `{"flynn-system-app":"true","flynn-datastore":"true"}`)
	tenant := app("shop", `{}`)
	for _, tc := range []struct {
		name  string
		app   string
		proc  ct.ProcessType
		limit int64
		max   int64
	}{
		{"limit:set", instance, ct.ProcessType{Resources: memory(1024 * mib)}, 1024 * mib, 768 * mib},
		{"limit:runtime", instance, ct.ProcessType{Resources: memory(256 * mib), RuntimeProfile: "large"}, 2048 * mib, 1536 * mib},
		{"a lower limit", instance, ct.ProcessType{Resources: memory(128 * mib)}, 128 * mib, 96 * mib},
		{"the env of an app that is no datastore", tenant, ct.ProcessType{Resources: memory(1024 * mib)}, 256 * mib, 192 * mib},
	} {
		r := &ct.Release{AppID: tc.app, Env: env(), Processes: map[string]ct.ProcessType{"redis": tc.proc}}
		if err := releases.Add(r); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := releases.Get(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		e := got.(*ct.Release).Env
		if e[dbruntime.EnvMemoryLimit] != fmt.Sprint(tc.limit) || e[dbruntime.EnvRedisMaxMemory] != fmt.Sprint(tc.max) {
			t.Errorf("%s: limit %s maxmemory %s, want %d and %d", tc.name, e[dbruntime.EnvMemoryLimit], e[dbruntime.EnvRedisMaxMemory], tc.limit, tc.max)
		}
		if e["FLYNN_REDIS"] != "redis-harbor-48291" || len(e) != 3 {
			t.Errorf("%s: env %v", tc.name, e)
		}
	}

	// An app that does not exist: the error is that of any other release.
	add := func(e map[string]string) string {
		r := &ct.Release{AppID: random.UUID(), Env: e, Processes: map[string]ct.ProcessType{"redis": {Resources: memory(1024 * mib)}}}
		if err := releases.Add(r); err != nil {
			return err.Error()
		}
		return ""
	}
	if got, want := add(env()), add(map[string]string{"FOO": "bar"}); got != want || want == "" {
		t.Errorf("no app: %q, want %q", got, want)
	}
}
