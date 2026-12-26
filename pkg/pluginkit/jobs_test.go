package pluginkit

import (
	"errors"
	"slices"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type jobsCtl struct {
	formations []*ct.Formation
	releases   map[string]string // by app id
	err        error
}

func (c *jobsCtl) FormationList(string) ([]*ct.Formation, error) { return c.formations, c.err }

func (c *jobsCtl) GetApp(id string) (*ct.App, error) {
	if c.releases[id] == "" {
		return nil, ct.ErrNotFound
	}
	return &ct.App{ID: id, Name: "app-" + id}, nil
}

func (c *jobsCtl) GetAppRelease(id string) (*ct.Release, error) {
	if c.releases[id] == "" {
		return nil, ct.ErrNotFound
	}
	return &ct.Release{ID: c.releases[id]}, nil
}

// A new role is written on a new release, and the job stays on an older one.
func TestReleasesToStop(t *testing.T) {
	c := &jobsCtl{formations: []*ct.Formation{
		{ReleaseID: "older", Processes: map[string]int{"db": 1}},
		nil,
		{ReleaseID: "stopped", Processes: map[string]int{"db": 0}},
		{ReleaseID: "other", Processes: map[string]int{"web": 1}},
		{ReleaseID: "current", Processes: map[string]int{"db": 1}},
	}}
	if got, err := ReleasesToStop(c, "app", "current", "db"); err != nil || !slices.Equal(got, []string{"current", "older"}) {
		t.Errorf("%v %v", got, err)
	}
	c.err = errors.New("no answer")
	if got, err := ReleasesToStop(c, "app", "current", "db"); err == nil {
		t.Errorf("%v without the formations", got)
	}
}

func TestDeployedBy(t *testing.T) {
	c := &jobsCtl{releases: map[string]string{"1": "a", "2": "b", "3": "c"}}
	failed := errors.New("one failed")
	got, err := DeployedBy(c, []string{"3", "2", "1", "gone"}, func() error {
		c.releases["3"], c.releases["1"] = "d", "e"
		return failed
	})
	if !slices.Equal(got, []string{"app-1", "app-3"}) || err != failed {
		t.Errorf("%v %v", got, err)
	}
}
