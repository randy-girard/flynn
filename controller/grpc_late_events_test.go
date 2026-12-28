package main

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// EDGE-148: the listener can be behind when a stream opens. What is stored by then is in the
// list, so it is not sent as new. But ids are given before the commit: a change that is
// committed after the stream opened can have a lower id than one from before, and it has to
// arrive. EDGE-101 is the same for the event stream of the REST API.
func (s *GRPCSuite) TestStreamsSendWhatWasNotThereYet(c *C) {
	// This listener does not listen: the test says when a notification comes.
	listener := data.NewEventListener(s.api.eventRepo)
	swap := func(l *data.EventListener) (old *data.EventListener) {
		s.api.eventListenerMtx.Lock()
		defer s.api.eventListenerMtx.Unlock()
		old, s.api.eventListener = s.api.eventListener, l
		return old
	}
	old := swap(listener)
	defer func() {
		swap(old)
		listener.CloseWithError(nil)
	}()

	app := s.createTestApp(c, &api.App{DisplayName: "late-" + random.String(8)})
	release := s.createTestRelease(c, app.Name, &api.Release{})
	deployment := s.createTestDeployment(c, release.Name)
	appID, releaseID := api.ParseIDFromName(app.Name, "apps"), api.ParseIDFromName(release.Name, "releases")
	deploymentID := api.ParseIDFromName(deployment.Name, "deployments")
	last := func(name string) string { return name[strings.LastIndex(name, "/")+1:] }

	for _, t := range []struct {
		typ     ct.EventType
		payload func(id string) interface{}
		// open returns a function that waits for the next message and names what is in it
		open func(ctx context.Context) func() ([]string, error)
	}{
		{ct.EventTypeScaleRequest, func(id string) interface{} {
			return &ct.ScaleRequest{ID: id, AppID: appID, ReleaseID: releaseID, State: ct.ScaleRequestStatePending}
		}, func(ctx context.Context) func() ([]string, error) {
			stream, err := s.grpc.StreamScales(ctx, &api.StreamScalesRequest{StreamCreates: true})
			c.Assert(err, IsNil)
			return func() (ids []string, err error) {
				res, err := stream.Recv()
				for _, x := range res.GetScaleRequests() {
					ids = append(ids, last(x.Name))
				}
				return ids, err
			}
		}},
		{ct.EventTypeRelease, func(id string) interface{} {
			return &ct.Release{ID: id, AppID: appID}
		}, func(ctx context.Context) func() ([]string, error) {
			stream, err := s.grpc.StreamReleases(ctx, &api.StreamReleasesRequest{StreamCreates: true})
			c.Assert(err, IsNil)
			return func() (ids []string, err error) {
				res, err := stream.Recv()
				for _, x := range res.GetReleases() {
					ids = append(ids, last(x.Name))
				}
				return ids, err
			}
		}},
		{ct.EventTypeApp, func(id string) interface{} {
			return &ct.App{ID: id, Name: id}
		}, func(ctx context.Context) func() ([]string, error) {
			stream, err := s.grpc.StreamApps(ctx, &api.StreamAppsRequest{StreamCreates: true})
			c.Assert(err, IsNil)
			return func() (ids []string, err error) {
				res, err := stream.Recv()
				for _, x := range res.GetApps() {
					ids = append(ids, last(x.Name))
				}
				return ids, err
			}
		}},
		// the stream reads the deployment again, so the status tells the events apart
		{ct.EventTypeDeployment, func(id string) interface{} {
			return &ct.DeploymentEvent{AppID: appID, DeploymentID: deploymentID, ReleaseID: releaseID, Status: map[string]string{
				"older": "pending", "before": "running", "slow": "failed", "after": "complete"}[id]}
		}, func(ctx context.Context) func() ([]string, error) {
			stream, err := s.grpc.StreamDeployments(ctx, &api.StreamDeploymentsRequest{StreamCreates: true})
			c.Assert(err, IsNil)
			return func() (ids []string, err error) {
				res, err := stream.Recv()
				for _, x := range res.GetDeployments() {
					ids = append(ids, map[api.DeploymentStatus]string{
						api.DeploymentStatus_PENDING: "older", api.DeploymentStatus_RUNNING: "before",
						api.DeploymentStatus_FAILED: "slow", api.DeploymentStatus_COMPLETE: "after"}[x.Status])
				}
				return ids, err
			}
		}},
	} {
		add := func(db eventDB, id string) *ct.Event {
			e := &ct.Event{AppID: appID, ObjectID: id, ObjectType: t.typ, Op: ct.EventOpCreate}
			if t.typ == ct.EventTypeDeployment {
				e.ObjectID = deploymentID
			}
			c.Assert(data.CreateEvent(db, e, t.payload(id)), IsNil)
			c.Assert(db.QueryRow("SELECT max(event_id) FROM events").Scan(&e.ID), IsNil)
			var err error
			e.Data, err = json.Marshal(t.payload(id))
			c.Assert(err, IsNil)
			return e
		}
		older := add(s.db, "older")
		tx, err := s.db.Begin()
		c.Assert(err, IsNil)
		slow := add(tx, "slow")
		before := add(s.db, "before")
		c.Assert(older.ID < slow.ID && slow.ID < before.ID, Equals, true)

		ctx, cancel := context.WithTimeout(context.Background(), grpcStreamTestTimeout)
		recv := t.open(ctx)
		_, err = recv() // the list
		c.Assert(err, IsNil)

		c.Assert(tx.Commit(), IsNil)
		for _, e := range []*ct.Event{older, before, slow, add(s.db, "after")} {
			listener.Notify(e)
		}
		var got []string
		for len(got) == 0 || got[len(got)-1] != "after" {
			ids, err := recv()
			if err != nil {
				c.Errorf("%s: %s", t.typ, err)
				break
			}
			got = append(got, ids...)
		}
		c.Check(got, DeepEquals, []string{"slow", "after"}, Commentf("%s", t.typ))
		cancel()
	}
}
