package main

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	. "github.com/flynn/go-check"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/stream"
)

// fakeEventSource plays one batch of events per StreamEvents call, then
// ends that stream, so the watcher has to reconnect.
type fakeEventSource struct {
	mu      sync.Mutex
	batches [][]*ct.Event
	opts    []ct.StreamEventsOptions
	calls   int
	open    bool // the stream does not end after its batch
	// appLists are the answers of AppList, one after the other. Then it fails.
	appLists []func() ([]*ct.App, error)
}

func (f *fakeEventSource) AppList() ([]*ct.App, error) {
	f.mu.Lock()
	if len(f.appLists) == 0 {
		f.mu.Unlock()
		return nil, errors.New("controller unavailable")
	}
	list := f.appLists[0]
	f.appLists = f.appLists[1:]
	f.mu.Unlock()
	return list()
}

type fakeStream struct{}

func (f *fakeStream) Close() error { return nil }
func (f *fakeStream) Err() error   { return nil }

var _ stream.Stream = (*fakeStream)(nil)

func (f *fakeEventSource) StreamEvents(opts ct.StreamEventsOptions, ch chan *ct.Event) (stream.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.opts = append(f.opts, opts)
	if len(f.batches) == 0 {
		return nil, errors.New("controller unavailable")
	}
	batch := f.batches[0]
	f.batches = f.batches[1:]
	go func() {
		for _, e := range batch {
			ch <- e
		}
		if !f.open {
			close(ch)
		}
	}()
	return &fakeStream{}, nil
}

func deletionEvent(appID, errMsg string) *ct.Event {
	data, _ := json.Marshal(ct.AppDeletionEvent{AppDeletion: &ct.AppDeletion{AppID: appID}, Error: errMsg})
	return &ct.Event{AppID: appID, ObjectID: appID, ObjectType: ct.EventTypeAppDeletion, Data: data}
}

func (s *LogAggregatorTestSuite) TestAppDeletionWatcherDropsBuffers(c *C) {
	aggr := NewAggregator()
	defer aggr.Shutdown()
	for _, id := range []string{"app-1", "app-2", "app-3", "app-keep"} {
		aggr.feed(newMessageForApp(id, "web.1", "line"))
	}

	src := &fakeEventSource{batches: [][]*ct.Event{
		// catch-up of past deletions, then one live deletion
		{deletionEvent("app-1", ""), deletionEvent("app-2", "")},
		// a failed deletion leaves the app (and its logs) in place
		{deletionEvent("app-keep", "route delete failed"), deletionEvent("app-3", "")},
	}}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		watchAppDeletions(aggr, src, stop, time.Millisecond)
		close(done)
	}()

	waitFor(c, func() bool { return aggr.BufferCount() == 1 })
	c.Assert(aggr.Read("app-keep"), HasLen, 1)
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		c.Fatal("watcher did not stop")
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	c.Assert(src.calls >= 2, Equals, true)
	for _, o := range src.opts {
		c.Assert(o.ObjectTypes, DeepEquals, []ct.EventType{ct.EventTypeAppDeletion})
		c.Assert(o.AppID, Equals, "")
		// every (re)connect replays recent deletions so none missed
		// while disconnected (or before this instance started) leak
		c.Assert(o.Past, Equals, true)
		c.Assert(o.Count > 0, Equals, true)
	}
}

func (s *LogAggregatorTestSuite) TestServerWatchesAppDeletions(c *C) {
	src := &fakeEventSource{batches: [][]*ct.Event{{deletionEvent("srv-deleted", "")}}}
	srv := NewServer(ServerConfig{
		SyslogAddr: "127.0.0.1:0",
		ApiAddr:    "127.0.0.1:0",
		APIKeys:    []string{testAPIKey},
		AppEvents:  src,
		BufferTTL:  time.Hour,
	})
	c.Assert(srv.Aggregator.ttl, Equals, time.Hour)
	srv.Aggregator.feed(newMessageForApp("srv-deleted", "web.1", "x"))
	srv.Aggregator.feed(newMessageForApp("srv-kept", "web.1", "y"))
	c.Assert(srv.Start(), IsNil)
	waitFor(c, func() bool { return srv.Aggregator.BufferCount() == 1 })
	c.Assert(srv.Aggregator.Read("srv-kept"), HasLen, 1)

	done := make(chan struct{})
	go func() { srv.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		c.Fatal("shutdown hung")
	}
}

func (s *LogAggregatorTestSuite) TestParseBufferTTL(c *C) {
	c.Assert(parseBufferTTL(""), Equals, DefaultBufferTTL)
	c.Assert(parseBufferTTL("72h"), Equals, 72*time.Hour)
	c.Assert(parseBufferTTL("nonsense"), Equals, DefaultBufferTTL)
	c.Assert(parseBufferTTL("-1h"), Equals, DefaultBufferTTL)
	c.Assert(parseBufferTTL("0s"), Equals, DefaultBufferTTL)
}

// EDGE-88: a new instance gets the rings of apps that were deleted long ago with the snapshot.
// The events do not go back that far.
func (s *LogAggregatorTestSuite) TestConnectDropsAppsTheControllerDoesNotHave(c *C) {
	const (
		known   = "11111111-1111-1111-1111-111111111111"
		gone    = "22222222-2222-2222-2222-222222222222"
		created = "33333333-3333-3333-3333-333333333333"
	)
	aggr := NewAggregator()
	defer aggr.Shutdown()
	lines := func(ids ...string) {
		for _, id := range ids {
			aggr.feed(newMessageForApp(id, "web.1", "line"))
		}
	}
	has := func(id string) bool { return len(aggr.Read(id)) > 0 }
	lines(known, gone, "flynn-host")

	app := []*ct.App{{ID: known}}
	src := &fakeEventSource{batches: [][]*ct.Event{{}}, open: true}
	src.appLists = []func() ([]*ct.App, error){
		func() ([]*ct.App, error) { return nil, errors.New("controller unavailable") },
		// A controller always has apps. This one has just lost its database.
		func() ([]*ct.App, error) { return nil, nil },
		func() ([]*ct.App, error) {
			c.Check(has(gone), Equals, true)
			lines(created) // after the controller made the list
			return app, nil
		},
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		watchAppDeletions(aggr, src, stop, time.Millisecond)
		close(done)
	}()
	for start := time.Now(); has(gone); time.Sleep(time.Millisecond) {
		c.Assert(time.Since(start) < 5*time.Second, Equals, true)
	}
	for _, id := range []string{known, created, "flynn-host"} {
		c.Check(has(id), Equals, true, Commentf(id))
	}
	// If the list was wrong, the app must be able to log again.
	lines(gone)
	c.Check(has(gone), Equals, true)
	close(stop)
	<-done
	src.mu.Lock()
	defer src.mu.Unlock()
	c.Check(src.calls, Equals, 1)
}
