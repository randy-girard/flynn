package pluginkit

import (
	"errors"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type copiesCtl struct {
	rels      map[string]*ct.Release // by the name of an app
	resources []*ct.Resource
	fail      string
}

func (c *copiesCtl) AppList() (apps []*ct.App, err error) {
	if c.fail == "apps" {
		return nil, errors.New("no answer")
	}
	system := map[string]string{"flynn-system-app": "true"}
	for name := range c.rels {
		apps = append(apps, &ct.App{ID: "app-" + name, Name: name, Meta: system})
	}
	return append(apps, nil, &ct.App{ID: "new", Name: "redis-new", Meta: system}, &ct.App{ID: "app-redis-b", Name: "redis-evil"}), nil
}

func (c *copiesCtl) GetAppRelease(app string) (*ct.Release, error) {
	if c.fail == "release" {
		return nil, errors.New("no answer")
	}
	if rel := c.rels[strings.TrimPrefix(app, "app-")]; rel != nil {
		return rel, nil
	}
	return nil, ct.ErrNotFound
}

func (c *copiesCtl) ResourceListAll() ([]*ct.Resource, error) {
	if c.fail == "resources" {
		return nil, errors.New("no answer")
	}
	return c.resources, nil
}

func TestSwapCopy(t *testing.T) {
	fol := func(image, leader string, more ...string) *ct.Release {
		rel := &ct.Release{ArtifactIDs: []string{image}, Env: map[string]string{"LEADER": leader, "ID": "id-1"}}
		for _, k := range more {
			rel.Env[k] = "true"
		}
		return rel
	}
	role := func(role string) *ct.Release {
		rel := fol("now", "redis-a")
		rel.Env["ROLE"] = role
		return rel
	}
	q := SwapCopy{AddOns: AddOns{AppKey: "REDIS", IDKey: "ID"}, LeaderEnv: "LEADER", RoleEnv: "ROLE", Image: "now",
		Instance: func(app string) bool { return strings.HasPrefix(app, "redis-") },
		Failover: func(env map[string]string) bool { return env["HA"] != "" }}
	for name, c := range map[string]struct {
		rel      *ct.Release
		resource *ct.Resource
		any      bool
		want     string
	}{
		"a copy":                            {rel: fol("now", "redis-a"), want: "redis-b"},
		"a follower with a resource":        {rel: fol("now", "redis-a"), resource: &ct.Resource{Env: map[string]string{"REDIS": "redis-b"}}},
		"a resource with its external id":   {rel: fol("now", "redis-a"), resource: &ct.Resource{ExternalID: "/clusters/id-1"}},
		"a resource with the id of its app": {rel: fol("now", "redis-a"), resource: &ct.Resource{ExternalID: "/clusters/app-redis-b"}},
		"a release without an image":        {rel: &ct.Release{Env: fol("", "redis-a").Env}},
		"a resource of another":             {rel: fol("now", "redis-a"), resource: &ct.Resource{Env: map[string]string{"REDIS": "redis-a"}}, want: "redis-b"},
		"a failover replica":                {rel: fol("now", "redis-a", "HA")},
		"a retired primary":                 {rel: role("deposed")},
		"a follower by its role":            {rel: role("follower"), want: "redis-b"},
		"a copy of another":                 {rel: fol("now", "redis-c")},
		"an older image":                    {rel: fol("older", "redis-a")},
		"an older image counts":             {rel: fol("older", "redis-a"), any: true, want: "redis-b"},
	} {
		ctl := &copiesCtl{rels: map[string]*ct.Release{"redis-a": fol("older", "redis-a"), "redis-b": c.rel, "shop": fol("now", "redis-a")}}
		if c.resource != nil {
			ctl.resources = []*ct.Resource{nil, c.resource}
		}
		q := q
		if c.any {
			q.Image = ""
		}
		if got, err := q.Of(ctl, "redis-a"); err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
		}
	}
	for _, fail := range []string{"apps", "release", "resources"} {
		ctl := &copiesCtl{rels: map[string]*ct.Release{"redis-b": fol("now", "redis-a")}, fail: fail}
		if got, err := q.Of(ctl, "redis-a"); err == nil || got != "" {
			t.Errorf("%s: %q %v", fail, got, err)
		}
	}
	if _, err := q.Of(noResources{}, "redis-a"); err == nil {
		t.Error("a client without resources")
	}
}

// noResources is a client that cannot list resources.
type noResources struct{}

func (noResources) AppList() ([]*ct.App, error)               { return nil, nil }
func (noResources) GetAppRelease(string) (*ct.Release, error) { return nil, ct.ErrNotFound }
