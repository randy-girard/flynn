package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/servicetoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// CORE-78: a token of one app's events can name the user it is for. It was good until it
// expired, whatever became of the user.
func (s *S) TestAnEventsTokenEndsWithItsUser(c *C) {
	defer s.api.recheckOften()()
	defer watchersEnd(c)()
	const read = "events:read"
	for what, tc := range map[string]struct {
		statement string
		want      int
	}{
		"disabled":            {"UPDATE users SET disabled = true WHERE id = $1", http.StatusForbidden},
		"suspended":           {"UPDATE users SET suspended = true WHERE id = $1", http.StatusForbidden},
		"account suspended":   {"INSERT INTO account_state (account, suspended) VALUES ('user:' || $1::text, true)", http.StatusForbidden},
		"password changed":    {"UPDATE users SET tokens_valid_after = now() + interval '1 minute' WHERE id = $1", http.StatusUnauthorized},
		"deleted":             {"DELETE FROM users WHERE id = $1", http.StatusUnauthorized},
		"cluster admin today": {"UPDATE users SET cluster_admin = true WHERE id = $1", http.StatusOK},
	} {
		comment := Commentf(what)
		u := &ct.User{ID: random.UUID(), Handle: "c78-" + random.String(8), Email: random.String(8) + "@flynn.test"}
		c.Assert(s.hc.db.Exec("INSERT INTO users (id, handle, email, password_hash) VALUES ($1, $2, $3, '')", u.ID, u.Handle, u.Email), IsNil)
		app := s.createTestApp(c, &ct.App{Name: "c78-" + random.String(8), OwnerAccount: "user:" + u.ID})
		grant := &api.AppGrant{AppId: app.ID, Permissions: []string{read}}
		ofUser, ofApp := s.signLogin(c, u.ID, []string{read}, grant), s.signLogin(c, "events:"+app.ID, []string{read}, grant)
		path := "/events?app_id=" + app.ID
		ask := func(token, path string) int {
			code, _ := s.scopedStatus(c, http.MethodGet, token, path, "")
			return code
		}
		c.Assert(ask(ofUser, path), Equals, http.StatusOK, comment)
		st := s.openStream(c, ofUser, path, "text/event-stream")
		defer st.res.Body.Close()
		st.mustGoOn(c, what)

		c.Assert(s.hc.db.Exec(tc.statement, u.ID), IsNil)
		c.Assert(ask(ofUser, path), Equals, tc.want, comment)
		c.Assert(ask(ofApp, path), Equals, http.StatusOK, comment)
		if tc.want == http.StatusOK {
			st.mustGoOn(c, what)
		} else {
			st.mustEnd(c, what)
		}
		// It gets nothing else from its user.
		c.Assert(ask(ofUser, "/apps/"+app.ID), Not(Equals), http.StatusOK, comment)
		c.Assert(ask(ofUser, "/cluster/audit"), Not(Equals), http.StatusOK, comment)
	}
}

// CORE-78: the client_id of a password sign-in goes into the tokens, and could be anything.
func (s *S) TestPasswordGrantTakesKnownClientsOnly(c *C) {
	name := "c78-" + random.String(8)
	u := s.createLoginUser(c, name+"@flynn.test", name, "pw-c78", false)
	sign := func(password string, clientID ...string) (int, map[string]interface{}) {
		res, err := http.PostForm(s.srv.URL+"/oauth/token", url.Values{
			"grant_type": {"password"}, "username": {u.Email}, "password": {password}, "client_id": clientID,
		})
		c.Assert(err, IsNil)
		defer res.Body.Close()
		var body map[string]interface{}
		c.Assert(json.NewDecoder(res.Body).Decode(&body), IsNil)
		return res.StatusCode, body
	}
	for _, tc := range []struct {
		ids  []string
		want string
	}{{nil, "flynn-cli"}, {[]string{""}, "flynn-cli"}, {[]string{"flynn-cli"}, "flynn-cli"}, {[]string{"flynn-dashboard"}, "flynn-dashboard"}} {
		code, body := sign("pw-c78", tc.ids...)
		c.Assert(code, Equals, http.StatusOK, Commentf("%q: %v", tc.ids, body))
		signed, err := servicetoken.Inspect(body["access_token"].(string))
		c.Assert(err, IsNil)
		c.Assert(signed.GetClientId(), Equals, tc.want)
		stored, err := s.api.tenancy.GetRefreshToken(body["refresh_token"].(string))
		c.Assert(err, IsNil)
		c.Assert(stored.ClientID, Equals, tc.want)
	}
	// It says nothing about the password, and counts as no attempt to guess one.
	limiter := s.api.loginLimiter
	s.api.loginLimiter = newLoginLimiter(defaultLoginLimits())
	defer func() { s.api.loginLimiter = limiter }()
	for i := 0; i < 2*defaultLoginLimits().pairBurst; i++ {
		for _, password := range []string{"pw-c78", "wrong"} {
			code, body := sign(password, "somebody-else")
			c.Assert(code, Equals, http.StatusBadRequest)
			c.Assert(body["error"], Equals, "invalid_client")
			c.Assert(body["error_description"], Equals, "unknown client_id")
			c.Assert(body["access_token"], IsNil)
		}
	}
	code, _ := sign("pw-c78", "flynn-cli")
	c.Assert(code, Equals, http.StatusOK)

	// A login from before the check goes on.
	_, err := s.api.tenancy.CreateRefreshToken(u.ID, "c78-old-"+name, "somebody-else", time.Now().Add(time.Hour))
	c.Assert(err, IsNil)
	res, err := http.PostForm(s.srv.URL+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"c78-old-" + name}, "client_id": {"somebody-else"}})
	c.Assert(err, IsNil)
	res.Body.Close()
	c.Assert(res.StatusCode, Equals, http.StatusOK)
}
