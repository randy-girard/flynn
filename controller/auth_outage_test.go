package main

import (
	"net/http"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/pkg/random"
)

// CORE-77: gitreceive, the CLI and the dashboard take 401 as "this credential is not valid
// any more". The controller also said that when only its database did not answer.
func (s *S) TestAnOutageOfTheDatabaseIsNoRefusedCredential(c *C) {
	tag := random.String(6)
	u := s.createLoginUser(c, "outage-"+tag+"@flynn.test", "outage-"+tag, "pw-outage-"+tag, false)
	login := s.signUser(c, u.ID, nil)
	pat := s.storePAT(c, u.ID, "user")

	cs := s.newCountingServer(c, 2)
	defer cs.close()
	ask := func(credential string) int {
		code, _, _ := cs.do(c, http.MethodGet, "/whoami/grants", credential, "")
		return code
	}
	c.Assert(ask(login), Equals, http.StatusOK)
	c.Assert(ask(pat), Equals, http.StatusOK)
	cs.pool.Close()
	c.Assert(ask(login), Equals, http.StatusServiceUnavailable)
	c.Assert(ask(pat), Equals, http.StatusServiceUnavailable)
	c.Assert(ask("nonsense"), Equals, http.StatusUnauthorized)
}
