package datastoreguard

import (
	"errors"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// fakeController is the part of the controller client a datastore plugin
// gives the guard.
type fakeController struct {
	apps      []*ct.App
	resources []*ct.Resource
	rel       map[string]*ct.Release
	relErr    map[string]error
	listErr   error
	resErr    error
	relCalls  []string
}

func (f *fakeController) AppList() ([]*ct.App, error) { return f.apps, f.listErr }
func (f *fakeController) ResourceListAll() ([]*ct.Resource, error) {
	return f.resources, f.resErr
}
func (f *fakeController) GetAppRelease(id string) (*ct.Release, error) {
	f.relCalls = append(f.relCalls, id)
	if err := f.relErr[id]; err != nil {
		return nil, err
	}
	return f.rel[id], nil
}

// controllerOf is a controller with these apps, releases and attachments.
func controllerOf(refs []AppRef) *fakeController {
	c := &fakeController{rel: map[string]*ct.Release{}}
	for _, ref := range refs {
		c.apps = append(c.apps, &ct.App{ID: ref.ID, Name: ref.Name, OwnerAccount: ref.OwnerAccount, Meta: ref.Meta})
		c.rel[ref.ID] = &ct.Release{Env: ref.Env}
		for _, env := range ref.ResourceEnvs {
			c.resources = append(c.resources, &ct.Resource{Env: env, Apps: []string{ref.ID}})
		}
	}
	return c
}

const harbor = "redis-harbor-48291"

// The redis plugin's upgrade view: the instance app (no owner, like every
// plugin-created app), tenant A's app attached to the resource, and tenant
// B's app that only names the instance in its own env.
func harborCluster() *fakeController {
	url := "redis://:pw@leader." + harbor + ".discoverd:6379"
	return &fakeController{
		apps: []*ct.App{
			{ID: "ds", Name: harbor},
			{ID: "a", Name: "a-web", OwnerAccount: "user:a"},
			{ID: "b", Name: "b-web", OwnerAccount: "user:b"},
		},
		resources: []*ct.Resource{
			{ID: "res-a", Env: map[string]string{"FLYNN_REDIS": harbor, "REDIS_URL": url}, Apps: []string{"a"}},
		},
		rel: map[string]*ct.Release{
			"ds": {Env: map[string]string{"FLYNN_REDIS": harbor}},
			"a":  {Env: map[string]string{"REDIS_URL": url}},
			"b":  {Env: map[string]string{"X": harbor}},
		},
	}
}

// CORE-37-F1: the plugins' own copy of the guard read every app's release
// env, so tenant B setting X=<instance app> kept the old primary after an
// upgrade and stopped the orphan reaper. Through ControllerSource only the
// attached app counts.
func TestControllerSourceIgnoresOtherAccountsUnattachedEnv(t *testing.T) {
	c := harborCluster()
	c.resources = nil
	c.rel["a"] = &ct.Release{}
	src := NewControllerSource(c)
	who, err := ReferencingApp(src, harbor)
	if err != nil {
		t.Fatal(err)
	}
	if who != "" {
		t.Fatalf("%q named the instance in its own env without an attachment; it must not block the delete", who)
	}
	if err := RefuseIfReferenced(src, harbor); err != nil {
		t.Fatalf("delete refused: %v", err)
	}
}

func TestControllerSourceCountsAttachedConsumer(t *testing.T) {
	src := NewControllerSource(harborCluster())
	who, err := ReferencingApp(src, harbor)
	if err != nil || who != "a-web" {
		t.Fatalf("the attached consumer must block the delete, who=%q err=%v", who, err)
	}
	err = RefuseIfReferenced(src, harbor)
	if err == nil || strings.Contains(err.Error(), "b-web") {
		t.Fatalf("refusal must name the attached app only: %v", err)
	}
}

// Plugin-created apps have no owner, like the instance: a follower that
// still replicates from a primary holds it back (NEW-31 pair).
func TestControllerSourceCountsOwnerlessFollower(t *testing.T) {
	c := &fakeController{
		apps: []*ct.App{{ID: "old", Name: "redis-lagoon-04896"}, {ID: "new", Name: "redis-estuary-39405"}},
		rel: map[string]*ct.Release{
			"old": {Env: map[string]string{"FLYNN_REDIS": "redis-lagoon-04896", "FLYNN_REDIS_LEADER": "redis-estuary-39405"}},
			"new": {Env: map[string]string{"FLYNN_REDIS": "redis-estuary-39405", "FLYNN_REDIS_SERVICE_ALIAS": "redis-lagoon-04896"}},
		},
	}
	src := NewControllerSource(c)
	if err := RefuseIfReferenced(src, "redis-estuary-39405"); err == nil {
		t.Fatal("the old primary follows the promoted one; its delete must wait")
	}
	if err := RefuseIfReferenced(src, "redis-lagoon-04896"); err != nil {
		t.Fatalf("the service alias is not a data reference: %v", err)
	}
}

// Only apps that could count are read: the datastore's own account, apps
// attached to a resource that points at it. Before, the plugins read one
// release per app in the cluster on every check.
func TestControllerSourceReadsReleasesOnlyForCandidates(t *testing.T) {
	c := harborCluster()
	for i := 0; i < 40; i++ {
		id := "t" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		c.apps = append(c.apps, &ct.App{ID: id, Name: "tenant-" + id, OwnerAccount: "user:t"})
	}
	if _, err := ReferencingApp(NewControllerSource(c), harbor); err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.relCalls, ",") != "ds,a" {
		t.Fatalf("releases read for %v, want only the instance, for the names that it serves, and the attached app", c.relCalls)
	}
}

// The datastore missing from the app list has an unknown owner: every env
// match counts and every release is read, so the check fails closed.
func TestControllerSourceUnknownTargetCountsEveryReference(t *testing.T) {
	c := harborCluster()
	c.apps = c.apps[1:]
	c.resources = nil
	c.rel["a"] = &ct.Release{}
	who, err := ReferencingApp(NewControllerSource(c), harbor)
	if err != nil || who != "b-web" {
		t.Fatalf("who=%q err=%v", who, err)
	}
}

// Same rules as the plugin copies: a release that is gone is skipped, any
// other lookup error refuses the delete.
func TestControllerSourceLookupErrors(t *testing.T) {
	c := harborCluster()
	c.relErr = map[string]error{"a": errors.New("controller: app not found")}
	if who, err := ReferencingApp(NewControllerSource(c), harbor); err != nil || who != "" {
		t.Fatalf("missing release must be skipped, who=%q err=%v", who, err)
	}

	c.relErr = map[string]error{"a": errors.New("httpclient: raw req: unexpected status 404")}
	if who, err := ReferencingApp(NewControllerSource(c), harbor); err != nil || who != "" {
		t.Fatalf("missing release must be skipped, who=%q err=%v", who, err)
	}

	// The ID of an app can have 404 in it.
	for _, text := range []string{"connection refused", `Get "http://controller.discoverd/apps/0c404f3a/release": EOF`} {
		c.relErr = map[string]error{"a": errors.New(text)}
		if err := RefuseIfReferenced(NewControllerSource(c), harbor); err == nil {
			t.Fatalf("a failed release lookup must refuse the delete: %s", text)
		}
	}
	c.relErr = nil
	c.listErr = errors.New("list failed")
	if err := RefuseIfReferenced(NewControllerSource(c), harbor); err == nil {
		t.Fatal("a failed app list must refuse the delete")
	}
	c.listErr = nil
	c.resErr = errors.New("resources failed")
	if err := RefuseIfReferenced(NewControllerSource(c), harbor); err == nil {
		t.Fatal("a failed resource list must refuse the delete")
	}
	if err := RefuseIfReferenced(NewControllerSource(nil), harbor); err == nil {
		t.Fatal("no controller client must refuse the delete")
	}
}

// Nil apps and resources, and an app with no release, are skipped.
func TestControllerSourceSkipsEmptyEntries(t *testing.T) {
	c := harborCluster()
	c.apps = append(c.apps, nil, &ct.App{ID: "z", Name: "z-web"})
	c.resources = append(c.resources, nil)
	delete(c.rel, "a")
	if who, err := ReferencingApp(NewControllerSource(c), harbor); err != nil || who != "" {
		t.Fatalf("who=%q err=%v", who, err)
	}
}
