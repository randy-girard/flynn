package resname

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func rabbitEngine() Engine {
	return Engine{
		Prefix:   "FLYNN_RABBITMQ_",
		Instance: []string{"FLYNN_RABBITMQ"},
		URL:      "RABBITMQ_URL",
		Client:   []string{"FLYNN_RABBITMQ_TRUSTED_CERT", "FLYNN_RABBITMQ_ROLE", "FLYNN_RABBITMQ_LEADER"},
	}
}

const rabbitURL = "amqps://u:p@leader.rabbitmq-harbor-48291.discoverd:5671"

// rabbitResponse is what the plugin answers to a provision.
func rabbitResponse() map[string]string {
	return map[string]string{
		"FLYNN_RABBITMQ":              "rabbitmq-harbor-48291",
		"FLYNN_RABBITMQ_TRUSTED_CERT": "PEM\n",
		"RABBITMQ_URL":                rabbitURL,
		"RABBITMQ_MANAGEMENT_URL":     "https://u:p@leader.rabbitmq-harbor-48291.discoverd:15671",
		"RABBITMQ_USER":               "u",
	}
}

func byPrefix(a, b Engine) int { return strings.Compare(a.Prefix, b.Prefix) }

func unset(release map[string]string, change map[string]*string) map[string]string {
	out := maps.Clone(release)
	for k, v := range change {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = *v
		}
	}
	return out
}

func equalEnv(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s:\n%v\nwant\n%v", what, got, want)
	}
}

// NEW-148: the record lost the URL and the app got nothing.
func TestEnginesProvision(t *testing.T) {
	es := NewEngines(rabbitEngine())
	rec := es.ResourceEnv(nil, rabbitResponse(), "blue")
	equalEnv(t, "record", rec, map[string]string{
		"FLYNN_RABBITMQ":              "rabbitmq-harbor-48291",
		"FLYNN_RABBITMQ_BLUE_URL":     rabbitURL,
		"FLYNN_RABBITMQ_TRUSTED_CERT": "PEM\n",
		"RABBITMQ_URL":                rabbitURL,
		"RABBITMQ_USER":               "u",
	})
	equalEnv(t, "first app", es.MergeAttachment(nil, rec, "", true), map[string]string{
		"FLYNN_RABBITMQ_BLUE_URL":     rabbitURL,
		"FLYNN_RABBITMQ_TRUSTED_CERT": "PEM",
		"RABBITMQ_URL":                rabbitURL,
	})

	// The app has a RABBITMQ_URL of its own.
	own := map[string]string{"RABBITMQ_URL": "amqp://elsewhere.example.com"}
	rec = es.ResourceEnv(own, rabbitResponse(), "queue")
	if rec["RABBITMQ_URL"] != "" || rec["QUEUE_URL"] != rabbitURL {
		t.Errorf("record of --as queue: %v", rec)
	}
	equalEnv(t, "own URL", es.MergeAttachment(own, rec, "queue", true), map[string]string{
		"QUEUE_URL": rabbitURL, "FLYNN_RABBITMQ_TRUSTED_CERT": "PEM",
	})
	// Attached to another app: no conventional URL, and always the same URL.
	for range 50 {
		got := es.MergeAttachment(nil, rec, "red", false)
		equalEnv(t, "attach", got, map[string]string{"FLYNN_RABBITMQ_RED_URL": rabbitURL, "FLYNN_RABBITMQ_TRUSTED_CERT": "PEM"})
	}
	if got := es.MergeAttachment(map[string]string{"FLYNN_RABBITMQ_RED_URL": rabbitURL}, rec, "", false); len(got) != 0 {
		t.Errorf("attached already: %v", got)
	}
}

// The record of a follower has several URLs. The add-on's own is under the
// color or the --as name; one under a Client name is of another instance.
func TestEnginesPickTheirOwnURL(t *testing.T) {
	e := rabbitEngine()
	e.Client = append(e.Client, "FLYNN_RABBITMQ_PRIMARY_URL")
	es := NewEngines(e)
	const primary = "amqps://leader"
	for name, rec := range map[string]map[string]string{
		"color": {"FLYNN_RABBITMQ_RED_URL": rabbitURL, "A_URL": "https://admin"},
		"--as":  {"QUEUE_URL": rabbitURL},
	} {
		rec["FLYNN_RABBITMQ"] = "rabbitmq-harbor-48291"
		rec["FLYNN_RABBITMQ_PRIMARY_URL"] = primary
		equalEnv(t, name, es.MergeAttachment(nil, rec, "blue", false), map[string]string{
			"FLYNN_RABBITMQ_BLUE_URL": rabbitURL, "FLYNN_RABBITMQ_PRIMARY_URL": primary,
		})
	}
	only := map[string]string{"FLYNN_RABBITMQ": "rabbitmq-harbor-48291", "FLYNN_RABBITMQ_PRIMARY_URL": primary}
	if got := es.MergeAttachment(nil, only, "", false); len(got) != 0 {
		t.Errorf("no URL of its own: %v", got)
	}
}

// Without the manifest nothing changes: an old controller, a plugin without
// addon.env. A built-in engine is not a matter of the manifest at all.
func TestEnginesFallBack(t *testing.T) {
	var none Engines
	if got := none.MergeAttachment(nil, rabbitResponse(), "", true); len(got) != 0 {
		t.Errorf("app %v", got)
	}
	if name, _ := none.Identity(rabbitResponse()); name != "" {
		t.Errorf("name %q", name)
	}
	// This record is from a controller that did not know the engine.
	old := none.ResourceEnv(nil, rabbitResponse(), "")
	if old["RABBITMQ_URL"] != "" {
		t.Fatalf("record %v", old)
	}
	es := NewEngines(rabbitEngine())
	if got := es.MergeAttachment(nil, old, "", false); len(got) != 0 {
		t.Errorf("a record without a URL gave the app %v", got)
	}

	redis := map[string]string{"FLYNN_REDIS": "redis-kelp-20218", "REDIS_URL": "redis://x", "FLYNN_REDIS_ROLE": "primary", "FLYNN_RABBITMQ": "rabbitmq-harbor-48291"}
	equalEnv(t, "redis", es.MergeAttachment(nil, redis, "red", true), MergeAttachment(nil, redis, "red", true))
	if name, url := es.Identity(redis); name != "redis-kelp-20218" || url != "REDIS_URL" {
		t.Errorf("identity %s %s", name, url)
	}
}

func TestEnginesDetach(t *testing.T) {
	es := NewEngines(rabbitEngine())
	harbor := es.ResourceEnv(nil, rabbitResponse(), "blue")
	harbor["FLYNN_RABBITMQ_ROLE"] = "primary"
	kelp := map[string]string{
		"FLYNN_RABBITMQ":              "rabbitmq-kelp-20218",
		"FLYNN_RABBITMQ_RED_URL":      "amqps://v:q@leader.rabbitmq-kelp-20218.discoverd:5671",
		"FLYNN_RABBITMQ_TRUSTED_CERT": "PEM\n",
		"FLYNN_RABBITMQ_ROLE":         "follower",
		"FLYNN_RABBITMQ_LEADER":       "rabbitmq-harbor-48291",
	}
	mine := map[string]string{
		"KEEP":                "yes",
		"FLYNN_RABBITMQ_NOTE": "mine",
		"RABBITMQ_VHOST":      "mine",
		"FLYNN_REDIS_ROLE":    "primary",
	}
	release := maps.Clone(mine)
	maps.Copy(release, es.MergeAttachment(release, harbor, "", true))
	alone := maps.Clone(release)
	maps.Copy(release, es.MergeAttachment(release, kelp, "", false))

	after := unset(release, es.UnsetAttachmentDetaching(release, kelp, []map[string]string{harbor}))
	equalEnv(t, "the primary stays", after, alone)
	equalEnv(t, "the last goes", unset(after, es.UnsetAttachmentDetaching(after, harbor, nil)), mine)
	// The follower's LEADER is the instance that goes.
	left := unset(release, es.UnsetAttachmentKeeping(release, harbor, []map[string]string{kelp}))
	if left["FLYNN_RABBITMQ_ROLE"] != "follower" || left["FLYNN_RABBITMQ_TRUSTED_CERT"] != "PEM" || left["RABBITMQ_URL"] != "" || left["FLYNN_RABBITMQ_RED_URL"] == "" {
		t.Errorf("the follower stays: %v", left)
	}

	// A promote changed ROLE, and the login in RABBITMQ_URL is an older one.
	stale := maps.Clone(alone)
	stale["FLYNN_RABBITMQ_ROLE"] = "follower"
	stale["RABBITMQ_URL"] = "amqps://old:old@leader.rabbitmq-harbor-48291.discoverd:5671"
	equalEnv(t, "stale values", unset(stale, es.UnsetAttachmentKeeping(stale, harbor, nil)), mine)

	// A name that this add-on does not provide is the tenant's.
	stale = maps.Clone(alone)
	stale["FLYNN_RABBITMQ_LEADER"] = "mine"
	if got := unset(stale, es.UnsetAttachmentKeeping(stale, harbor, nil)); got["FLYNN_RABBITMQ_LEADER"] != "mine" {
		t.Errorf("tenant's value: %v", got)
	}
	// Unless it names the instance that is gone.
	stale["FLYNN_RABBITMQ_LEADER"] = "rabbitmq-harbor-48291"
	if got := unset(stale, es.UnsetAttachmentKeeping(stale, harbor, nil)); got["FLYNN_RABBITMQ_LEADER"] != "" {
		t.Errorf("names a deleted instance: %v", got)
	}
}

func TestEnginesLockedKeys(t *testing.T) {
	es := NewEngines(rabbitEngine())
	rec := es.ResourceEnv(nil, rabbitResponse(), "blue")
	release := map[string]string{"FLYNN_RABBITMQ_NOTE": "mine", "FLYNN_RABBITMQ_ROLE": "mine", "PORT": "80"}
	want := es.MergeAttachment(nil, rec, "", true)
	maps.Copy(release, want)
	equalEnv(t, "locked", es.LockedKeys(release, nil, rec), want)
	if got := es.LockedKeys(release); len(got) != 0 {
		t.Errorf("no add-on: %v", got)
	}
}

// A manifest is the input of a plugin author.
func TestEngineCheck(t *testing.T) {
	ok := map[string]func(*Engine){
		"as it is":          func(*Engine) {},
		"no URL":            func(e *Engine) { e.URL = "" },
		"DATABASE_URL":      func(e *Engine) { e.URL = "DATABASE_URL" },
		"a longer URL name": func(e *Engine) { e.URL = "RABBITMQ_AMQP_URL" },
		"a second instance": func(e *Engine) { e.Instance, e.URL = append(e.Instance, "FLYNN_AMQP"), "AMQP_URL" },
		"a client URL":      func(e *Engine) { e.Client = []string{"FLYNN_RABBITMQ_PRIMARY_URL"} },
		"a longer word": func(e *Engine) {
			*e = Engine{Prefix: "FLYNN_APPSEARCH_", Instance: []string{"FLYNN_APPSEARCH"}, URL: "APPSEARCH_URL"}
		},
		"two instance names": func(e *Engine) { e.Instance = append(e.Instance, "FLYNN_RABBIT") },
	}
	for name, change := range ok {
		e := rabbitEngine()
		change(&e)
		if err := e.Check(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(NewEngines(e)) != 1 {
			t.Errorf("%s is not used", name)
		}
	}
	bad := map[string]func(*Engine){
		"no prefix":              func(e *Engine) { e.Prefix = "" },
		"all of Flynn":           func(e *Engine) { e.Prefix = "FLYNN_" },
		"tenant names":           func(e *Engine) { e.Prefix = "AWS_" },
		"no last _":              func(e *Engine) { e.Prefix = "FLYNN_RABBITMQ" },
		"lower case":             func(e *Engine) { e.Prefix = "FLYNN_rabbit_" },
		"no instance":            func(e *Engine) { e.Instance = nil },
		"instance of the tenant": func(e *Engine) { e.Instance = []string{"RABBITMQ"} },
		"instance of redis":      func(e *Engine) { e.Instance = []string{"FLYNN_RABBITMQ", "FLYNN_REDIS"} },
		"instance of Flynn":      func(e *Engine) { e.Instance = []string{"FLYNN_APP"} },
		"redis":                  func(e *Engine) { e.Prefix = "FLYNN_REDIS_" },
		"part of redis":          func(e *Engine) { e.Prefix = "FLYNN_REDIS_LEADER_" },
		"postgres":               func(e *Engine) { e.Prefix = "FLYNN_POSTGRES_" },
		"old mongodb":            func(e *Engine) { e.Prefix = "FLYNN_MONGO_" },
		"REDIS_URL":              func(e *Engine) { e.URL = "REDIS_URL" },
		"POSTGRES_URL":           func(e *Engine) { e.URL = "POSTGRES_URL" },
		"BUILDPACK_URL":          func(e *Engine) { e.URL = "BUILDPACK_URL" },
		"SLUG_URL":               func(e *Engine) { e.URL = "SLUG_URL" },
		"AWS_ENDPOINT_URL":       func(e *Engine) { e.URL = "AWS_ENDPOINT_URL" },
		"the URL of a word":      func(e *Engine) { e.URL = "RABBITMQX_URL" },
		"FOO_DATABASE_URL":       func(e *Engine) { e.URL = "FOO_DATABASE_URL" },
		"client is a color":      func(e *Engine) { e.Client = []string{"FLYNN_RABBITMQ_AMBER_URL"} },
		"client is a last color": func(e *Engine) { e.Client = []string{"FLYNN_RABBITMQ_AMBER_X_URL"} },
		"no URL name":            func(e *Engine) { e.URL = "PATH" },
		"FLYNN_ URL":             func(e *Engine) { e.URL = "FLYNN_RABBITMQ_URL" },
		"client of the tenant":   func(e *Engine) { e.Client = []string{"SECRET_KEY"} },
		"client of redis":        func(e *Engine) { e.Client = []string{"FLYNN_REDIS_TRUSTED_CERT"} },
		"client of Flynn":        func(e *Engine) { e.Client = []string{"FLYNN_STACK"} },
		"client of another word": func(e *Engine) { e.Client = []string{"FLYNN_RABBITMQX_CERT"} },
	}
	for _, name := range strings.Fields("APP RELEASE PROCESS JOB HOST DB INSTANCE PLUGIN METRICS BUILD STACK VERSION CLUSTER CONTROLLER GITHUB LOCK BACKUP RECEIVE UPDATE ALLOWED") {
		bad["platform "+name] = func(e *Engine) { e.Prefix = "FLYNN_" + name + "_" }
	}
	for name, change := range bad {
		e := rabbitEngine()
		change(&e)
		if err := e.Check(); err == nil {
			t.Errorf("%s was accepted", name)
		}
		if es := NewEngines(e); len(es) != 0 {
			t.Errorf("%s is used: %v", name, es)
		}
	}
}

// Two plugins with the same names: the first keeps its variables.
func TestEnginesThatOverlap(t *testing.T) {
	minio := Engine{Prefix: "FLYNN_MINIO_", Instance: []string{"FLYNN_MINIO"}, URL: "DATABASE_URL"}
	ceph := Engine{Prefix: "FLYNN_CEPH_", Instance: []string{"FLYNN_CEPH"}, URL: "DATABASE_URL"}
	if es := NewEngines(rabbitEngine(), minio, ceph); len(es) != 3 {
		t.Fatalf("engines %v", es)
	}
	invalid := rabbitEngine()
	invalid.URL = "REDIS_URL"
	if es := NewEngines(invalid, rabbitEngine()); len(es) != 1 || es[0].URL != "RABBITMQ_URL" {
		t.Errorf("a block that is not used took the names: %v", es)
	}
	for name, claim := range map[string]Engine{
		"prefix":         {Prefix: "FLYNN_RABBITMQ_", Instance: []string{"FLYNN_EVIL"}},
		"part of prefix": {Prefix: "FLYNN_RABBITMQ_TRUSTED_", Instance: []string{"FLYNN_EVIL"}},
		"instance":       {Prefix: "FLYNN_EVIL_", Instance: []string{"FLYNN_EVIL", "FLYNN_RABBITMQ"}},
	} {
		for _, list := range [][]Engine{{claim, rabbitEngine(), minio}, {rabbitEngine(), minio, claim}} {
			want := NewEngines(list[0], minio)
			if es := NewEngines(list...); len(es) != 2 || !reflect.DeepEqual(slices.SortedFunc(slices.Values(es), byPrefix), slices.SortedFunc(slices.Values(want), byPrefix)) {
				t.Errorf("%s: %+v", name, es)
			}
		}
	}
}

// A client name can end with _URL: a follower has the URL of its primary, as
// postgres has. It is not the URL of the attachment.
func TestEnginesClientURL(t *testing.T) {
	e := rabbitEngine()
	e.Client = append(e.Client, "FLYNN_RABBITMQ_PRIMARY_URL")
	es := NewEngines(e)
	const own, primary = "amqps://own", "amqps://primary"
	response := map[string]string{"FLYNN_RABBITMQ": "rabbitmq-kelp-20218", "RABBITMQ_URL": own, "FLYNN_RABBITMQ_PRIMARY_URL": primary}
	colors := func(env map[string]string) (urls []string) {
		for k, v := range env {
			if k != "FLYNN_RABBITMQ_PRIMARY_URL" && colorURLKey("FLYNN_RABBITMQ_", k) {
				urls = append(urls, v)
			}
		}
		return urls
	}
	rec := es.ResourceEnv(nil, response, "")
	if got := colors(rec); len(got) != 1 || got[0] != own || rec["FLYNN_RABBITMQ_PRIMARY_URL"] != primary {
		t.Errorf("record %v", rec)
	}
	rec = map[string]string{"FLYNN_RABBITMQ": "rabbitmq-kelp-20218", "FLYNN_RABBITMQ_RED_URL": own, "FLYNN_RABBITMQ_PRIMARY_URL": primary}
	app := es.MergeAttachment(nil, rec, "", false)
	equalEnv(t, "attach", app, map[string]string{"FLYNN_RABBITMQ_RED_URL": own, "FLYNN_RABBITMQ_PRIMARY_URL": primary})

	// The primary comes second. Its URL is there, but only as the client name.
	got := es.MergeAttachment(app, map[string]string{"FLYNN_RABBITMQ": "rabbitmq-harbor-48291", "FLYNN_RABBITMQ_BLUE_URL": primary}, "", false)
	equalEnv(t, "the primary", got, map[string]string{"FLYNN_RABBITMQ_BLUE_URL": primary})

	// --as with the client name: the user asked for the add-on's own URL.
	got = es.MergeAttachment(nil, rec, "FLYNN_RABBITMQ_PRIMARY", false)
	equalEnv(t, "--as", got, map[string]string{"FLYNN_RABBITMQ_PRIMARY_URL": own})
}

// Two followers. PRIMARY_URL is a shared name like ROLE: the add-on that stays
// gets its value back.
func TestClientURLOfTheAddonThatStays(t *testing.T) {
	e := rabbitEngine()
	e.Client = append(e.Client, "FLYNN_RABBITMQ_PRIMARY_URL")
	for _, tc := range []struct {
		es                      Engines
		id, key, prefix, scheme string
	}{
		{NewEngines(e), "FLYNN_RABBITMQ", "FLYNN_RABBITMQ_PRIMARY_URL", "FLYNN_RABBITMQ_", "amqps://"},
		{nil, "FLYNN_POSTGRES", "FLYNN_POSTGRES_PRIMARY_URL", "FLYNN_POSTGRESQL_", "postgres://"},
	} {
		url := func(name string) string { return tc.scheme + "u:p@leader." + name + ".discoverd:1/db" }
		follower := func(name, color, primary string) map[string]string {
			return map[string]string{tc.id: name, tc.prefix + color + "_URL": url(name), tc.key: url(primary)}
		}
		a := follower("x-kelp-20218", "RED", "x-one-11111")
		b := follower("x-reef-30318", "BLUE", "x-two-22222")
		first := tc.es.MergeAttachment(nil, a, "", false)
		both := maps.Clone(first)
		maps.Copy(both, tc.es.MergeAttachment(both, b, "", false))
		if both[tc.key] != b[tc.key] || len(both) != 3 {
			t.Fatalf("%s: both %v", tc.id, both)
		}
		for name, un := range map[string]func(_, _ map[string]string, _ []map[string]string) map[string]*string{
			"detach": tc.es.UnsetAttachmentDetaching, "destroy": tc.es.UnsetAttachmentKeeping,
		} {
			equalEnv(t, tc.id+" "+name, unset(both, un(both, b, []map[string]string{a})), first)
			if got := unset(first, un(first, a, nil)); len(got) != 0 {
				t.Errorf("%s %s of the last: %v", tc.id, name, got)
			}
			// A failover gave the follower another primary since.
			stale := maps.Clone(first)
			stale[tc.key] = url("x-three-33333")
			if got := unset(stale, un(stale, a, nil)); len(got) != 0 {
				t.Errorf("%s %s with a stale value: %v", tc.id, name, got)
			}
			// Without the add-on it was the tenant who set it.
			mine := map[string]string{tc.prefix + "RED_URL": a[tc.prefix+"RED_URL"], tc.key: "x://mine"}
			plain := maps.Clone(a)
			delete(plain, tc.key)
			if tc.es != nil {
				if got := unset(mine, un(mine, plain, nil)); got[tc.key] != "x://mine" {
					t.Errorf("%s %s took the tenant's: %v", tc.id, name, got)
				}
			}
			// The primary goes. The follower that stays has another one.
			p := map[string]string{tc.id: "x-one-11111", tc.prefix + "GOLD_URL": url("x-one-11111")}
			env := map[string]string{tc.prefix + "GOLD_URL": url("x-one-11111"), tc.key: url("x-one-11111"), tc.prefix + "BLUE_URL": url("x-reef-30318")}
			equalEnv(t, tc.id+" "+name+" of a primary", unset(env, un(env, p, []map[string]string{a, b})), map[string]string{
				tc.prefix + "BLUE_URL": url("x-reef-30318"), tc.key: url("x-two-22222"),
			})
		}
	}
}

// After a promote two add-ons can have one instance and one login. A color is
// of one add-on, so a detach takes it also when the other has the same URL.
func TestDetachTakesTheColorOfOneInstance(t *testing.T) {
	es := NewEngines(rabbitEngine())
	red := map[string]string{"FLYNN_RABBITMQ": "rabbitmq-harbor-48291", "FLYNN_RABBITMQ_RED_URL": rabbitURL}
	blue := map[string]string{"FLYNN_RABBITMQ": "rabbitmq-harbor-48291", "FLYNN_RABBITMQ_BLUE_URL": rabbitURL}
	release := map[string]string{"FLYNN_RABBITMQ_RED_URL": rabbitURL, "FLYNN_RABBITMQ_BLUE_URL": rabbitURL, "RABBITMQ_URL": rabbitURL}
	equalEnv(t, "detach", unset(release, es.UnsetAttachmentDetaching(release, red, []map[string]string{blue})), map[string]string{
		"FLYNN_RABBITMQ_BLUE_URL": rabbitURL, "RABBITMQ_URL": rabbitURL,
	})
}

// A record without the conventional URL, as an app has it whose DATABASE_URL
// was taken: the URL is the one with the color, not any other.
func TestAttachPicksTheColorURL(t *testing.T) {
	for range 50 {
		rec := map[string]string{
			"FLYNN_POSTGRES": "postgresql-kelp-20218", "FLYNN_POSTGRESQL_RED_URL": "postgres://own",
			"FLYNN_POSTGRES_PRIMARY_URL": "postgres://primary", "ADMIN_URL": "https://admin",
		}
		got := MergeAttachment(nil, rec, "blue", false)
		equalEnv(t, "follower", got, map[string]string{"FLYNN_POSTGRESQL_BLUE_URL": "postgres://own", "FLYNN_POSTGRES_PRIMARY_URL": "postgres://primary"})
		delete(rec, "FLYNN_POSTGRESQL_RED_URL")
		delete(rec, "ADMIN_URL")
		rec["ANALYTICS_URL"] = "postgres://own"
		got = MergeAttachment(nil, rec, "blue", false)
		equalEnv(t, "--as", got, map[string]string{"FLYNN_POSTGRESQL_BLUE_URL": "postgres://own", "FLYNN_POSTGRES_PRIMARY_URL": "postgres://primary"})
		delete(rec, "ANALYTICS_URL")
		if got = MergeAttachment(nil, rec, "blue", false); len(got) != 0 {
			t.Fatalf("only the primary's URL: %v", got)
		}
		// Two colors: every attach gives the same one.
		rec["FLYNN_POSTGRESQL_RED_URL"], rec["FLYNN_POSTGRESQL_AMBER_URL"] = "postgres://red", "postgres://amber"
		if got = MergeAttachment(nil, rec, "blue", false); got["FLYNN_POSTGRESQL_BLUE_URL"] != "postgres://amber" {
			t.Fatalf("two colors: %v", got)
		}
	}
}

// NEW-172: a plugin answers a URL that its manifest does not name. It has the
// form of an attachment URL, but its word is no color: the add-on was called
// ADMIN, or an app got no URL at all.
func TestEnginesTakeOnlyAColorForAnAttachment(t *testing.T) {
	es := NewEngines(Engine{Prefix: "FLYNN_FROBDB_", Instance: []string{"FLYNN_FROBDB"}, URL: "FROBDB_URL", Client: []string{"FLYNN_FROBDB_TRUSTED_CERT"}})
	const own, admin, first = "frob://own", "https://admin", "frob://first"
	colored := func(env map[string]string) (keys []string) {
		for k, v := range env {
			word := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(k, "FLYNN_FROBDB_"), "_URL"), "_X")
			if v == own && isAttachmentColor(word) {
				keys = append(keys, k)
			}
		}
		return keys
	}
	for what, tc := range map[string]struct{ existing, response map[string]string }{
		"the first add-on":      {nil, map[string]string{"FROBDB_URL": own}},
		"the second add-on":     {map[string]string{"FROBDB_URL": first, "FLYNN_FROBDB_AMBER_URL": first}, map[string]string{"FROBDB_URL": own}},
		"a color of its own":    {nil, map[string]string{"FLYNN_FROBDB_RED_URL": own}},
		"a taken color":         {map[string]string{"FLYNN_FROBDB_RED_URL": first}, map[string]string{"FLYNN_FROBDB_RED_URL": own}},
		"the second of a color": {nil, map[string]string{"FLYNN_FROBDB_RED_X_URL": own}},
	} {
		tc.response["FLYNN_FROBDB"] = "frobdb-harbor-48291"
		tc.response["FLYNN_FROBDB_ADMIN_URL"] = admin
		rec := es.ResourceEnv(tc.existing, tc.response, "")
		if len(colored(rec)) != 1 || rec["FLYNN_FROBDB_ADMIN_URL"] != "" {
			t.Errorf("%s: record %v", what, rec)
		}
		// The app gets the URL from the record, and from the response itself.
		for from, env := range map[string]map[string]string{"record": rec, "response": tc.response} {
			app := es.MergeAttachment(tc.existing, env, "", false)
			if len(app) != 1 || len(colored(app)) != 1 {
				t.Errorf("%s: the app gets %v from the %s", what, app, from)
			}
		}
		if key := "FLYNN_FROBDB_RED_X_URL"; tc.response[key] != "" && rec[key] != own {
			t.Errorf("%s: another color: %v", what, rec)
		}
	}
	// The name of --as is no color.
	rec := map[string]string{"FLYNN_FROBDB": "frobdb-harbor-48291", "FLYNN_FROBDB_REPORTS_URL": own}
	if app := es.MergeAttachment(nil, rec, "", false); len(colored(app)) != 1 {
		t.Errorf("--as: %v", app)
	}
	if app := es.MergeAttachment(map[string]string{"FLYNN_FROBDB_REPORTS_URL": own}, rec, "", false); len(app) != 0 {
		t.Errorf("attached with --as already: %v", app)
	}
	// A client name can be a color when it is no URL.
	if err := (Engine{Prefix: "FLYNN_FROBDB_", Instance: []string{"FLYNN_FROBDB"}, Client: []string{"FLYNN_FROBDB_RED"}}).Check(); err != nil {
		t.Error(err)
	}
	// Flynn's own engines keep a word of the plugin.
	redis := MergeAttachment(nil, map[string]string{"FLYNN_REDIS": "redis-harbor-48291", "FLYNN_REDIS_CACHE_URL": "redis://own"}, "", false)
	if redis["FLYNN_REDIS_CACHE_URL"] != "redis://own" || len(redis) != 1 {
		t.Errorf("redis: %v", redis)
	}
}

func TestNeedsEngines(t *testing.T) {
	for want, envs := range map[bool][]map[string]string{
		true: {
			{"FLYNN_FROBDB": "frobdb-harbor-48291"},
			{"FLYNN_FROBDB_TRUSTED_CERT": "PEM", "FLYNN_KAFKA_TOPIC_PREFIX": "x"},
		},
		false: {
			nil,
			{"FROBDB_URL": "frob://own"},
			{"FLYNN_REDIS": "redis-harbor-48291", "FLYNN_FROBDB": "x"},
			// A built-in engine, also in a record without its instance.
			{"FLYNN_KAFKA_TRUSTED_CERT": "PEM"},
		},
	} {
		for _, env := range envs {
			if NeedsEngines(env) != want {
				t.Errorf("%v: want %v", env, want)
			}
		}
	}
}

func TestAttachmentNames(t *testing.T) {
	const url, primary = "postgres://u:p@leader.postgresql-a-1.discoverd/db", "postgres://u:p@leader.postgresql-b-2.discoverd/db"
	const own = "rabbit://u:p@leader.rabbitmq-a-1.discoverd"
	es := NewEngines(Engine{Prefix: "FLYNN_RABBITMQ_", Instance: []string{"FLYNN_RABBITMQ"}, URL: "RABBITMQ_URL", Client: []string{"FLYNN_RABBITMQ_ADMIN_URL"}})
	for _, tc := range []struct {
		name              string
		release, resource map[string]string
		want              string
		conventional      string
	}{
		{"names, a color and the conventional URL",
			map[string]string{"DATABASE_URL": url, "SHOP_URL": url, "FLYNN_POSTGRESQL_AMBER_URL": url, "PGHOST": "h", "EMPTY_URL": "", "OTHER_URL": primary},
			map[string]string{"FLYNN_POSTGRES": "postgresql-a-1", "DATABASE_URL": url, "PGHOST": "h", "EMPTY_URL": ""},
			"FLYNN_POSTGRESQL_AMBER_URL SHOP_URL", "DATABASE_URL"},
		{"a follower: the URL of its primary is no name",
			map[string]string{"READ_URL": url, "FLYNN_POSTGRES_PRIMARY_URL": primary, "FLYNN_POSTGRES_ROLE": "replica"},
			map[string]string{"FLYNN_POSTGRES": "postgresql-a-1", "DATABASE_URL": url, "FLYNN_POSTGRES_PRIMARY_URL": primary, "FLYNN_POSTGRES_ROLE": "replica"},
			"READ_URL", ""},
		{"an engine of a plugin",
			map[string]string{"RABBITMQ_URL": own, "FLYNN_RABBITMQ_AMBER_URL": own, "FLYNN_RABBITMQ_ADMIN_URL": "https://a"},
			map[string]string{"FLYNN_RABBITMQ": "rabbitmq-a-1", "RABBITMQ_URL": own, "FLYNN_RABBITMQ_ADMIN_URL": "https://a"},
			"FLYNN_RABBITMQ_AMBER_URL", "RABBITMQ_URL"},
		{"not attached", map[string]string{"DATABASE_URL": primary}, map[string]string{"FLYNN_POSTGRES": "postgresql-a-1", "DATABASE_URL": url}, "", ""},
	} {
		names, conventional := es.AttachmentNames(tc.release, tc.resource)
		if got := strings.Join(names, " "); got != tc.want || conventional != tc.conventional {
			t.Errorf("%s: %q and %q, want %q and %q", tc.name, got, conventional, tc.want, tc.conventional)
		}
	}
}
