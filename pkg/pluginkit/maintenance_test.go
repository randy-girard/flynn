package pluginkit

import (
	"reflect"
	"testing"
)

// Characterisation of the copies that were in all six datastore plugins.
func TestMaintenanceAuto(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "no": false, "1": true, "true": true, " YES ": true, "on": true} {
		t.Setenv("MAINTENANCE_AUTO", v)
		if got := MaintenanceAuto(); got != want {
			t.Errorf("MAINTENANCE_AUTO=%q: %v", v, got)
		}
	}
}

func TestParseMaintenanceTargets(t *testing.T) {
	only, all, err := ParseMaintenanceTargets(true, "x")
	if err != nil || !all || only != nil {
		t.Fatalf("--all: %v %v %v", only, all, err)
	}
	if _, all, _ := ParseMaintenanceTargets(false, " ALL "); !all {
		t.Fatal("\"all\" selects everything")
	}
	only, all, err = ParseMaintenanceTargets(false, " a, ,b ,a")
	if err != nil || all || !reflect.DeepEqual(only, map[string]struct{}{"a": {}, "b": {}}) {
		t.Fatalf("list: %v %v %v", only, all, err)
	}
	for _, raw := range []string{"", " , "} {
		if _, _, err := ParseMaintenanceTargets(false, raw); err == nil {
			t.Fatalf("%q: a bare command must not roll every instance", raw)
		}
	}
}

func TestMaintenanceSelectedAndMissing(t *testing.T) {
	if !MaintenanceSelected(nil, "x") {
		t.Fatal("nil filter selects all")
	}
	only := map[string]struct{}{"a": {}, "c": {}, "b": {}}
	if !MaintenanceSelected(only, "", " a ") || MaintenanceSelected(only, "z", "") {
		t.Fatal("selection by any of the names")
	}
	got := MaintenanceMissing(only, map[string]struct{}{"a": {}})
	if !reflect.DeepEqual(got, []string{"b: not a running instance", "c: not a running instance"}) {
		t.Fatalf("%v", got)
	}
	if MaintenanceMissing(nil, nil) != nil {
		t.Fatal("no filter, nothing missing")
	}
}
