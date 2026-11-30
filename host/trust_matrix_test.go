package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
)

// addJobRejects posts job to AddJob and reports whether it was refused with
// a validation error on field.
func addJobRejects(t *testing.T, api *jobAPI, job *host.Job, field string) bool {
	t.Helper()
	body, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/host/jobs/"+job.ID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	api.AddJob(rr, req, httprouter.Params{{Key: "id", Value: job.ID}})
	return rr.Code == 400 && strings.Contains(rr.Body.String(), `"`+field+`"`)
}

func newTrustTestAPI(t *testing.T) *jobAPI {
	t.Helper()
	state := NewState("hosttest", filepath.Join(t.TempDir(), "host-state-db"))
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	h := &Host{id: "hosttest", state: state, backend: MockBackend{}, log: log15.New()}
	h.log.SetHandler(log15.DiscardHandler())
	return &jobAPI{host: h, addJobRateLimitBucket: NewRateLimitBucket(1000)}
}

// TestAddJobUsesNetpolicyTrust: the AddJob gate refuses host network,
// host PID, writable cgroups and device profiles exactly where
// netpolicy.Classify says the job may not keep them. Engines and datastore
// one-offs are stripped of those knobs first (StripDatastoreEscape), so
// nothing is left to refuse. The step-1 characterisation differed in one
// row: a system-marked slugbuilder kept host network and host PID.
func TestAddJobUsesNetpolicyTrust(t *testing.T) {
	api := newTrustTestAPI(t)
	for i, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue // AddJob always decodes a job
		}
		tr := netpolicy.Classify(tc.Job)
		knob := func(n int, set func(*host.Job), field string) bool {
			j := trusttest.Cases()[i].Job
			j.ID = fmt.Sprintf("hosttest-trust%d.%d", i, n)
			j.Mountspecs = []*host.Mountspec{{}}
			set(j)
			return addJobRejects(t, api, j, field)
		}
		escape := !tr.HostTrusted && !tr.Datastore
		build := escape && !tr.Build
		check := func(what string, got, want bool) {
			if got != want {
				t.Errorf("%s: AddJob rejects %s = %v, want %v (trust %+v)", tc.Name, what, got, want, tr)
			}
		}
		check("host network", knob(0, func(j *host.Job) { j.Config.HostNetwork = true }, "host_network"), escape)
		check("host PID", knob(1, func(j *host.Job) { j.Config.HostPIDNamespace = true }, "host_pid_namespace"), escape)
		check("writable cgroups", knob(2, func(j *host.Job) { j.Config.WriteableCgroups = true }, "writeable_cgroups"), build)
		check("profiles", knob(3, func(j *host.Job) { j.Profiles = []host.JobProfile{host.JobProfileZFS} }, "profiles"), build)
	}
	// The one row the merge changed, spelled out.
	j := &host.Job{ID: "hosttest-sysslug", Partition: "system", Mountspecs: []*host.Mountspec{{}}, Metadata: map[string]string{
		"flynn-system-app": "true", "flynn-controller.type": "slugbuilder"}}
	j.Config.HostNetwork = true
	if !addJobRejects(t, api, j, "host_network") {
		t.Error("a slugbuilder carrying the system marker must not get host network")
	}
}

// TestCgroupsReadonlyFollowsClassify: build jobs (tenant builders and the
// image builder) always get a writable cgroup; other jobs only when they
// ask and are host-trusted.
func TestCgroupsReadonlyFollowsClassify(t *testing.T) {
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		tr := netpolicy.Classify(tc.Job)
		for _, writeable := range []bool{false, true} {
			j := tc.Job
			j.Config.WriteableCgroups = writeable
			want := !tr.Build && !(writeable && tr.HostTrusted)
			if got := cgroupsReadonly(j); got != want {
				t.Errorf("%s (writeable=%v): readonly = %v, want %v", tc.Name, writeable, got, want)
			}
		}
	}
}

// TestLockUntrustedJobFollowsClassify: container setup keeps host network
// only for host-trusted jobs, and a writable cgroup for host-trusted and
// build jobs (the system-marked slugbuilder kept both before CORE-13).
func TestLockUntrustedJobFollowsClassify(t *testing.T) {
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		tr := netpolicy.Classify(tc.Job)
		j := tc.Job
		j.Config.HostNetwork = true
		j.Config.WriteableCgroups = true
		lockUntrustedJob(j)
		if j.Config.HostNetwork != tr.HostTrusted {
			t.Errorf("%s: host network kept = %v, want %v", tc.Name, j.Config.HostNetwork, tr.HostTrusted)
		}
		if want := tr.HostTrusted || tr.Build; j.Config.WriteableCgroups != want {
			t.Errorf("%s: writable cgroups kept = %v, want %v", tc.Name, j.Config.WriteableCgroups, want)
		}
	}
}
