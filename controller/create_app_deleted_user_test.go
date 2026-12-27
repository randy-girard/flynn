package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"golang.org/x/net/context"
)

// A user who is deleted after their token was checked gets no app: it would
// belong to nobody (CORE-51-F2).
func (s *S) TestCreateAppOfAUserDeletedMeanwhile(c *C) {
	prepare := func(tok *authorizer.Token, owner string) (*ct.App, error) {
		app := &ct.App{Name: "core51-f2-" + random.String(8), OwnerAccount: owner}
		_, err := s.api.prepareNewApp(context.WithValue(context.Background(), authz.TokenContextKey, tok), app)
		return app, err
	}
	u := s.createLoginUser(c, "core51f2@flynn.test", "core51f2", "pw", false)
	app, err := prepare(&authorizer.Token{UserID: u.ID}, "")
	c.Assert(err, IsNil)
	c.Assert(app.OwnerAccount, Equals, "user:"+u.ID)
	c.Assert(app.CreatedBy, Equals, u.ID)

	c.Assert(s.api.tenancy.DeleteUser(u.ID), IsNil)
	refused := httphelper.JSONError{Code: httphelper.UnauthorizedErrorCode, Message: errUserDeleted.Error()}
	for _, owner := range []string{"", "user:" + u.ID, "org:x"} {
		_, err = prepare(&authorizer.Token{UserID: u.ID}, owner)
		c.Assert(err, DeepEquals, refused, Commentf("owner %q", owner))
	}
	_, err = prepare(&authorizer.Token{UserID: u.ID, Scopes: []string{"cluster:admin"}}, "")
	c.Assert(err, DeepEquals, refused)

	// The cluster key may name them, and a dashboard user has no row.
	app = &ct.App{Name: "core51-f2-key", OwnerAccount: "user:" + u.ID, CreatedBy: u.ID}
	_, err = s.api.prepareNewApp(context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true}), app)
	c.Assert(err, IsNil)
	c.Assert(app.OwnerAccount, Equals, "user:"+u.ID)
	c.Assert(app.CreatedBy, Equals, "")
	const sso = "pXw3kq0Hn8vG1mZt7uYb5cRd2eFa9sLj4oIiQhTgNfM"
	app, err = prepare(&authorizer.Token{UserID: sso}, "")
	c.Assert(err, IsNil)
	c.Assert(app.OwnerAccount, Equals, "user:"+sso)
}

// whileWaiting sends a POST that stops at its quota check, the last thing
// before the app is written, runs meanwhile, and returns the answer.
func (s *S) whileWaiting(c *C, auth, path, body string, meanwhile func()) (int, string) {
	tx, err := s.hc.db.Begin()
	c.Assert(err, IsNil)
	defer tx.Rollback()
	c.Assert(tx.Exec(`LOCK TABLE account_quotas IN ACCESS EXCLUSIVE MODE`), IsNil)
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	go func() {
		code, got := s.domainCall(c, auth, path, body)
		done <- answer{code, string(got)}
	}()
	waiting := 0
	for i := 0; i < 500 && waiting == 0 && len(done) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		c.Assert(s.hc.db.QueryRow(`SELECT count(*) FROM pg_locks l JOIN pg_class r ON r.oid = l.relation WHERE r.relname = 'account_quotas' AND NOT l.granted`).Scan(&waiting), IsNil)
	}
	if waiting == 0 {
		got := <-done
		c.Fatalf("the request did not wait: %d %s", got.code, got.body)
	}
	meanwhile()
	c.Assert(tx.Rollback(), IsNil)
	select {
	case got := <-done:
		return got.code, got.body
	case <-time.After(20 * time.Second):
		c.Fatal("no answer")
	}
	return 0, ""
}

// The delete of a user may finish between the check of a new app, or of a
// transfer, and its write. Before, that left an app to nobody, or answered 500
// to the user (CORE-51-F2).
func (s *S) TestNoAppForAUserDeletedBeforeTheWrite(c *C) {
	for i, tc := range []struct {
		what string
		// body is the request; USER is the user that is deleted.
		body     string
		auth     func(u *ct.User) string
		transfer bool
		code     int
		says     string
	}{
		{what: "the cluster key names the owner", body: `"owner_account":"user:USER"`, code: 400, says: "owner_account"},
		{what: "the cluster key names the creator", body: `"owner_account":"org:c51f2","created_by":"USER"`, code: 400, says: "created_by"},
		{what: "an admin collaborator", body: `"owner_account":"user:USER"`, code: 400, says: "owner_account", auth: func(u *ct.User) string {
			friend := core30User(c, s, "friend")
			c.Assert(s.api.tenancy.UpsertAccountCollaborator("user:"+u.ID, friend.ID, "admin"), IsNil)
			return s.signUser(c, friend.ID, nil)
		}},
		{what: "the user", body: ``, code: 401, says: "deleted", auth: func(u *ct.User) string { return s.signUser(c, u.ID, nil) }},
		{what: "the user, in an organization", body: `"owner_account":"org:c51f2"`, code: 401, says: "deleted", auth: func(u *ct.User) string {
			c.Assert(s.api.tenancy.PutMembership(ct.Membership{UserID: u.ID, Subject: "org:c51f2", Role: "admin"}), IsNil)
			return s.signUser(c, u.ID, nil)
		}},
		{what: "a transfer by the cluster key", transfer: true, body: `"owner_account":"user:USER"`, code: 400, says: "owner_account"},
		{what: "a transfer by the user", transfer: true, body: `"owner_account":"user:USER"`, code: 401, says: "deleted", auth: func(u *ct.User) string {
			c.Assert(s.api.tenancy.PutMembership(ct.Membership{UserID: u.ID, Subject: "org:c51f2", Role: "owner"}), IsNil)
			return s.signUser(c, u.ID, nil)
		}},
	} {
		u := core30User(c, s, "gone")
		auth := authKey
		if tc.auth != nil {
			auth = tc.auth(u)
		}
		name := fmt.Sprintf("c51f2-%d-%s", i, core20Suffix())
		path, fields := "/apps", []string{fmt.Sprintf(`"name":%q`, name)}
		if tc.transfer {
			path = "/apps/" + s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:c51f2"}).ID + "/transfer"
			fields = nil
		}
		if tc.body != "" {
			fields = append(fields, strings.ReplaceAll(tc.body, "USER", u.ID))
		}
		body := "{" + strings.Join(fields, ",") + "}"
		code, got := s.whileWaiting(c, auth, path, body, func() {
			code, body := s.deleteUserStatus(c, u.ID)
			c.Assert(code, Equals, http.StatusOK, Commentf("%s: %s", tc.what, body))
		})
		c.Check(code, Equals, tc.code, Commentf("%s: %s", tc.what, got))
		c.Check(strings.Contains(got, tc.says), Equals, true, Commentf("%s: %s", tc.what, got))
		var apps int
		c.Assert(s.hc.db.QueryRow(`SELECT count(*) FROM apps WHERE name = $1 AND owner_account IS DISTINCT FROM 'org:c51f2'`, name).Scan(&apps), IsNil)
		c.Check(apps, Equals, 0, Commentf(tc.what))

		// The same request after the delete.
		if tc.auth == nil && !tc.transfer {
			continue // the cluster key may name any owner of a new app
		}
		code, later := s.domainCall(c, auth, path, body)
		c.Check(code, Equals, tc.code, Commentf("%s, later: %s", tc.what, later))
	}
}
