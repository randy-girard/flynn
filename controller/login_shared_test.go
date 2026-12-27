package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/tenancy"
)

// otherController is another web process of the controller: the same database,
// its own memory.
func (s *S) otherController() (string, func()) {
	handler, _, _ := appHandler(s.hc)
	srv := httptest.NewServer(handler)
	return srv.URL, srv.Close
}

// passLoginTime makes every recorded failure this many seconds older.
func (s *S) passLoginTime(c *C, seconds float64) {
	c.Assert(s.hc.db.Exec(`UPDATE login_limits SET until = until - $1 * interval '1 second'`, seconds), IsNil)
}

// The controller runs as several processes, and restarts. Each used to count
// the failed sign-ins on its own (CORE-31-F1).
func (s *S) TestLoginLimitsAreSharedAndSurviveARestart(c *C) {
	const right, wrong = "core31f1-right", "wrong"
	const owner, victim = "core31f1-a@example.com", "core31f1-b@example.com"
	s.createLoginUser(c, owner, "core31f1-a", right, false)
	s.createLoginUser(c, victim, "core31f1-b", right, false)
	lim := defaultLoginLimits()
	other, done := s.otherController()
	defer done()
	web := []string{s.srv.URL, other}
	grant := func(srv, ip, email, pw string) int {
		code, _, _ := passwordGrantStatus(c, srv, ip, email, pw)
		return code
	}
	var stop []func()
	defer func() {
		for _, f := range stop {
			f()
		}
	}()
	restarted := func() string {
		srv, done := s.otherController()
		stop = append(stop, done)
		return srv
	}

	// One account from one address: five in all, not five for each process.
	for i := 0; i < lim.pairBurst; i++ {
		c.Assert(grant(web[i%2], "198.51.100.1", owner, wrong), Equals, http.StatusUnauthorized, Commentf("attempt %d", i+1))
	}
	for i, srv := range append(web, restarted()) {
		code, hdr, body := passwordGrantStatus(c, srv, "198.51.100.1", owner, right)
		c.Assert(code, Equals, http.StatusTooManyRequests, Commentf("process %d: %v", i, body["error"]))
		retry, err := strconv.Atoi(hdr.Get("Retry-After"))
		c.Assert(err, IsNil)
		c.Assert(retry > 50 && retry <= 60, Equals, true, Commentf("process %d: Retry-After %d", i, retry))
	}
	c.Assert(s.authorizeLoginStatus(c, "198.51.100.1", owner, right), Equals, http.StatusTooManyRequests)
	// It is a backoff: after a minute there is one more attempt, for all.
	fresh := restarted()
	s.passLoginTime(c, 60)
	c.Assert(grant(fresh, "198.51.100.1", owner, wrong), Equals, http.StatusUnauthorized)
	c.Assert(grant(restarted(), "198.51.100.1", owner, right), Equals, http.StatusTooManyRequests)

	// One account from many addresses. The address where its owner signed in
	// on one process is known to the others.
	c.Assert(grant(web[0], "203.0.113.7", victim, right), Equals, http.StatusOK)
	for i := 0; i < lim.accountBurst; i++ {
		c.Assert(grant(web[i%2], fmt.Sprintf("10.31.1.%d", i+1), victim, wrong), Equals, http.StatusUnauthorized, Commentf("address %d", i+1))
	}
	for i, srv := range append(web, restarted()) {
		c.Assert(grant(srv, fmt.Sprintf("10.31.2.%d", i+1), victim, right), Equals, http.StatusTooManyRequests, Commentf("process %d", i))
		c.Assert(grant(srv, "203.0.113.7", victim, right), Equals, http.StatusOK, Commentf("process %d", i))
	}

	// One address, many accounts.
	for i := 0; i < lim.ipBurst; i++ {
		c.Assert(grant(web[i%2], "198.51.100.31", fmt.Sprintf("core31f1-s%d@example.com", i), wrong), Equals, http.StatusUnauthorized, Commentf("account %d", i+1))
	}
	for i, srv := range append(web, restarted()) {
		c.Assert(grant(srv, "198.51.100.31", owner, right), Equals, http.StatusTooManyRequests, Commentf("process %d", i))
	}
}

// An address that is not known gets a part of the account's budget from all processes
// together, and the owner gets in from another new address (CORE-82).
func (s *S) TestOneAddressGetsAPartOfTheAccountBudget(c *C) {
	const right, email = "core82-right", "core82@example.com"
	s.createLoginUser(c, email, "core82", right, false)
	lim := defaultLoginLimits()
	other, done := s.otherController()
	defer done()
	web := []string{s.srv.URL, other}
	for i := 0; i < lim.unknownBurst; i++ {
		if i >= lim.pairBurst {
			s.passLoginTime(c, lim.pairEvery.Seconds())
		}
		code, _, _ := passwordGrantStatus(c, web[i%2], "198.51.100.82", email, "wrong")
		c.Assert(code, Equals, http.StatusUnauthorized, Commentf("attempt %d", i+1))
	}
	s.passLoginTime(c, lim.pairEvery.Seconds())
	fresh, done := s.otherController()
	defer done()
	code, hdr, _ := passwordGrantStatus(c, fresh, "198.51.100.82", email, right)
	c.Assert(code, Equals, http.StatusTooManyRequests)
	retry, err := strconv.Atoi(hdr.Get("Retry-After"))
	c.Assert(err, IsNil)
	c.Assert(retry > 240 && retry <= 300, Equals, true, Commentf("Retry-After %d", retry))
	for i, srv := range append(web, fresh) {
		code, _, _ := passwordGrantStatus(c, srv, fmt.Sprintf("203.0.113.%d", i+1), email, right)
		c.Assert(code, Equals, http.StatusOK, Commentf("process %d", i))
	}
}

// Only failures count, and the table says nothing of who tried to sign in.
func (s *S) TestLoginLimitsRecordOnlyFailures(c *C) {
	const right, email = "core31f1-right", "core31f1-c@example.com"
	s.createLoginUser(c, email, "core31f1-c", right, false)
	rows := func() (out []string) {
		res, err := s.hc.db.Query(`SELECT key || ' ' || until::text || ' ' || xmin::text FROM login_limits ORDER BY key`)
		c.Assert(err, IsNil)
		defer res.Close()
		for res.Next() {
			var row string
			c.Assert(res.Scan(&row), IsNil)
			out = append(out, row)
		}
		c.Assert(res.Err(), IsNil)
		return out
	}
	for i := 0; i < 3*defaultLoginLimits().pairBurst; i++ {
		code, _, _ := passwordGrantStatus(c, s.srv.URL, "198.51.100.40", email, right)
		c.Assert(code, Equals, http.StatusOK)
	}
	first := rows()
	c.Assert(first, HasLen, 1) // the address is known
	code, _, _ := passwordGrantStatus(c, s.srv.URL, "198.51.100.40", email, right)
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(rows(), DeepEquals, first)

	code, _, _ = passwordGrantStatus(c, s.srv.URL, "198.51.100.41", email, "wrong")
	c.Assert(code, Equals, http.StatusUnauthorized)
	all := rows()
	c.Assert(all, HasLen, 5)
	for _, row := range all {
		c.Assert(row, Matches, `[0-9a-f]{64} .*`)
	}
	// Whoever has the table alone cannot try out emails: a hash needs the key.
	keys := strings.Join(all, "\n")
	plain := sha256.Sum256([]byte(loginAccountKey(email)))
	c.Assert(strings.Contains(keys, hex.EncodeToString(plain[:])), Equals, false)
	c.Assert(strings.Contains(keys, loginKey([]byte("another key"), loginAccountKey(email))), Equals, false)
	c.Assert(strings.Contains(keys, loginKey([]byte(authKey), loginAccountKey(email))), Equals, true)
}

// Attempts that several processes check at the same moment all pass and all
// fail. The owner then waits for one refill, not for all of them.
func (s *S) TestLoginFailuresAtOnceAreNoLock(c *C) {
	const account = "core31f1-e@example.com"
	lim := defaultLoginLimits()
	process := func() *loginLimiter {
		return newSharedLoginLimiter(lim, s.hc)
	}
	var attempts []loginReservation
	for i, l := range []*loginLimiter{process(), process(), process()} {
		for j := 0; j < lim.accountBurst; j++ {
			r, _, ok := l.reserve(account, fmt.Sprintf("10.32.%d.%d", i, j+1))
			c.Assert(ok, Equals, true)
			attempts = append(attempts, r)
		}
	}
	for _, r := range attempts {
		r.failure()
	}
	_, retry, ok := process().reserve(account, "10.33.0.1")
	c.Assert(ok, Equals, false)
	c.Assert(retry <= lim.accountEvery, Equals, true, Commentf("wait %s", retry))
	s.passLoginTime(c, lim.accountEvery.Seconds())
	_, retry, ok = process().reserve(account, "10.33.0.1")
	c.Assert(ok, Equals, true, Commentf("wait %s", retry))
}

// A login name that Postgres cannot store is no user. It is counted like any
// other, and not answered as if the database were down.
func (s *S) TestLoginNamesThatAreNoText(c *C) {
	for i, email := range []string{"core31f1\x00@example.com", "core31f1\xff@example.com"} {
		grantIP, formIP := fmt.Sprintf("198.51.101.%d", i), fmt.Sprintf("198.51.102.%d", i)
		for j := 0; j < defaultLoginLimits().pairBurst; j++ {
			code, _, _ := passwordGrantStatus(c, s.srv.URL, grantIP, email, "wrong")
			c.Assert(code, Equals, http.StatusUnauthorized, Commentf("%q", email))
			c.Assert(s.authorizeLoginStatus(c, formIP, email, "wrong"), Equals, http.StatusUnauthorized, Commentf("%q", email))
		}
		code, _, _ := passwordGrantStatus(c, s.srv.URL, grantIP, email, "wrong")
		c.Assert(code, Equals, http.StatusTooManyRequests, Commentf("%q", email))
		c.Assert(s.authorizeLoginStatus(c, formIP, email, "wrong"), Equals, http.StatusTooManyRequests, Commentf("%q", email))
	}
}

// The time of an answer does not tell whether a user exists, is suspended or
// has a password.
func (s *S) TestLoginTimeDoesNotTellWhoExists(c *C) {
	s.createLoginUser(c, "core31f1-t@example.com", "core31f1-t", "right", false)
	off := s.createLoginUser(c, "core31f1-off@example.com", "core31f1-off", "right", false)
	off.Suspended = true
	c.Assert(s.api.tenancy.UpdateUser(off), IsNil)
	fastest := func(login string) time.Duration {
		best := time.Hour
		for i := 0; i < 5; i++ {
			start := time.Now()
			_, err := s.api.authenticatePassword(context.Background(), login, "wrong")
			c.Assert(err, ErrorMatches, "invalid credentials")
			best = min(best, time.Since(start))
		}
		return best
	}
	known := fastest("core31f1-t@example.com")
	for _, login := range []string{"core31f1-nobody@example.com", "core31f1-t", "core31f1-off@example.com", "a\x00@example.com"} {
		took := fastest(login)
		c.Check(took > known/2, Equals, true, Commentf("%q: %s, a known user: %s", login, took, known))
	}
}

// A sign-in whose client goes away before the password is checked is no failed
// attempt: many of them must not shut the owner out.
func (s *S) TestLoginThatEndsUncheckedIsNoFailure(c *C) {
	const email, ip = "core31f1-gone@example.com", "198.51.100.60"
	s.createLoginUser(c, email, "core31f1-gone", "right", false)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 2*defaultLoginLimits().pairBurst; i++ {
		for path, form := range map[string]url.Values{
			"/oauth/token": {"grant_type": {"password"}, "username": {email}, "password": {"wrong"}},
			"/oauth/authorize": {
				"response_type": {"code"}, "client_id": {"flynn-cli"}, "redirect_uri": {"http://127.0.0.1:8085/"},
				"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
				"login": {email}, "password": {"wrong"},
			},
		} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode())).WithContext(gone)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Forwarded-For", ip)
			w := httptest.NewRecorder()
			if path == "/oauth/token" {
				s.api.OAuthToken(gone, w, req)
			} else {
				s.api.OAuthAuthorize(gone, w, req)
			}
			c.Assert(w.Code, Not(Equals), http.StatusTooManyRequests, Commentf("%s, attempt %d", path, i+1))
		}
	}
	code, _, body := passwordGrantStatus(c, s.srv.URL, ip, email, "right")
	c.Assert(code, Equals, http.StatusOK, Commentf("%v", body["error"]))
}

// In hosted mode the owner of an unverified account who types the right
// password is refused, and that is not a guess.
func (s *S) TestRightPasswordOfUnverifiedUserIsNoFailure(c *C) {
	const right, email = "core31f1-right", "core31f1-d@example.com"
	u := s.createLoginUser(c, email, "core31f1-d", right, false)
	c.Assert(s.hc.db.Exec(`UPDATE users SET email_verified = false WHERE id = $1`, u.ID), IsNil)
	c.Assert(s.api.tenancy.SetSettings(tenancy.ModeHosted, nil), IsNil)
	defer func() { c.Assert(s.api.tenancy.SetSettings(tenancy.ModeSelfHosted, nil), IsNil) }()
	n := defaultLoginLimits().pairBurst + 2
	for i := 0; i < n; i++ {
		code, _, body := passwordGrantStatus(c, s.srv.URL, "198.51.100.50", email, right)
		c.Assert(code, Equals, http.StatusUnauthorized, Commentf("attempt %d", i+1))
		answer, _ := json.Marshal(body)
		c.Assert(string(answer), Equals, `{"error":"invalid_grant","error_description":"invalid credentials"}`)
		c.Assert(s.authorizeLoginStatus(c, "198.51.100.50", email, right), Equals, http.StatusUnauthorized)
	}
	// A wrong one is.
	for i := 0; i < defaultLoginLimits().pairBurst; i++ {
		code, _, _ := passwordGrantStatus(c, s.srv.URL, "198.51.100.50", email, "wrong")
		c.Assert(code, Equals, http.StatusUnauthorized, Commentf("attempt %d", i+1))
	}
	code, _, _ := passwordGrantStatus(c, s.srv.URL, "198.51.100.50", email, right)
	c.Assert(code, Equals, http.StatusTooManyRequests)
}
