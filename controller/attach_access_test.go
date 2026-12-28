package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	controller "github.com/randy-girard/flynn/controller/client"
	tu "github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/random"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// attachedJob is a job of a fake host that a user runs attached.
type attachedJob struct {
	host  *tu.FakeHostClient
	conn  net.Conn // the end of flynn-host
	jobID string
	out   *safeBuffer
	ended chan error // what Receive of the client returned
}

type safeBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.String()
}

func outFrame(data string) []byte {
	b := binary.BigEndian.AppendUint32([]byte{host.AttachData, 1}, uint32(len(data)))
	return append(b, data...)
}

// waitingAttachClient is an attach client whose job has not started.
type waitingAttachClient struct {
	rawAttachClient
	wait func() error
}

func (a *waitingAttachClient) Wait() error { return a.wait() }

// runAttached runs a job on app with token, or with the cluster key when that is "". wait is what the client of the host waits for
// before the job runs, or nil.
func (s *S) runAttached(c *C, app *ct.App, token string, wait func(net.Conn) error) *attachedJob {
	run := &attachedJob{host: tu.NewFakeHostClient(fakeHostID(), false), out: &safeBuffer{}, ended: make(chan error, 1)}
	near, far := net.Pipe()
	run.conn = far
	attached := make(chan struct{})
	run.host.SetAttachFunc("*", func(req *host.AttachReq, _ bool) (cluster.AttachClient, error) {
		run.jobID = req.JobID
		close(attached)
		raw := rawAttachClient{rwc: near}
		if wait != nil {
			return &waitingAttachClient{raw, func() error { return wait(near) }}, nil
		}
		return &raw, nil
	})
	s.cc.AddHost(run.host)
	defer s.cc.RemoveHost(run.host.ID())
	release := s.createTestRelease(c, app.ID, &ct.Release{ArtifactIDs: []string{s.createTestArtifact(c, &ct.Artifact{}).ID}})
	client := s.c // the cluster key
	if token != "" {
		var err error
		client, err = controller.NewClientWithToken(s.srv.URL, token)
		c.Assert(err, IsNil)
	}
	go func() {
		rwc, err := client.RunJobAttached(app.ID, &ct.NewJob{ReleaseID: release.ID, Args: []string{"sh"}})
		if err == nil {
			_, err = cluster.NewAttachClient(rwc).Receive(run.out, run.out)
			rwc.Close()
		}
		run.ended <- err
	}()
	select {
	case <-attached:
	case err := <-run.ended:
		c.Fatalf("the job did not start: %v", err)
	case <-time.After(streamEndTimeout):
		c.Fatal("the job did not start")
	}
	return run
}

func (r *attachedJob) mustEnd(c *C, what string) string {
	select {
	case err := <-r.ended:
		c.Assert(err, NotNil, Commentf(what))
		// The caller can hear of it before the job is stopped.
		for end := time.Now().Add(streamEndTimeout); !r.host.IsStopped(r.jobID); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				c.Fatalf("%s: the job goes on", what)
			}
		}
		return err.Error()
	case <-time.After(streamEndTimeout):
		c.Fatalf("the run did not end: %s", what)
	}
	return ""
}

func (r *attachedJob) mustGoOn(c *C, what string) {
	mark := random.String(8)
	_, err := r.conn.Write(outFrame(mark))
	c.Assert(err, IsNil, Commentf(what))
	select {
	case err := <-r.ended:
		c.Fatalf("the run ended: %s: %v", what, err)
	case <-time.After(10 * testRecheck):
	}
	c.Assert(strings.Contains(r.out.String(), mark), Equals, true, Commentf(what))
	c.Assert(r.host.IsStopped(r.jobID), Equals, false, Commentf(what))
}

// CORE-93: a user who lost the access kept the shell that they had open in the app, with its
// env, until they closed it.
func (s *S) TestAnAttachedRunEndsWithTheAccess(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	for what, tc := range map[string]struct {
		admin  bool
		pat    bool
		signed bool // the role is in the token too, as the dashboard signs it
		end    func(app *ct.App, u *ct.User)
		reason string
	}{
		"collaborator removed": {end: func(app *ct.App, u *ct.User) {
			c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		}, reason: "may not"},
		"collaborator with a signed role removed": {signed: true, end: func(app *ct.App, u *ct.User) {
			c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		}, reason: "may not"},
		"a role that runs nothing": {end: func(app *ct.App, u *ct.User) {
			c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "view"), IsNil)
		}, reason: "may not"},
		"user disabled":  {end: func(_ *ct.App, u *ct.User) { u.Disabled = true; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }, reason: "suspended"},
		"user suspended": {end: func(_ *ct.App, u *ct.User) { u.Suspended = true; c.Assert(s.api.tenancy.UpdateUser(u), IsNil) }, reason: "suspended"},
		"user deleted":   {end: func(_ *ct.App, u *ct.User) { c.Assert(s.api.tenancy.DeleteUser(u.ID), IsNil) }, reason: "deleted"},
		"token revoked": {pat: true, end: func(_ *ct.App, u *ct.User) {
			c.Assert(s.hc.db.Exec("DELETE FROM personal_access_tokens WHERE user_id = $1", u.ID), IsNil)
		}, reason: "revoked"},
		"password changed": {end: func(_ *ct.App, u *ct.User) {
			c.Assert(s.api.tenancy.UpdateUserRevokingCredentials(u, time.Now().Add(time.Minute)), IsNil)
		}, reason: "password change"},
		// They are still a collaborator, but the run got what only an administrator gets.
		"administrator demoted": {admin: true, end: func(_ *ct.App, u *ct.User) {
			u.ClusterAdmin = false
			c.Assert(s.api.tenancy.UpdateUser(u), IsNil)
		}, reason: "may not"},
	} {
		name := "core93-" + random.String(8)
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", tc.admin)
		mate := s.createLoginUser(c, name+"-m@flynn.test", name+"-m", "pw", false)
		app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:" + name})
		for _, id := range []string{u.ID, mate.ID} {
			c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, id, "manage"), IsNil)
		}
		token := s.signLogin(c, u.ID, nil)
		if tc.pat {
			token = s.storePAT(c, u.ID, "user")
		}
		if tc.signed {
			token = s.signLogin(c, u.ID, nil, &api.AppGrant{AppId: app.ID, Permissions: []string{"app:jobs:run"}})
		}
		run := s.runAttached(c, app, token, nil)
		other := s.runAttached(c, app, s.signLogin(c, mate.ID, nil), nil)
		cluster := s.runAttached(c, app, "", nil)
		run.mustGoOn(c, what)
		tc.end(app, u)
		reason := run.mustEnd(c, what)
		for _, part := range []string{"your access changed", tc.reason, "the job is stopped"} {
			c.Check(strings.Contains(reason, part), Equals, true, Commentf("%s: %q does not say %q", what, reason, part))
		}
		other.mustGoOn(c, what+": somebody else")
		cluster.mustGoOn(c, what+": the cluster key")
		for _, r := range []*attachedJob{other, cluster} {
			r.conn.Close()
			<-r.ended
		}
	}
}

// A run can take longer than a login token lives. Only a lost access ends it.
func (s *S) TestAnAttachedRunOutlivesItsToken(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	name := "core93-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "user:" + u.ID})
	short := func(userID string, grants ...*api.AppGrant) string {
		now := time.Now()
		tok, err := s.tokenSigner.Sign(&api.AccessToken{UserId: userID, IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(2 * time.Second)), AppGrants: grants})
		c.Assert(err, IsNil)
		return tok
	}
	owner := s.runAttached(c, app, short(u.ID), nil)
	// Somebody who only signs in with SSO has no user here: the token is all there is.
	sso := s.runAttached(c, app, short("q3Jt0s9m1cYb2n8VvQf4xXyZ_-aBcDeFgHiJkLmNoPq", &api.AppGrant{AppId: app.ID, Permissions: []string{"app:jobs:run"}}), nil)
	// A role that only the dashboard knows.
	mate := s.createLoginUser(c, name+"-m@flynn.test", name+"-m", "pw", false)
	role := s.runAttached(c, app, short(mate.ID, &api.AppGrant{AppId: app.ID, Permissions: []string{"app:jobs:run"}}), nil)
	time.Sleep(2500 * time.Millisecond)
	owner.mustGoOn(c, "the owner")
	sso.mustGoOn(c, "SSO only")
	role.mustGoOn(c, "a role of the dashboard")
	// The check goes on after that.
	for _, user := range []*ct.User{u, mate} {
		user.Disabled = true
		c.Assert(s.api.tenancy.UpdateUser(user), IsNil)
	}
	owner.mustEnd(c, "user disabled after the token expired")
	role.mustEnd(c, "user with a role of the dashboard disabled")
	sso.mustGoOn(c, "SSO only, again")
	sso.conn.Close()
	<-sso.ended
}

// The reason comes between two frames, also when the output never pauses, and a frame that
// the host does not finish holds nothing up.
func (s *S) TestTheReasonComesAfterAWholeFrame(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	defer func(d time.Duration) { attachEndGrace = d }(attachEndGrace)
	attachEndGrace = 300 * time.Millisecond
	setup := func() (*attachedJob, func()) {
		name := "core93-" + random.String(8)
		u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
		app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:" + name})
		c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "manage"), IsNil)
		return s.runAttached(c, app, s.signLogin(c, u.ID, nil), nil), func() { c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil) }
	}

	run, remove := setup()
	go func() {
		for {
			if _, err := run.conn.Write(outFrame(strings.Repeat("y", 5000))); err != nil {
				return
			}
		}
	}()
	remove()
	c.Assert(strings.Contains(run.mustEnd(c, "output without a pause"), "your access changed"), Equals, true)
	c.Assert(strings.Trim(run.out.String(), "y"), Equals, "")
	c.Assert(len(run.out.String())%5000, Equals, 0)

	run, remove = setup()
	_, err := run.conn.Write(outFrame("whole")[:8]) // "wh"
	c.Assert(err, IsNil)
	remove()
	for i := 0; i < 100 && !run.host.IsStopped(run.jobID); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	c.Assert(run.host.IsStopped(run.jobID), Equals, true)
	_, err = run.conn.Write([]byte("ole"))
	c.Assert(err, IsNil)
	c.Assert(strings.Contains(run.mustEnd(c, "in the middle of a frame"), "your access changed"), Equals, true)
	c.Assert(run.out.String(), Equals, "whole")

	run, remove = setup()
	_, err = run.conn.Write(outFrame("whole")[:8])
	c.Assert(err, IsNil)
	remove()
	run.mustEnd(c, "a frame without an end")
}

// The access can go while the job still waits for its start.
func (s *S) TestARunThatHasNotStartedEndsWithTheAccess(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	name := "core93-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:" + name})
	c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "manage"), IsNil)
	run := s.runAttached(c, app, s.signLogin(c, u.ID, nil), func(conn net.Conn) error {
		c.Check(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		_, err := conn.Read(make([]byte, 1)) // until somebody closes it
		return err
	})
	reason := run.mustEnd(c, "before the start")
	c.Assert(strings.Contains(reason, "your access changed"), Equals, true, Commentf(reason))
}

// What a job says at its end still arrives.
func (s *S) TestAnAttachedRunKeepsItsExitStatus(c *C) {
	defer watchersEnd(c)()
	app := s.createTestApp(c, &ct.App{Name: "core93-" + random.String(8)})
	run := s.runAttached(c, app, "", nil)
	_, err := run.conn.Write(outFrame("bye"))
	c.Assert(err, IsNil)
	_, err = run.conn.Write(outFrame("")) // the end of stdout
	c.Assert(err, IsNil)
	_, err = run.conn.Write([]byte{host.AttachExit, 0, 0, 0, 7})
	c.Assert(err, IsNil)
	run.conn.Close()
	select {
	case err := <-run.ended:
		c.Assert(err, IsNil)
	case <-time.After(streamEndTimeout):
		c.Fatal("no end")
	}
	c.Assert(run.out.String(), Equals, "bye")
}

// endedJob is a job that takes no more input: flynn-host has closed the connection, and what
// the job said before is still on its way.
type endedJob struct {
	refused chan struct{}
	said    io.Reader
}

func (j *endedJob) Write([]byte) (int, error) {
	close(j.refused)
	return 0, io.ErrClosedPipe
}

func (j *endedJob) Read(p []byte) (int, error) {
	<-j.refused
	time.Sleep(50 * time.Millisecond)
	return j.said.Read(p)
}

// A caller who still sends input when the job ends gets the last output and the exit status.
func (s *S) TestAnAttachedRunEndsWithItsStatusWhileInputComes(c *C) {
	job := &endedJob{refused: make(chan struct{}), said: bytes.NewReader(append(outFrame("bye"), host.AttachExit, 0, 0, 0, 7))}
	stream := &attachStream{client: tu.NewFakeHostClient(fakeHostID(), false), jobID: "job", conn: io.NopCloser(nil), lost: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { stream.serve(w, job) }))
	defer srv.Close()
	conn, err := (&httpclient.Client{URL: srv.URL, HTTP: srv.Client()}).Hijack("POST", "/", nil, nil)
	c.Assert(err, IsNil)
	defer conn.Close()
	_, err = conn.Write([]byte("input"))
	c.Assert(err, IsNil)
	out := &safeBuffer{}
	status, err := cluster.NewAttachClient(conn).Receive(out, out)
	c.Assert(err, IsNil)
	c.Assert(status, Equals, 7)
	c.Assert(out.String(), Equals, "bye")
}
