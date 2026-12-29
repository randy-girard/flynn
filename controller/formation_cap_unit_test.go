package main

import (
	"encoding/json"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestAScaleKeepsOmittedTypes(t *testing.T) {
	types := map[string]ct.ProcessType{"web": oneMiBProcess(), "worker": oneMiBProcess()}
	for name, tc := range map[string]struct {
		stored, scale map[string]int
		want          int
	}{
		// a partial worker=10 must count both
		"partial overlay": {map[string]int{"web": 10}, map[string]int{"worker": 10}, 20},
		"web replace":     {map[string]int{"web": 1, "worker": 5}, map[string]int{"web": 11}, 16},
		"scale to zero":   {map[string]int{"web": 4}, map[string]int{"web": 0}, 0},
		"new formation":   {nil, map[string]int{"web": 11}, 11},
	} {
		app, release := &ct.App{ID: "app", OwnerAccount: "user:a"}, &ct.Release{ID: "rel", Processes: types}
		forms := []memoryFormation{memFormation("user:a", "app", "rel", tc.stored, types)}
		scaled, err := (&controllerAPI{}).scaledFormations(forms, app, release, tc.scale, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if use, err := (&controllerAPI{}).formationsUse("user:a", scaled, nil); err != nil || use.procs != tc.want || use.memMB != int64(tc.want) {
			t.Errorf("%s = %+v %v, want %d", name, use, err, tc.want)
		}
	}
}

func TestMaxProcessesFieldOmitsNullAndRejectsZero(t *testing.T) {
	var omitted struct {
		MaxProcesses maxProcessesField `json:"max_processes"`
	}
	if err := json.Unmarshal([]byte(`{"allow_custom_limits":false}`), &omitted); err != nil {
		t.Fatal(err)
	}
	if omitted.MaxProcesses.set {
		t.Fatal("omitted max_processes must keep the stored value")
	}

	var cleared struct {
		MaxProcesses maxProcessesField `json:"max_processes"`
	}
	if err := json.Unmarshal([]byte(`{"max_processes":null}`), &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.MaxProcesses.set || !cleared.MaxProcesses.unlimited {
		t.Fatal("JSON null must be unlimited")
	}

	var number struct {
		MaxProcesses maxProcessesField `json:"max_processes"`
	}
	if err := json.Unmarshal([]byte(`{"max_processes":50}`), &number); err != nil {
		t.Fatal(err)
	}
	if !number.MaxProcesses.set || number.MaxProcesses.unlimited || number.MaxProcesses.n != 50 {
		t.Fatalf("number field = %+v", number.MaxProcesses)
	}

	var zero struct {
		MaxProcesses maxProcessesField `json:"max_processes"`
	}
	if err := json.Unmarshal([]byte(`{"max_processes":0}`), &zero); err == nil {
		t.Fatal("0 must be rejected")
	}
	if err := json.Unmarshal([]byte(`{"max_processes":-3}`), &zero); err == nil {
		t.Fatal("negative must be rejected")
	}
}
