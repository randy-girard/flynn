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

type hostTrustRow struct {
	build, system                                               bool
	rejectHostNet, rejectHostPID, rejectCgroups, rejectProfiles bool
}

// TestHostTrustMatrixCharacterisation pins the host's own answers (the
// build predicate, the system predicate and the AddJob gate) over the
// shared job shapes. Written before CORE-13's refactor; nil is skipped
// because the old isBuildJob dereferences it and AddJob never sees nil.
func TestHostTrustMatrixCharacterisation(t *testing.T) {
	user := hostTrustRow{rejectHostNet: true, rejectHostPID: true, rejectCgroups: true, rejectProfiles: true}
	tenantBuild := hostTrustRow{build: true, rejectHostNet: true, rejectHostPID: true}
	system := hostTrustRow{system: true}
	want := map[string]hostTrustRow{
		"empty":                                                     user,
		"tenant web":                                                user,
		"tenant app named builder, web":                             user,
		"tenant app named builder, one-off":                         user,
		"tenant app claiming plugin meta":                           user,
		"flynn-system-app=TRUE (malformed)":                         user,
		"flynn-system-app=1 (malformed)":                            user,
		"flynn-system-app empty":                                    user,
		"partition System (wrong case)":                             user,
		"tenant slugbuilder":                                        tenantBuild,
		"tenant dockerbuilder":                                      tenantBuild,
		"image builder (builder/build.go)":                          {build: true, system: true},
		"app named builder on the system partition, no system meta": system,
		"system app web (controller)":                               system,
		"system partition, nil metadata":                            system,
		// Engines and datastore one-offs: AddJob strips their escape knobs
		// first, so nothing is left to reject.
		"system postgres engine":                 system,
		"datastore plugin one-off (maintenance)": system,
		"datastore plugin web API":               system,
		// OLD: the AddJob gate lets a system-marked slugbuilder keep host
		// network and host PID.
		"slugbuilder carrying the system marker (no producer today)": {build: true, system: true},
	}
	api := newTrustTestAPI(t)
	for i, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		w, ok := want[tc.Name]
		if !ok {
			t.Fatalf("no expectation for %q", tc.Name)
		}
		got := hostTrustRow{build: isBuildJob(tc.Job), system: isSystemJob(tc.Job)}
		knob := func(n int, set func(*host.Job), field string) bool {
			j := trusttest.Cases()[i].Job
			j.ID = fmt.Sprintf("hosttest-trust%d.%d", i, n)
			j.Mountspecs = []*host.Mountspec{{}}
			set(j)
			return addJobRejects(t, api, j, field)
		}
		got.rejectHostNet = knob(0, func(j *host.Job) { j.Config.HostNetwork = true }, "host_network")
		got.rejectHostPID = knob(1, func(j *host.Job) { j.Config.HostPIDNamespace = true }, "host_pid_namespace")
		got.rejectCgroups = knob(2, func(j *host.Job) { j.Config.WriteableCgroups = true }, "writeable_cgroups")
		got.rejectProfiles = knob(3, func(j *host.Job) { j.Profiles = []host.JobProfile{host.JobProfileZFS} }, "profiles")
		if got != w {
			t.Errorf("%s: got %+v, want %+v", tc.Name, got, w)
		}
	}
}
