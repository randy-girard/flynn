package main

import (
	"net/http"
	"testing"
	"time"

	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// CORE-120, seen live: discoverd lists a host for some seconds after it was lost. The job of
// `flynn pg:promote --force` was sent to that host, and the command failed after a minute.
func TestOneOffGoesToAHostThatAnswers(t *testing.T) {
	defer func(d time.Duration) { oneOffHostWait = d }(oneOffHostWait)
	oneOffHostWait = 50 * time.Millisecond
	never := make(chan struct{})
	defer close(never)
	host := func(id string) *tu.FakeHostClient { return tu.NewFakeHostClient(id, false) }
	lost, refuses, up := host("lost"), host("refuses"), host("up")
	lost.OnGetStatus = func() { <-never }
	refuses.Healthy = false

	picked, released := 0, 0
	first := func(hosts []utils.HostClient) (utils.HostClient, func(), error) {
		picked++
		return hosts[0], func() { released++ }, nil
	}
	h, _, err := pickAnswering([]utils.HostClient{lost, refuses, up}, first)
	if err != nil || h.ID() != "up" || picked != 3 || released != 2 {
		t.Fatalf("got %v, %v after %d picks, %d given back", h, err, picked, released)
	}

	hosts := []utils.HostClient{lost, refuses}
	_, _, err = pickAnswering(hosts, first)
	if e, ok := err.(httphelper.JSONError); !ok || e.Code != httphelper.ServiceUnavailableErrorCode || !e.Retry || released != 4 {
		t.Fatalf("no host answers: %v (status %d), %d given back", err, http.StatusServiceUnavailable, released)
	}
	if hosts[0] != utils.HostClient(lost) || hosts[1] != utils.HostClient(refuses) {
		t.Fatal("the list of the caller was changed")
	}
}

// The request itself asks the host: every pick lands on the one that answers.
func TestPickOneOffHostAsksTheHost(t *testing.T) {
	down, up := tu.NewFakeHostClient("down", false), tu.NewFakeHostClient("up", false)
	down.Healthy = false
	c := &controllerAPI{clusterClient: tu.NewFakeClusterWithHosts(map[string]utils.HostClient{"down": down, "up": up})}
	for range 20 {
		h, release, err := c.pickOneOffHost(&ct.App{ID: "app"}, "job")
		if err != nil || h.ID() != "up" {
			t.Fatalf("got %v, %v", h, err)
		}
		release()
	}
}
