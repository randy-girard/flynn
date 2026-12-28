package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// GET /events/:id says the same of an event that is not there, that belongs to no app, to
// a deleted one or to somebody else's (CORE-89).
func (s *S) TestAUserLearnsOfNoOtherEvent(c *C) {
	name := "core89-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	gone := s.createTestApp(c, &ct.App{Name: name + "-g", OwnerAccount: "org:x"})
	other := s.createTestApp(c, &ct.App{Name: name + "-o", OwnerAccount: "org:x"})
	s.addEvent(c, gone.ID, "gone-"+name, ct.EventTypeJob, &ct.Job{})
	s.addEvent(c, other.ID, "other-"+name, ct.EventTypeJob, &ct.Job{})
	s.addEvent(c, "", "none-"+name, ct.EventTypeClusterBackup, map[string]string{})
	c.Assert(s.hc.db.Exec("UPDATE apps SET deleted_at = now() WHERE app_id = $1", gone.ID), IsNil)
	token := s.signLogin(c, u.ID, nil)
	ask := func(object string) string {
		id := int64(1) << 40
		if object != "" {
			c.Assert(s.hc.db.QueryRow("SELECT event_id FROM events WHERE object_id = $1", object).Scan(&id), IsNil)
		}
		code, body := s.scopedStatus(c, http.MethodGet, token, fmt.Sprintf("/events/%d", id), "")
		return fmt.Sprintf("%d %s", code, body)
	}
	want := ask("")
	for _, object := range []string{"other-" + name, "gone-" + name, "none-" + name} {
		c.Check(ask(object), Equals, want, Commentf(object))
	}
	// A list without an app says what is missing.
	_, body := s.scopedStatus(c, http.MethodGet, token, "/events", "")
	c.Check(strings.Contains(body, "app_id is required"), Equals, true, Commentf(body))
}

// The error of the worker has URLs and addresses of the cluster in it.
func (s *S) TestAReleaseDeletionTellsAUserNoFile(c *C) {
	name := "core89-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + u.ID})
	const why = `Delete "http://blobstore.discoverd/tarreceive/apps/x/layers/abc.squashfs": dial tcp 100.100.3.4:80: connect: connection refused`
	s.addEvent(c, app.ID, random.UUID(), ct.EventTypeReleaseDeletion, &ct.ReleaseDeletionEvent{ReleaseDeletion: &ct.ReleaseDeletion{AppID: app.ID}, Error: why})
	path := "/events?object_types=release_deletion&app_id=" + app.ID
	_, body := s.scopedStatus(c, http.MethodGet, s.signLogin(c, u.ID, nil), path, "")
	c.Check(strings.Contains(body, "blobstore") || strings.Contains(body, "100.100"), Equals, false, Commentf(body))
	c.Check(strings.Contains(body, "the release was not deleted"), Equals, true, Commentf(body))
	events, err := s.c.ListEvents(ct.ListEventsOptions{AppID: app.ID, ObjectTypes: []ct.EventType{ct.EventTypeReleaseDeletion}})
	c.Assert(err, IsNil)
	c.Assert(events, HasLen, 1)
	c.Check(strings.Contains(string(events[0].Data), "blobstore.discoverd"), Equals, true) // an operator sees it
}

// One request of a user takes no more than the newest events of the app, and finds them
// without reading those of the others.
func (s *S) TestAUserReadsNoMoreThanTheNewestEvents(c *C) {
	defer func(n int) { maxUserEvents = n }(maxUserEvents)
	maxUserEvents = 3
	name := "core89-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + u.ID})
	for i := 0; i < 5; i++ {
		s.addEvent(c, app.ID, fmt.Sprintf("%s-%d", name, i), ct.EventTypeJob, &ct.Job{UUID: fmt.Sprint(i)})
	}
	token := s.signLogin(c, u.ID, nil)
	list := func(query string) (got []string) {
		code, body := s.scopedStatus(c, http.MethodGet, token, "/events?object_types=job&app_id="+app.ID+query, "")
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
		var events []*ct.Event
		c.Assert(json.Unmarshal([]byte(body), &events), IsNil)
		for _, e := range events {
			got = append(got, strings.TrimPrefix(e.ObjectID, name+"-"))
		}
		return got
	}
	c.Check(list(""), DeepEquals, []string{"4", "3", "2"})
	c.Check(list("&count=0"), DeepEquals, []string{"4", "3", "2"})
	c.Check(list("&count=-1"), DeepEquals, []string{"4", "3", "2"})
	c.Check(list("&count=5"), DeepEquals, []string{"4", "3", "2"})
	c.Check(list("&count=2"), DeepEquals, []string{"4", "3"})
	all, err := s.c.ListEvents(ct.ListEventsOptions{AppID: app.ID, ObjectTypes: []ct.EventType{ct.EventTypeJob}})
	c.Assert(err, IsNil)
	c.Check(all, HasLen, 5) // the cluster key

	// The same for what a stream begins with. A client that comes back after a gap must
	// miss nothing, so there it is an error and not a shorter list.
	replay := func(query, lastID string) string {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.srv.URL+"/events?object_types=job&app_id="+app.ID+query, nil)
		c.Assert(err, IsNil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "text/event-stream")
		if lastID != "" {
			req.Header.Set("Last-Event-Id", lastID)
		}
		res, err := http.DefaultClient.Do(req)
		c.Assert(err, IsNil)
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return string(raw)
	}
	sent := func(body string) (got []string) {
		for i := 0; i < 5; i++ {
			if id := fmt.Sprintf("%s-%d", name, i); strings.Contains(body, id) {
				got = append(got, fmt.Sprint(i))
			}
		}
		return got
	}
	c.Check(sent(replay("&past=true", "")), DeepEquals, []string{"2", "3", "4"})
	c.Check(sent(replay("&past=true&count=1", "")), DeepEquals, []string{"4"})
	id := func(i int) string { return strconv.FormatInt(all[4-i].ID, 10) }
	c.Check(sent(replay("", id(1))), DeepEquals, []string{"2", "3", "4"})
	body := replay("", id(0))
	c.Check(sent(body), HasLen, 0)
	c.Check(strings.Contains(body, "more than 3 events"), Equals, true, Commentf(body))

	rows, err := s.hc.db.Query("SELECT indexdef FROM pg_indexes WHERE tablename = 'events'")
	c.Assert(err, IsNil)
	defer rows.Close()
	found := false
	for rows.Next() {
		var def string
		c.Assert(rows.Scan(&def), IsNil)
		found = found || strings.Contains(def, "(app_id, event_id)")
	}
	c.Check(found, Equals, true, Commentf("no index on the app of an event"))
}
