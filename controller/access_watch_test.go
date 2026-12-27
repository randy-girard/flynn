package main

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	logaggc "github.com/randy-girard/flynn/logaggregator/client"
	"github.com/randy-girard/flynn/pkg/postgres"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

const (
	testRecheck = 25 * time.Millisecond
	// streamEndTimeout is how long a test waits for a stream to end. It is less
	// than the default accessRecheck, so a test cannot pass by accident.
	streamEndTimeout = 3 * time.Second
)

func (c *controllerAPI) recheckOften() (restore func()) {
	c.accessRecheck.Store(int64(testRecheck))
	return func() { c.accessRecheck.Store(0) }
}

// openStream is one open HTTP stream. ended yields what was read when the
// server closed it.
type openStream struct {
	res   *http.Response
	ended chan string
}

func (s *S) openStream(c *C, auth, path, accept string) *openStream {
	req, err := http.NewRequest(http.MethodGet, s.srv.URL+path, nil)
	c.Assert(err, IsNil)
	req.Header.Set("Authorization", "Bearer "+auth)
	req.Header.Set("Accept", accept)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	c.Assert(res.StatusCode, Equals, http.StatusOK, Commentf(path))
	st := &openStream{res: res, ended: make(chan string, 1)}
	go func() {
		got, _ := io.ReadAll(bufio.NewReader(res.Body))
		st.ended <- string(got)
	}()
	return st
}

func (st *openStream) mustEnd(c *C, what string) string {
	select {
	case got := <-st.ended:
		return got
	case <-time.After(streamEndTimeout):
		c.Fatalf("the stream did not end: %s", what)
	}
	return ""
}

func (st *openStream) mustGoOn(c *C, what string) {
	select {
	case got := <-st.ended:
		c.Fatalf("the stream ended: %s: %q", what, got)
	case <-time.After(20 * testRecheck):
	}
}

// An open event stream ends when its user may not open it any more
// (CORE-48-F1). Before, it went on until the client closed it.
func (s *S) TestEventStreamsEndWithTheAccess(c *C) {
	defer s.api.recheckOften()()
	const sse = "text/event-stream"
	since := "?since=" + time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	other := s.createLoginUser(c, "core48-other@flynn.test", "core48-other", "pw", true)
	otherTok := s.signLogin(c, other.ID, []string{"cluster:admin"})

	for i, tc := range []struct {
		path, accept string
		end          func(u *ct.User)
		reason       string
	}{
		{"/events", sse, func(u *ct.User) { u.Suspended = true; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }, "suspended"},
		{"/events", "*/*", func(u *ct.User) { u.ClusterAdmin = false; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }, "may not read this"},
		{"/sinks" + since, sse, func(u *ct.User) { u.Disabled = true; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }, "suspended"},
		{"/formations" + since, sse, func(u *ct.User) {
			c.Assert(s.api.tenancy.SetAccountSuspended("user:"+u.ID, true), IsNil)
		}, "suspended"},
		{"/volumes" + since, sse, func(u *ct.User) { c.Assert(s.api.tenancy.DeleteUser(u.ID), IsNil) }, "deleted"},
		{"/managed-certificates" + since, sse, func(u *ct.User) {
			c.Assert(s.api.tenancy.UpdateUserRevokingCredentials(u, time.Now().Add(time.Minute)), IsNil)
		}, "password change"},
	} {
		name := "core48-" + string(rune('a'+i))
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", true)
		st := s.openStream(c, s.signLogin(c, u.ID, []string{"cluster:admin"}), tc.path, tc.accept)
		defer st.res.Body.Close()
		unaffected := s.openStream(c, otherTok, tc.path, tc.accept)
		st.mustGoOn(c, tc.path)
		tc.end(u)
		got := st.mustEnd(c, tc.path)
		c.Assert(strings.Contains(got, "event: error") && strings.Contains(got, tc.reason), Equals, true, Commentf("%s: %q", tc.path, got))
		unaffected.mustGoOn(c, tc.path+" of another user")
		unaffected.res.Body.Close()
	}
}

// A followed app log ends when the caller loses the app, in both forms: the
// SSE stream and the plain one of the flynn CLI.
func (s *S) TestFollowedLogEndsWithTheAccess(c *C) {
	defer s.api.recheckOften()()
	owner := s.createLoginUser(c, "core48-owner@flynn.test", "core48-owner", "pw", false)
	app := s.createTestApp(c, &ct.App{Name: "core48-log", OwnerAccount: "user:" + owner.ID})
	subc := make(chan *logaggc.Message)
	defer close(subc)
	s.flac.setSub(app.ID, subc)
	defer s.flac.setSub(app.ID, nil)

	for i, accept := range []string{"text/event-stream", "*/*"} {
		name := "core48-log-" + string(rune('a'+i))
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
		c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "view"), IsNil)
		path := "/apps/" + app.Name + "/log?follow=true"
		st := s.openStream(c, s.signLogin(c, u.ID, nil), path, accept)
		defer st.res.Body.Close()
		pat := s.storePAT(c, u.ID, "user")
		byPAT := s.openStream(c, pat, path, accept)
		defer byPAT.res.Body.Close()
		c.Assert(s.hc.db.Exec(`UPDATE apps SET name = 'core48-renamed' WHERE app_id = $1`, app.ID), IsNil)
		st.mustGoOn(c, accept+" after a rename")
		c.Assert(s.hc.db.Exec(`UPDATE apps SET name = $2 WHERE app_id = $1`, app.ID, app.Name), IsNil)
		byPAT.mustGoOn(c, accept+" with a PAT")

		recs, err := s.api.tenancy.ListPATs(u.ID)
		c.Assert(err, IsNil)
		c.Assert(recs, HasLen, 1)
		c.Assert(s.api.tenancy.RevokePAT(u.ID, recs[0].ID), IsNil)
		byPAT.mustEnd(c, accept+" with a revoked PAT")
		st.mustGoOn(c, accept+" after another credential was revoked")

		c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		st.mustEnd(c, accept+" without the app role")
	}
}

// The cluster key and service tokens speak for no user: nothing is asked
// again for them.
func (s *S) TestStreamsWithoutAUserAreNotWatched(c *C) {
	for _, tok := range []*authorizer.Token{nil, {ClusterKey: true}, {UserID: "x", Scopes: []string{"events:read"}}} {
		c.Assert(s.api.tokenCheck(tok, func(*authorizer.Token) bool { return false }), IsNil)
	}
}

// A database that does not answer says nothing about the caller, so an open
// stream goes on.
func (s *S) TestFailedCheckKeepsTheStream(c *C) {
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest")
	c.Assert(err, IsNil)
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg})
	c.Assert(err, IsNil)
	broken := &controllerAPI{tenancy: data.NewTenancyRepo(postgres.New(pool, nil))}
	u := s.createLoginUser(c, "core48-broken@flynn.test", "core48-broken", "pw", true)
	allowed := true
	check := broken.tokenCheck(&authorizer.Token{UserID: u.ID}, func(tok *authorizer.Token) bool { return allowed && tok.HasClusterAdmin() })
	c.Assert(check(), IsNil)
	allowed = false
	c.Assert(errors.Is(check(), errAccessLost), Equals, true)
	pool.Close()
	c.Assert(check(), IsNil)
}
