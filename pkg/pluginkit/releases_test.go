package pluginkit_test

import (
	"errors"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit"
)

type releaseCtl struct {
	apps  []*ct.App
	roles map[string]string // release -> role
	reads int
	err   error
}

func (c *releaseCtl) AppList() ([]*ct.App, error) { return c.apps, c.err }

func (c *releaseCtl) GetAppRelease(id string) (*ct.Release, error) {
	c.reads++
	for _, app := range c.apps {
		if app.ID == id {
			return &ct.Release{ID: app.ReleaseID, Env: map[string]string{"ROLE": c.roles[app.ReleaseID]}}, c.err
		}
	}
	return nil, errors.New("not found")
}

func TestReleasesReadEachReleaseOnce(t *testing.T) {
	ctl := &releaseCtl{
		apps:  []*ct.App{{ID: "a", ReleaseID: "r1"}, {ID: "b", ReleaseID: "r2"}},
		roles: map[string]string{"r1": "primary", "r2": "follower", "r3": "primary"},
	}
	var releases pluginkit.Releases
	pass := func() map[string]string {
		t.Helper()
		c := releases.Reader(ctl)
		apps, err := c.AppList()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, app := range apps {
			rel, err := c.GetAppRelease(app.ID)
			if err != nil {
				t.Fatal(err)
			}
			got[app.ID] = rel.Env["ROLE"]
			rel.Env["ROLE"] = "changed by the caller"
		}
		return got
	}
	for i := range 3 {
		if got := pass(); got["a"] != "primary" || got["b"] != "follower" || ctl.reads != 2 {
			t.Fatalf("pass %d: %v after %d reads", i, got, ctl.reads)
		}
	}
	ctl.apps[1].ReleaseID = "r3"
	if got := pass(); got["b"] != "primary" || ctl.reads != 3 {
		t.Fatalf("after a new release: %v, %d reads", got, ctl.reads)
	}
	// An app that is gone and comes back is read again.
	b := ctl.apps[1]
	ctl.apps = ctl.apps[:1]
	pass()
	ctl.apps = append(ctl.apps, b)
	if pass(); ctl.reads != 4 {
		t.Fatalf("%d reads", ctl.reads)
	}
}

// The release can change between the list and the read. What is kept is what
// the list said, so the next pass reads again.
func TestReleasesDoNotKeepAReleaseTheListDidNotName(t *testing.T) {
	ctl := &releaseCtl{apps: []*ct.App{{ID: "a", ReleaseID: "r1"}}, roles: map[string]string{"r1": "follower", "r2": "primary"}}
	var releases pluginkit.Releases
	c := releases.Reader(ctl)
	if _, err := c.AppList(); err != nil {
		t.Fatal(err)
	}
	ctl.apps = []*ct.App{{ID: "a", ReleaseID: "r2"}}
	if rel, err := c.GetAppRelease("a"); err != nil || rel.ID != "r2" {
		t.Fatalf("%v %v", rel, err)
	}
	if rel, err := c.GetAppRelease("a"); err != nil || rel.ID != "r2" || ctl.reads != 2 {
		t.Fatalf("%v %v after %d reads", rel, err, ctl.reads)
	}
	// Without a list nothing says which release is the current one.
	if _, err := releases.Reader(ctl).GetAppRelease("a"); err != nil || ctl.reads != 3 {
		t.Fatalf("%v after %d reads", err, ctl.reads)
	}
	ctl.err = errors.New("connection refused")
	if _, err := releases.Reader(ctl).AppList(); err == nil {
		t.Fatal("the error is lost")
	}
}
