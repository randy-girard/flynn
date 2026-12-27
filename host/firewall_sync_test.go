package main

import (
	"fmt"
	"testing"

	"github.com/inconshreveable/log15"
)

// The jobs of the cluster open the ports of the live TCP routes on the nodes (DATA-77).
// While the controller does not answer they keep the ones that they have.
func TestJobsGetTheRoutePortsOfTheController(t *testing.T) {
	set := "[10000]"
	replace := func(ports []int) error { set = fmt.Sprint(ports); return nil }
	for _, tc := range []struct {
		ports []int
		ok    bool
		want  string
	}{
		{[]int{10001, 10002}, true, "[10001 10002]"},
		{nil, false, "[10001 10002]"},
		{[]int{10002}, true, "[10002]"},
		{nil, true, "[]"}, // the last one is unexposed
	} {
		ports, ok := syncRoutePorts(log15.New(), func(log15.Logger) ([]int, bool) { return tc.ports, tc.ok }, replace)
		if set != tc.want || ok != tc.ok || len(ports) != len(tc.ports) {
			t.Errorf("%+v: set %s, returned %v %v", tc, set, ports, ok)
		}
	}
}
