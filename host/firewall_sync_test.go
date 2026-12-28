package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/inconshreveable/log15"
	router "github.com/randy-girard/flynn/router/types"
)

type routeLister struct{ marks bool }

func (l *routeLister) MarkUnreadable() { l.marks = true }
func (l *routeLister) RouteList() ([]*router.Route, error) {
	if !l.marks {
		return nil, errors.New("one route cannot be read")
	}
	return []*router.Route{{Type: "tcp", Port: 10001, Unreadable: "cannot decrypt certificates.key"}, {Type: "tcp", Port: 10002}}, nil
}

// CORE-112: the port of a route stays open when its certificate cannot be read, and the new
// ports of the others are opened.
func TestTheRoutePortsWithARouteThatCannotBeRead(t *testing.T) {
	ports, ok := listRoutePorts(log15.New(), &routeLister{})
	if fmt.Sprint(ports) != "[10001 10002]" || !ok {
		t.Errorf("got %v, %v", ports, ok)
	}
}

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
