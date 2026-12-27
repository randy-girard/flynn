package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/status"
)

// userClient answers as the controller does to a user who owns the app "shop":
// GET /releases/:id and /artifacts/:id are for cluster admins.
type userClient struct {
	borrowedClient
	ran    *ct.NewJob
	scaled string
}

var errNotForUsers = httphelper.JSONError{Code: httphelper.ForbiddenErrorCode, Message: "this credential is not allowed to perform this operation on the controller"}

func (c *userClient) release(id string) *ct.Release {
	return &ct.Release{ID: id, AppID: "a1", ArtifactIDs: []string{"image-of-" + id}, Env: map[string]string{"OF": id},
		Processes: map[string]ct.ProcessType{"web": {Args: []string{"serve"}}}}
}
func (c *userClient) GetRelease(string) (*ct.Release, error)    { return nil, errNotForUsers }
func (c *userClient) GetArtifact(string) (*ct.Artifact, error)  { return nil, errNotForUsers }
func (c *userClient) GetAppRelease(string) (*ct.Release, error) { return c.release("r2"), nil }
func (c *userClient) AppReleaseList(string) ([]*ct.Release, error) {
	return []*ct.Release{c.release("r2"), c.release("r1")}, nil
}
func (c *userClient) RunJobDetached(_ string, req *ct.NewJob) (*ct.Job, error) {
	c.ran = req
	return &ct.Job{ID: "j1"}, nil
}
func (c *userClient) Status() (*status.Status, error) { return &status.Status{Version: "dev"}, nil }
func (c *userClient) GetFormation(string, string) (*ct.Formation, error) {
	return nil, controller.ErrNotFound
}
func (c *userClient) ScaleAppRelease(_, release string, _ ct.ScaleOptions) error {
	c.scaled = release
	return nil
}

// NEW-254: these ended with a 403 for everybody but a cluster admin.
func TestAUserReadsTheReleasesOfTheApp(t *testing.T) {
	withApp(t, "shop")
	file := filepath.Join(t.TempDir(), "release.json")
	if err := os.WriteFile(file, []byte(`{"env":{"A":"1"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		argv []string
		run  func(*docopt.Args, controller.Client) error
		want func(c *userClient, out string) bool
	}{
		{[]string{"run", "--detached", "ls"}, runRun, func(c *userClient, _ string) bool { return c.ran != nil && c.ran.ReleaseID == "r2" }},
		{[]string{"run", "--detached", "-r", "r1", "ls"}, runRun, func(c *userClient, _ string) bool { return c.ran != nil && c.ran.ReleaseID == "r1" }},
		{[]string{"release:show"}, runReleaseShow, func(_ *userClient, out string) bool {
			return strings.Contains(out, "ENV[OF]") && strings.Contains(out, "image-of-r2")
		}},
		{[]string{"release:show", "r1"}, runReleaseShow, func(_ *userClient, out string) bool { return strings.Contains(out, "image-of-r1") }},
		{[]string{"release:show", "--json", "r1"}, runReleaseShow, func(_ *userClient, out string) bool { return strings.Contains(out, `"r1"`) }},
		{[]string{"release:update", file, "r1"}, runReleaseUpdate, func(c *userClient, _ string) bool { return len(c.created) == 1 && c.created[0].Env["OF"] == "r1" }},
		{[]string{"scale", "--no-wait", "--release", "r1", "web=2"}, runScale, func(c *userClient, _ string) bool { return c.scaled == "r1" }},
	} {
		captureLog(t)
		c := &userClient{}
		var err error
		out := captureStdout(t, func() { err = tc.run(parseDelete(t, tc.argv...), c) })
		if err != nil || !tc.want(c, out) {
			t.Errorf("%v: %v, output %q, ran %+v, scaled %q", tc.argv, err, out, c.ran, c.scaled)
		}
	}
	// A release that the app does not have.
	if _, err := controller.ReleaseOfApp(&userClient{}, "shop", "r9"); err == nil || !strings.Contains(err.Error(), `"shop" has no release r9`) {
		t.Errorf("a foreign release: %v", err)
	}
	if _, err := controller.ReleaseOfApp(brokenClient{}, "shop", "r1"); err == nil || err.Error() != "down" {
		t.Errorf("a failing controller: %v", err)
	}
}

type brokenClient struct{ controller.Client }

func (brokenClient) GetRelease(string) (*ct.Release, error) { return nil, errors.New("down") }
