package main

import (
	"errors"
	"net/http"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/authorizer"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// When the database gave no answer at the start of a run, the roles that were
// signed into the token counted for good.
func (s *S) TestTheFirstAnswerDecidesWhichAccessCounts(c *C) {
	name := "core93-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw", false)
	app := s.createTestApp(c, &ct.App{Name: name, OwnerAccount: "org:" + name})
	allowed := func(tok *authorizer.Token) bool {
		return routeAllowed(tok, http.MethodPost, "/apps/"+app.ID+"/jobs", func(string) string { return app.ID })
	}
	for _, busy := range []bool{false, true} {
		c.Assert(s.api.tenancy.UpsertAppCollaborator(app.ID, u.ID, "manage"), IsNil)
		signed := &authorizer.Token{UserID: u.ID, IssuedAt: time.Now(), AppGrants: []authorizer.AppGrant{{AppID: app.ID, Permissions: []string{"app:jobs:run"}}}}
		unlock := func() {}
		if busy {
			tx, err := s.hc.db.Begin()
			c.Assert(err, IsNil)
			c.Assert(tx.Exec(`LOCK TABLE account_state IN ACCESS EXCLUSIVE MODE`), IsNil)
			unlock = func() { tx.Rollback() }
		}
		check := s.api.tokenCheck(signed, true, allowed)
		c.Check(check(), IsNil) // no answer ends nothing
		unlock()
		c.Check(check(), IsNil)
		c.Assert(s.api.tenancy.DeleteAppCollaborator(app.ID, u.ID), IsNil)
		c.Check(errors.Is(check(), errAccessLost), Equals, true, Commentf("database busy at the start: %v", busy))
	}
}
