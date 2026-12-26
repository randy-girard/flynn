package resname

import (
	"fmt"
	"maps"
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
		"as it is":           func(*Engine) {},
		"no URL":             func(e *Engine) { e.URL = "" },
		"DATABASE_URL":       func(e *Engine) { e.URL = "DATABASE_URL" },
		"a shared name":      func(e *Engine) { e.URL = "AMQP_URL" },
		"a longer word":      func(e *Engine) { e.Prefix, e.Instance, e.Client = "FLYNN_APPSEARCH_", []string{"FLYNN_APPSEARCH"}, nil },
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

// Two plugins with the same names: neither can take the other's variables.
func TestEnginesThatOverlap(t *testing.T) {
	minio := Engine{Prefix: "FLYNN_MINIO_", Instance: []string{"FLYNN_MINIO"}, URL: "S3_URL"}
	ceph := Engine{Prefix: "FLYNN_CEPH_", Instance: []string{"FLYNN_CEPH"}, URL: "S3_URL"}
	if es := NewEngines(rabbitEngine(), minio, ceph); len(es) != 3 {
		t.Fatalf("engines %v", es)
	}
	for name, claim := range map[string]Engine{
		"prefix":         {Prefix: "FLYNN_RABBITMQ_", Instance: []string{"FLYNN_EVIL"}},
		"part of prefix": {Prefix: "FLYNN_RABBITMQ_TRUSTED_", Instance: []string{"FLYNN_EVIL"}},
		"instance":       {Prefix: "FLYNN_EVIL_", Instance: []string{"FLYNN_EVIL", "FLYNN_RABBITMQ"}},
		"URL":            {Prefix: "FLYNN_EVIL_", Instance: []string{"FLYNN_EVIL"}, URL: "RABBITMQ_URL"},
	} {
		for _, list := range [][]Engine{{claim, rabbitEngine(), minio}, {minio, rabbitEngine(), claim}} {
			if es := NewEngines(list...); len(es) != 1 || es[0].Prefix != minio.Prefix {
				t.Errorf("%s: %s", name, fmt.Sprint(es))
			}
		}
	}
}
