package main

import (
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
		return app, s.api.prepareNewApp(context.WithValue(context.Background(), authz.TokenContextKey, tok), app)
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
	c.Assert(s.api.prepareNewApp(context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{ClusterKey: true}), app), IsNil)
	c.Assert(app.OwnerAccount, Equals, "user:"+u.ID)
	c.Assert(app.CreatedBy, Equals, "")
	const sso = "pXw3kq0Hn8vG1mZt7uYb5cRd2eFa9sLj4oIiQhTgNfM"
	app, err = prepare(&authorizer.Token{UserID: sso}, "")
	c.Assert(err, IsNil)
	c.Assert(app.OwnerAccount, Equals, "user:"+sso)
}
