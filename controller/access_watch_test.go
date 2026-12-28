package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	logaggc "github.com/randy-girard/flynn/logaggregator/client"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
	"google.golang.org/protobuf/types/known/timestamppb"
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

// watchersEnd returns a check that no goroutine of watch is left but those that
// run now: every handler has to stop its own.
func watchersEnd(c *C) func() { return goroutinesEnd(c, "watch") }

// goroutinesEnd is watchersEnd for the goroutines that this method of the
// controllerAPI starts.
func goroutinesEnd(c *C, method string) func() {
	count := func() int {
		buf := make([]byte, 16<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "created by github.com/randy-girard/flynn/controller.(*controllerAPI)."+method+" in ")
	}
	before := count()
	return func() {
		left := 0
		for i := 0; i < 150; i++ {
			if left = count() - before; left <= 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		c.Errorf("%d goroutines of %s are left", left, method)
	}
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
	defer watchersEnd(c)()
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
	defer watchersEnd(c)()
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
		c.Assert(s.api.tokenCheck(tok, false, func(*authorizer.Token) bool { return false }), IsNil)
	}
}

func (s *S) dbConfig(c *C) pgx.ConnConfig {
	cfg, err := pgtestutils.ConnConfigForDatabase("controllertest")
	c.Assert(err, IsNil)
	return cfg
}

// A database that does not answer says nothing about the caller, so an open
// stream goes on.
func (s *S) TestFailedCheckKeepsTheStream(c *C) {
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: s.dbConfig(c)})
	c.Assert(err, IsNil)
	broken := &controllerAPI{tenancy: data.NewTenancyRepo(postgres.New(pool, nil))}
	u := s.createLoginUser(c, "core48-broken@flynn.test", "core48-broken", "pw", true)
	allowed := true
	check := broken.tokenCheck(&authorizer.Token{UserID: u.ID}, false, func(tok *authorizer.Token) bool { return allowed && tok.HasClusterAdmin() })
	c.Assert(check(), IsNil)
	allowed = false
	c.Assert(errors.Is(check(), errAccessLost), Equals, true)
	pool.Close()
	c.Assert(check(), IsNil)
}

// signUntil signs a token of a user that expires at exp.
func (s *S) signUntil(c *C, userID string, exp time.Time, scopes []string, grants ...*api.AppGrant) string {
	tok, err := s.tokenSigner.Sign(&api.AccessToken{
		UserId:     userID,
		IssueTime:  timestamppb.New(exp.Add(-10 * time.Minute)),
		ExpireTime: timestamppb.New(exp),
		Scopes:     scopes,
		AppGrants:  grants,
	})
	c.Assert(err, IsNil)
	return tok
}

// The dashboard signs the roles that it knows into the token of a user. When
// that token has expired, only the roles in the controller keep a stream open:
// before, a collaborator who was removed in the dashboard could follow the log
// for as long as they liked (CORE-48-F1).
func (s *S) TestSignedGrantsEndWithTheToken(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	app := s.createTestApp(c, &ct.App{Name: "core48-signed", OwnerAccount: "org:core48-signed"})
	subc := make(chan *logaggc.Message)
	defer close(subc)
	s.flac.setSub(app.ID, subc)
	defer s.flac.setSub(app.ID, nil)
	path := "/apps/" + app.Name + "/log?follow=true"
	grant := &api.AppGrant{AppId: app.ID, Permissions: []string{"app:logs:read"}}
	const sso = "pXw3kq0Hn8vG1mZt7uYb5cRd2eFa9sLj4oIiQhTgNfM"

	signed := s.createLoginUser(c, "core48-signed@flynn.test", "core48-signed", "pw", false)
	role := s.createLoginUser(c, "core48-role@flynn.test", "core48-role", "pw", false)
	c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, role.ID, "view"), IsNil)
	admin := s.createLoginUser(c, "core48-radmin@flynn.test", "core48-radmin", "pw", true)

	exp := time.Now().Add(2 * time.Second)
	open := func(id string, scopes []string, grants ...*api.AppGrant) *openStream {
		return s.openStream(c, s.signUntil(c, id, exp, scopes, grants...), path, "text/event-stream")
	}
	ends := map[string]*openStream{
		"a role of the dashboard":            open(signed.ID, nil, grant),
		"a user that only the dashboard has": open(sso, nil, grant),
		"an administrator of the dashboard":  open(sso, []string{"cluster:admin"}),
	}
	stays := map[string]*openStream{
		"a role in the controller": open(role.ID, nil, grant),
		"an administrator":         open(admin.ID, []string{"cluster:admin"}),
	}
	for what, st := range ends {
		defer st.res.Body.Close()
		select {
		case got := <-st.ended:
			c.Fatalf("%s: ended before the token did: %q", what, got)
		default:
		}
	}
	for what, st := range ends {
		got := st.mustEnd(c, what)
		c.Check(time.Now().Before(exp), Equals, false, Commentf(what))
		c.Check(strings.Contains(got, "expired"), Equals, true, Commentf("%s: %q", what, got))
	}
	for what, st := range stays {
		defer st.res.Body.Close()
		st.mustGoOn(c, what)
	}
}

func inTime(c *C, what string, d time.Duration, do func()) {
	done := make(chan struct{})
	go func() { defer close(done); do() }()
	select {
	case <-done:
	case <-time.After(d):
		c.Errorf("%s took more than %s", what, d)
	}
}

// Many open streams must not take the connections of the requests: the checks
// of all of them use one, and give up on a query that hangs (CORE-48-F1).
func (s *S) TestAccessChecksLeaveThePoolAlone(c *C) {
	defer s.api.recheckOften()()
	watchersGone := watchersEnd(c)
	defer func(d time.Duration) { accessCheckTimeout = d }(accessCheckTimeout)
	accessCheckTimeout = 300 * time.Millisecond
	u := s.createLoginUser(c, "core48-many@flynn.test", "core48-many", "pw", true)

	list := func() {
		inTime(c, "GET /apps", time.Second, func() {
			code, body := s.domainReq(c, http.MethodGet, authKey, "/apps", "")
			c.Check(code, Equals, http.StatusOK, Commentf("%s", body))
		})
	}
	list()
	var ended atomic.Int32
	var stops []func()
	for i := 0; i < 20; i++ {
		stops = append(stops, s.api.watch(s.api.tokenCheck(&authorizer.Token{UserID: u.ID}, false, func(tok *authorizer.Token) bool {
			return tok.HasClusterAdmin()
		}), func(error) { ended.Add(1) }))
	}
	time.Sleep(10 * testRecheck)
	c.Assert(ended.Load(), Equals, int32(0))

	conn, err := pgx.Connect(s.dbConfig(c))
	c.Assert(err, IsNil)
	defer conn.Close()
	lock, err := conn.Begin()
	c.Assert(err, IsNil)
	defer lock.Rollback()
	_, err = lock.Exec(`LOCK TABLE account_state IN ACCESS EXCLUSIVE MODE`)
	c.Assert(err, IsNil)
	time.Sleep(10 * testRecheck)
	var waiting int
	c.Assert(conn.QueryRow(`SELECT count(*) FROM pg_locks l JOIN pg_class r ON r.oid = l.relation WHERE r.relname = 'account_state' AND NOT l.granted`).Scan(&waiting), IsNil)
	c.Check(waiting <= 1, Equals, true, Commentf("%d checks at once", waiting))
	for i := 0; i < 5; i++ {
		list()
		time.Sleep(testRecheck)
	}
	// More than a check takes: one that gives up says nothing about the user.
	time.Sleep(2 * accessCheckTimeout)
	c.Check(ended.Load(), Equals, int32(0))

	// Nobody waits for a check that hangs.
	inTime(c, "stop", 100*time.Millisecond, func() {
		for _, stop := range stops {
			stop()
		}
	})
	watchersGone() // the lock is still held
}

// When stop returns, end has returned or is never called.
func (s *S) TestStopWaitsForTheEnd(c *C) {
	defer s.api.recheckOften()()
	inEnd, release, checking := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	var ended atomic.Bool
	stop := s.api.watch(func() error { return errAccessLost }, func(error) {
		close(inEnd)
		<-release
		ended.Store(true)
	})
	<-inEnd
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	stop()
	c.Assert(ended.Load(), Equals, true)
	stop()

	answer := make(chan struct{})
	stop = s.api.watch(func() error { checking <- struct{}{}; <-answer; return errAccessLost }, func(error) { c.Error("ended after stop") })
	<-checking
	inTime(c, "stop", time.Second, stop)
	close(answer)
	time.Sleep(4 * testRecheck)
}

// The app of a log may be named by its name, and roles are kept by id. The
// check is about the app whose log is open, whatever has that name now: a
// demoted administrator kept the log of an app that was renamed when they gave
// its name to an app of their own (CORE-48-F1).
func (s *S) TestAccessCheckIsAboutTheOpenApp(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	for i, tc := range []struct {
		what         string
		role, rename bool
		ends         bool
	}{
		{what: "with a role", role: true},
		{what: "with a role on the renamed app", role: true, rename: true},
		{what: "without a role", ends: true},
		{what: "with the name on an own app", rename: true, ends: true},
	} {
		name := fmt.Sprintf("core48-named-%d", i)
		app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:core48-named"})
		subc := make(chan *logaggc.Message)
		defer close(subc)
		s.flac.setSub(app.ID, subc)
		defer s.flac.setSub(app.ID, nil)
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", true)
		if tc.role {
			c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "view"), IsNil)
		}
		// No check before everything has changed.
		s.api.accessRecheck.Store(int64(500 * time.Millisecond))
		st := s.openStream(c, s.signLogin(c, u.ID, []string{"cluster:admin"}), "/apps/"+name+"/log?follow=true", "text/event-stream")
		defer st.res.Body.Close()
		if tc.rename {
			c.Assert(s.hc.db.Exec(`UPDATE apps SET name = $2 WHERE app_id = $1`, app.ID, name+"-old"), IsNil)
			s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + u.ID})
		}
		u.ClusterAdmin = false
		c.Assert(s.api.tenancy.UpdateUser(u), IsNil)
		if tc.ends {
			st.mustEnd(c, tc.what)
			continue
		}
		time.Sleep(600 * time.Millisecond)
		st.mustGoOn(c, tc.what)
	}
}

// stalledClient reads nothing, and is gone after a while.
type stalledClient struct {
	*httptest.ResponseRecorder
	gone chan struct{}
}

func (w stalledClient) Write([]byte) (int, error) {
	<-w.gone
	return 0, errors.New("the client is gone")
}

// The handler of a log ends when its client goes away while a line, or the end
// of the log, waits to be sent. It waited for ever, and its access was checked
// for ever (CORE-48-F1).
func (s *S) TestLogOfAStalledClientEnds(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core48-stalled"})
	for lines := 1; lines <= 4; lines++ {
		logs := make([]logaggc.Message, lines)
		for i := range logs {
			logs[i] = logaggc.Message{Msg: "line", Stream: "stdout"}
		}
		s.flac.setLogs(app.ID, logs)
		end := goroutinesEnd(c, "AppLog")
		ctx := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true})
		ctx = context.WithValue(ctxhelper.NewContextLogger(ctx, logger), "app", app)
		req := httptest.NewRequest(http.MethodGet, "/apps/"+app.ID+"/log", nil)
		req.Header.Set("Accept", "text/event-stream")
		w := stalledClient{httptest.NewRecorder(), make(chan struct{})}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.api.AppLog(ctx, w, req)
		}()
		time.Sleep(100 * time.Millisecond) // everything waits for the client now
		close(w.gone)
		select {
		case <-done:
		case <-time.After(streamEndTimeout):
			c.Errorf("%d lines: the handler did not end", lines)
			continue
		}
		end()
	}
}

// Without a setting an open stream is checked every 15 seconds, as
// docs/content/security.md says.
func (s *S) TestDefaultAccessRecheck(c *C) {
	c.Assert((&controllerAPI{}).recheckEvery(), Equals, 15*time.Second)
	defer s.api.recheckOften()()
	c.Assert(s.api.recheckEvery(), Equals, testRecheck)
}
