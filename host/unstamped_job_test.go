package main

import (
	"path/filepath"
	"testing"

	"github.com/inconshreveable/log15"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// CORE-35-F1: only a job that ran before the update of its host gets its datastores from its
// env, which is the tenant's. One that starts without the controller's list gets none.
func TestAJobStartedWithoutTheStampGetsNoDatastore(t *testing.T) {
	const redis = "redis-lagoon-59415"
	path := filepath.Join(t.TempDir(), "host-state-db")
	state := NewState("host-test", path)
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	h := &Host{id: "host-test", state: state, backend: MockBackend{}, log: log15.New()}
	h.log.SetHandler(log15.DiscardHandler())
	api := &jobAPI{host: h, addJobRateLimitBucket: NewRateLimitBucket(10)}

	job := func(id string, metadata map[string]string) *host.Job {
		for k, v := range map[string]string{"flynn-controller.app": "app-one-id", "flynn-controller.app_name": "app-one", "flynn-controller.type": "web"} {
			metadata[k] = v
		}
		return &host.Job{ID: id, Metadata: metadata, Mountspecs: []*host.Mountspec{{}},
			Config: host.ContainerConfig{Env: map[string]string{"REDIS_URL": "redis://:x@leader." + redis + ".discoverd:6379"}}}
	}
	// It is there from before: the older version of flynn-host saved it without a stamp.
	if err := state.AddJob(job("before", map[string]string{})); err != nil {
		t.Fatal(err)
	}
	for id, metadata := range map[string]map[string]string{
		"new":      {},
		"no-list":  {netpolicy.MetaJobDiscoverdEngines: ""},
		"attached": {netpolicy.MetaJobDiscoverdAllow: redis},
	} {
		if code := postAddJob(t, api, job(id, metadata)); code != 200 {
			t.Fatalf("%s: status %d", id, code)
		}
	}

	check := func(when string, s *State) {
		t.Helper()
		for id, want := range map[string]string{"before": redis, "new": "", "no-list": "", "attached": redis} {
			active := s.GetJob(id)
			if active == nil {
				t.Errorf("%s: %s is not there", when, id)
				continue
			}
			if got := netpolicy.OverlayInstanceMeta(active.Job)[netpolicy.MetaDiscoverdAllow]; got != want {
				t.Errorf("%s: %s may resolve %q, want %q", when, id, got, want)
			}
		}
	}
	check("at once", state)

	// flynn-host restarts: a job that began without a stamp is not one from before now.
	state.CloseDB()
	again := NewState("host-test", path)
	if err := again.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer again.CloseDB()
	if _, err := again.Restore(MockBackend{}, make(host.LogBuffers)); err != nil {
		t.Fatal(err)
	}
	check("after a restart", again)
}
