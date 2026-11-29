package main

import (
	"errors"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

type fakePluginRunClient struct {
	controller.Client
	sent *ct.NewJob
}

func (f *fakePluginRunClient) GetApp(id string) (*ct.App, error) {
	return &ct.App{ID: id, Name: id}, nil
}
func (f *fakePluginRunClient) GetRelease(id string) (*ct.Release, error) {
	return nil, errors.New("GetRelease must not be called for a plugin job")
}
func (f *fakePluginRunClient) RunJobDetached(app string, req *ct.NewJob) (*ct.Job, error) {
	f.sent = req
	return &ct.Job{ID: "j1"}, nil
}

// NEW-44: a plugin job has no release id; the CLI sends the plugin request
// and does not look the (empty) release up.
func TestRunJobSendsThePluginRequest(t *testing.T) {
	captureLog(t)
	c := &fakePluginRunClient{}
	req := &ct.PluginJobRequest{Plugin: "redis-plugin", API: true}
	if err := runJob(c, runConfig{App: "shop", Detached: true, Plugin: req, Args: []string{"/bin/flynn-redis-api", "task", "info", "r1"}}); err != nil {
		t.Fatal(err)
	}
	if c.sent == nil || c.sent.Plugin != req || c.sent.ReleaseID != "" {
		t.Fatalf("sent %+v", c.sent)
	}
}
