package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/flynn/go-check"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/buildtoken"
	"github.com/randy-girard/flynn/controller/servicetoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *S) whoAmIAdmin(c *C, tok string) (int, bool) {
	code, body := s.scopedStatus(c, http.MethodGet, tok, "/whoami/grants", "")
	var out callerGrantsBody
	if code == http.StatusOK {
		c.Assert(json.Unmarshal([]byte(body), &out), IsNil, Commentf("body=%s", body))
	}
	return code, out.ClusterAdmin
}

func (s *S) storePAT(c *C, userID, scopes string) string {
	pat := "flynn_pat_" + random.Hex(32)
	sum := sha256.Sum256([]byte(pat))
	_, err := s.api.tenancy.CreatePAT(userID, random.UUID(), "legacy", scopes, hex.EncodeToString(sum[:]), nil)
	c.Assert(err, IsNil)
	return pat
}

// A personal access token speaks for its user. Its row must not be able to
// raise the user to cluster admin or to a service credential.
func (s *S) TestPATCannotCarryPrivilegedScopes(c *C) {
	u := s.createLoginUser(c, "core16-pat@flynn.test", "core16-pat", "pw-core16-pat", false)
	other := s.createLoginUser(c, "core16-other@flynn.test", "core16-other", "pw-core16-other", false)
	login := s.signUser(c, u.ID, nil)

	for _, scopes := range []string{
		"cluster:admin",
		"*",
		"account:quota",
		"acme:issue",
		"build:artifacts",
		"gitreceive:build",
		"user cluster:admin",
		"user,*",
		"app:read",
	} {
		body, _ := json.Marshal(ct.TokenCreate{Name: "core16", Scopes: scopes})
		code, resp := s.scopedStatus(c, http.MethodPost, login, "/tokens", string(body))
		c.Assert(code, Equals, http.StatusBadRequest, Commentf("scopes=%q", scopes))
		c.Assert(resp, Not(Matches), `(?s).*flynn_pat_.*`)
	}
	recs, err := s.api.tenancy.ListPATs(u.ID)
	c.Assert(err, IsNil)
	c.Assert(recs, HasLen, 0)

	// A plain token and a user token still work and are not admin.
	for _, scopes := range []string{"", "user"} {
		body, _ := json.Marshal(ct.TokenCreate{Name: "core16-ok", Scopes: scopes})
		code, resp := s.scopedStatus(c, http.MethodPost, login, "/tokens", string(body))
		c.Assert(code, Equals, http.StatusOK, Commentf("scopes=%q body=%s", scopes, resp))
		var rec ct.AccessTokenRecord
		c.Assert(json.Unmarshal([]byte(resp), &rec), IsNil)
		c.Assert(rec.Token, Not(Equals), "")
		code, admin := s.whoAmIAdmin(c, rec.Token)
		c.Assert(code, Equals, http.StatusOK)
		c.Assert(admin, Equals, false)
	}

	// A row written before the allowlist authenticates as the plain user.
	legacy := s.storePAT(c, u.ID, "cluster:admin * account:quota acme:issue")
	code, admin := s.whoAmIAdmin(c, legacy)
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(admin, Equals, false)
	code, _ = s.scopedStatus(c, http.MethodGet, legacy, "/cluster/audit", "")
	c.Assert(code, Equals, http.StatusForbidden)
	code, _ = s.scopedStatus(c, http.MethodPut, legacy, "/accounts/user:"+other.ID+"/quota", `{"max_apps":0}`)
	c.Assert(code, Equals, http.StatusForbidden)
	code, _ = s.scopedStatus(c, http.MethodGet, legacy, "/apps", "")
	c.Assert(code, Equals, http.StatusOK)

	// An admin's PAT is admin because of the user row, with no scope.
	admUser := s.createLoginUser(c, "core16-admin@flynn.test", "core16-admin", "pw-core16-admin", true)
	body, _ := json.Marshal(ct.TokenCreate{Name: "core16-admin"})
	code, resp := s.scopedStatus(c, http.MethodPost, s.signUser(c, admUser.ID, nil), "/tokens", string(body))
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", resp))
	var rec ct.AccessTokenRecord
	c.Assert(json.Unmarshal([]byte(resp), &rec), IsNil)
	code, admin = s.whoAmIAdmin(c, rec.Token)
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(admin, Equals, true)
	code, _ = s.scopedStatus(c, http.MethodGet, rec.Token, "/cluster/audit", "")
	c.Assert(code, Equals, http.StatusOK)

	// Demoting the admin takes admin away from the same PAT.
	admUser.ClusterAdmin = false
	c.Assert(s.api.tenancy.UpdateUser(admUser), IsNil)
	code, admin = s.whoAmIAdmin(c, rec.Token)
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(admin, Equals, false)
}

// A personal access token always expires (CORE-50). With no expires_at it
// gets the cluster default; one past the maximum is refused, in both
// tenancy modes, and the bootstrap token gets the default too.
func (s *S) TestCreateTokenAppliesMaxLifetime(c *C) {
	day := 24 * time.Hour
	u := s.createLoginUser(c, "core50-pat@flynn.test", "core50-pat", "pw-core50-pat", true)
	login := s.signUser(c, u.ID, nil)
	create := func(body ct.TokenCreate) (int, ct.AccessTokenRecord, string) {
		raw, _ := json.Marshal(body)
		code, resp := s.scopedStatus(c, http.MethodPost, login, "/tokens", string(raw))
		var rec ct.AccessTokenRecord
		if code == http.StatusOK {
			c.Assert(json.Unmarshal([]byte(resp), &rec), IsNil)
		}
		return code, rec, resp
	}
	near := func(got *time.Time, want time.Time) {
		c.Assert(got, NotNil)
		c.Assert(got.Sub(want) < time.Minute && want.Sub(*got) < time.Minute, Equals, true, Commentf("got %v want ~%v", got, want))
	}

	for _, mode := range []string{"self_hosted", "hosted"} {
		c.Assert(s.api.tenancy.SetSettings(mode, nil), IsNil)

		code, rec, resp := create(ct.TokenCreate{Name: "core50-default"})
		c.Assert(code, Equals, http.StatusOK, Commentf("mode=%s body=%s", mode, resp))
		near(rec.ExpiresAt, time.Now().Add(90*day))
		recs, err := s.api.tenancy.ListPATs(u.ID)
		c.Assert(err, IsNil)
		var stored *time.Time
		for _, r := range recs {
			if r.ID == rec.ID {
				stored = r.ExpiresAt
			}
		}
		near(stored, time.Now().Add(90*day))

		within := time.Now().Add(300 * day).UTC().Truncate(time.Second)
		code, rec, resp = create(ct.TokenCreate{Name: "core50-within", ExpiresAt: &within})
		c.Assert(code, Equals, http.StatusOK, Commentf("mode=%s body=%s", mode, resp))
		c.Assert(rec.ExpiresAt.Equal(within), Equals, true)

		for _, bad := range []time.Time{time.Now().Add(400 * day), time.Now().Add(100 * 365 * day), time.Now().Add(-time.Hour)} {
			bad := bad
			code, _, resp = create(ct.TokenCreate{Name: "core50-bad", ExpiresAt: &bad})
			c.Assert(code, Equals, http.StatusBadRequest, Commentf("mode=%s expires=%v body=%s", mode, bad, resp))
			c.Assert(resp, Matches, `(?s).*expires_at.*`)
			c.Assert(resp, Not(Matches), `(?s).*flynn_pat_.*`)
		}
	}

	// A self-hosted operator can opt out; hosted mode still caps at 365 days.
	saved := s.api.patLifetime
	defer func() { s.api.patLifetime = saved }()
	s.api.patLifetime = patLifetimePolicy{Max: patLifetimeNone, Default: patLifetimeNone}
	c.Assert(s.api.tenancy.SetSettings("self_hosted", nil), IsNil)
	code, rec, resp := create(ct.TokenCreate{Name: "core50-optout"})
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", resp))
	c.Assert(rec.ExpiresAt, IsNil)
	c.Assert(s.api.tenancy.SetSettings("hosted", nil), IsNil)
	code, rec, resp = create(ct.TokenCreate{Name: "core50-optout-hosted"})
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", resp))
	near(rec.ExpiresAt, time.Now().Add(365*day))
	c.Assert(s.api.tenancy.SetSettings("self_hosted", nil), IsNil)
	s.api.patLifetime = saved

	// flynn-host user:token goes through the same policy.
	req, err := http.NewRequest(http.MethodPost, s.srv.URL+"/users/"+u.ID+"/bootstrap-token", nil)
	c.Assert(err, IsNil)
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	c.Assert(res.StatusCode, Equals, http.StatusOK)
	var boot ct.AccessTokenRecord
	c.Assert(json.NewDecoder(res.Body).Decode(&boot), IsNil)
	near(boot.ExpiresAt, time.Now().Add(90*day))
}

// A signed login token for a known user is admin only while users.cluster_admin
// is set. A token signed before a demotion keeps its claim until expiry, so
// expandToken must not trust it.
func (s *S) TestExpandTokenDerivesAdminFromUserRow(c *C) {
	u := s.createLoginUser(c, "core16-jwt@flynn.test", "core16-jwt", "pw-core16-jwt", false)
	for _, scope := range []string{"cluster:admin", "*"} {
		now := time.Now()
		tok, err := s.tokenSigner.Sign(&api.AccessToken{
			UserId:     u.ID,
			UserEmail:  u.Email,
			IssueTime:  timestamppb.New(now),
			ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
			Scopes:     []string{scope},
		})
		c.Assert(err, IsNil)
		code, admin := s.whoAmIAdmin(c, tok)
		c.Assert(code, Equals, http.StatusOK)
		c.Assert(admin, Equals, false, Commentf("scope=%q", scope))
		code, _ = s.scopedStatus(c, http.MethodGet, tok, "/cluster/audit", "")
		c.Assert(code, Equals, http.StatusForbidden, Commentf("scope=%q", scope))
	}
}

// tenantID is the id of a new user.
func (s *S) tenantID(c *C) string {
	name := "tenant-" + random.String(10)
	return s.createLoginUser(c, name+"@flynn.test", name, "pw", false).ID
}

// signLogin signs a login token as POST /oauth/token and the dashboard do.
func (s *S) signLogin(c *C, userID string, scopes []string, grants ...*api.AppGrant) string {
	now := time.Now()
	tok, err := s.tokenSigner.Sign(&api.AccessToken{
		UserId:     userID,
		UserEmail:  "login@flynn.test",
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(15 * time.Minute)),
		Scopes:     scopes,
		AppGrants:  grants,
	})
	c.Assert(err, IsNil)
	return tok
}

// A login token must not outlive its user: before the fix the token of a
// deleted administrator was cluster:admin until it expired (CORE-46-F1).
func (s *S) TestExpandTokenRefusesDeletedUserLoginToken(c *C) {
	app := s.createTestApp(c, &ct.App{Name: "core46-f1"})
	admin := s.createLoginUser(c, "core46-admin@flynn.test", "core46-admin", "pw-core46-admin", true)
	tenant := s.createLoginUser(c, "core46-tenant@flynn.test", "core46-tenant", "pw-core46-tenant", false)
	adminTok := s.signLogin(c, admin.ID, []string{"cluster:admin"})
	grantTok := s.signLogin(c, tenant.ID, nil, &api.AppGrant{AppId: app.ID, Permissions: []string{"app:read"}})
	appPath := "/apps/" + app.ID
	// Postgres takes a UUID in upper case for the same user.
	upperTok := s.signLogin(c, strings.ToUpper(admin.ID), []string{"cluster:admin"})
	paths := map[string]string{adminTok: "/cluster/audit", grantTok: appPath, upperTok: "/cluster/audit"}

	for tok, path := range paths {
		code, _ := s.scopedStatus(c, http.MethodGet, tok, path, "")
		c.Assert(code, Equals, http.StatusOK, Commentf(path))
	}
	for _, u := range []*ct.User{admin, tenant} {
		code, body := s.deleteUserStatus(c, u.ID)
		c.Assert(code, Equals, http.StatusOK, Commentf(body))
	}
	for tok, path := range paths {
		code, _ := s.scopedStatus(c, http.MethodGet, tok, path, "")
		c.Assert(code, Equals, http.StatusUnauthorized, Commentf(path))
	}
}

// Tokens whose user id never was a users row go on as they were signed: the
// labels of service and compile tokens, also of an owner that is gone, and a
// dashboard user that signs in with SSO only, whose id is no UUID.
func (s *S) TestTokensWithoutAUserRowStillWork(c *C) {
	gone := random.UUID()
	app := s.createTestApp(c, &ct.App{Name: "core46-f1-labels", OwnerAccount: "user:" + gone})
	sso := s.signLogin(c, "q3Jt0s9m1cYb2n8VvQf4xXyZ_-aBcDeFgHiJkLmNoPq", []string{"cluster:admin"})
	code, _ := s.scopedStatus(c, http.MethodGet, sso, "/cluster/audit", "")
	c.Assert(code, Equals, http.StatusOK)

	quota, err := servicetoken.Mint(s.tokenSigner, authz.ScopeAccountQuota, gone, 0)
	c.Assert(err, IsNil)
	code, _ = s.scopedStatus(c, http.MethodGet, quota, "/accounts/user:"+gone+"/quota", "")
	c.Assert(code, Equals, http.StatusOK)

	receive, err := buildtoken.MintReceive(s.tokenSigner, app, 0)
	c.Assert(err, IsNil)
	code, _ = s.scopedStatus(c, http.MethodGet, receive, "/apps/"+app.ID, "")
	c.Assert(code, Equals, http.StatusOK)

	events := s.signLogin(c, "events:"+app.ID, []string{"events:read"}, &api.AppGrant{AppId: app.ID, Permissions: []string{"events:read"}})
	code, _ = s.scopedStatus(c, http.MethodGet, events, "/events?app_id="+app.ID, "")
	c.Assert(code, Equals, http.StatusOK)
}

func (s *S) deleteUserStatus(c *C, id string) (int, string) {
	req, err := http.NewRequest(http.MethodDelete, s.srv.URL+"/users/"+id, nil)
	c.Assert(err, IsNil)
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth("", authKey)
	res, err := http.DefaultClient.Do(req)
	c.Assert(err, IsNil)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	c.Assert(err, IsNil)
	return res.StatusCode, string(body)
}

func (s *S) appCreatedBy(c *C, appID string) *string {
	var createdBy *string
	c.Assert(s.hc.db.QueryRow(`SELECT created_by::text FROM apps WHERE app_id = $1`, appID).Scan(&createdBy), IsNil)
	return createdBy
}

// A user who created an app can be deleted once the app is gone (CORE-51).
// Deleted apps keep their row (soft delete) and apps.created_by references
// users, so before the fix DELETE /users/:id failed with a 500 carrying the
// raw "apps_created_by_fkey" SQL error.
func (s *S) TestDeleteUserAfterDeletingTheirApp(c *C) {
	u := s.createLoginUser(c, "core51-a@flynn.test", "core51-a", "pw-core51-a", false)
	s.storePAT(c, u.ID, "user")
	code, body := s.scopedStatus(c, http.MethodPost, s.signUser(c, u.ID, nil), "/apps", `{"name":"core51-a-app"}`)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	var app ct.App
	c.Assert(json.Unmarshal([]byte(body), &app), IsNil)
	c.Assert(app.CreatedBy, Equals, u.ID)
	c.Assert(app.OwnerAccount, Equals, "user:"+u.ID)

	// A live personal app still blocks the delete with a clear 409.
	code, body = s.deleteUserStatus(c, u.ID)
	c.Assert(code, Equals, http.StatusConflict, Commentf("body=%s", body))
	c.Assert(body, Matches, `(?s).*still owns personal apps.*`)
	_, err := s.api.tenancy.GetUser(u.ID)
	c.Assert(err, IsNil)

	// The app_deletion worker soft-deletes the row.
	c.Assert(s.hc.db.Exec(`UPDATE apps SET deleted_at = now() WHERE app_id = $1`, app.ID), IsNil)

	code, body = s.deleteUserStatus(c, u.ID)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	_, err = s.api.tenancy.GetUser(u.ID)
	c.Assert(err, Equals, ErrNotFound)
	c.Assert(s.appCreatedBy(c, app.ID), IsNil)
	recs, err := s.api.tenancy.ListPATs(u.ID)
	c.Assert(err, IsNil)
	c.Assert(recs, HasLen, 0)
}

// An app the user created in another account stays with that account and
// only loses its creator. A live app with no owner account is the creator's
// (build tokens fall back to created_by), so it blocks the delete.
// CORE-81: owner_account is text. An owner in upper case was no user, and the user could be
// deleted while the app was theirs.
func (s *S) TestOwnerInUpperCaseIsTheUser(c *C) {
	u := s.createLoginUser(c, "core81@flynn.test", "core81", "pw-core81", false)
	upper := "user:" + strings.ToUpper(u.ID)
	for _, how := range []string{"create", "transfer"} {
		app := &ct.App{Name: "core81-" + how}
		if how == "create" {
			app.OwnerAccount = " " + upper
		}
		s.createTestApp(c, app)
		if how == "transfer" {
			code, body := s.domainCall(c, authKey, "/apps/"+app.ID+"/transfer", `{"owner_account":"`+upper+`"}`)
			c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
		}
		got, err := s.c.GetApp(app.ID)
		c.Assert(err, IsNil)
		c.Assert(got.OwnerAccount, Equals, "user:"+u.ID, Commentf(how))
		code, body := s.deleteUserStatus(c, u.ID)
		c.Assert(code, Equals, http.StatusConflict, Commentf("%s: body=%s", how, body))
		c.Assert(s.hc.db.Exec(`UPDATE apps SET deleted_at = now() WHERE app_id = $1`, app.ID), IsNil)
	}
	// The same in a path, in a query and for a domain.
	code, body := s.keyStatus(c, http.MethodPost, "/domains/verify", `{"hostname":"core81.example.org","owner_account":"`+upper+`"}`)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	code, body = s.keyStatus(c, http.MethodGet, "/domains?owner_account="+upper, "")
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(strings.Contains(body, "core81.example.org"), Equals, true, Commentf("body=%s", body))
	code, _ = s.keyStatus(c, http.MethodPut, "/accounts/"+upper+"/quota", `{"max_apps":3}`)
	c.Assert(code, Equals, http.StatusOK)
	code, body = s.keyStatus(c, http.MethodGet, "/accounts/user:"+u.ID+"/quota", "")
	c.Assert(code, Equals, http.StatusOK)
	c.Assert(body, Matches, `(?s).*"max_apps":3\D.*`)
	for in, want := range map[string]string{" " + upper + " ": "user:" + u.ID, "org:Acme": "org:Acme", "user:Not-An-ID": "user:Not-An-ID", "": ""} {
		c.Assert(canonicalAccount(in), Equals, want)
	}
}

func (s *S) TestDeleteUserKeepsAppsTheyCreatedForOthers(c *C) {
	u := s.createLoginUser(c, "core51-b@flynn.test", "core51-b", "pw-core51-b", false)
	org := &ct.App{Name: "core51-b-org-app", OwnerAccount: "org:core51-" + random.Hex(4), CreatedBy: u.ID}
	s.createTestApp(c, org)
	c.Assert(s.appCreatedBy(c, org.ID), NotNil)
	legacy := &ct.App{Name: "core51-b-legacy-app", CreatedBy: u.ID}
	s.createTestApp(c, legacy)
	c.Assert(s.hc.db.Exec(`UPDATE apps SET owner_account = NULL WHERE app_id = $1`, legacy.ID), IsNil)

	code, body := s.deleteUserStatus(c, u.ID)
	c.Assert(code, Equals, http.StatusConflict, Commentf("body=%s", body))
	c.Assert(body, Matches, `(?s).*still owns personal apps.*`)

	c.Assert(s.hc.db.Exec(`UPDATE apps SET deleted_at = now() WHERE app_id = $1`, legacy.ID), IsNil)
	code, body = s.deleteUserStatus(c, u.ID)
	c.Assert(code, Equals, http.StatusOK, Commentf("body=%s", body))
	c.Assert(s.appCreatedBy(c, org.ID), IsNil)
	got, err := s.c.GetApp(org.ID)
	c.Assert(err, IsNil)
	c.Assert(got.OwnerAccount, Equals, org.OwnerAccount)
}

// Any other row that still references the user turns into a 409 with a
// plain message, not a 500 with SQL text, and nothing is half deleted.
func (s *S) TestDeleteUserForeignKeyConflictIs409(c *C) {
	u := s.createLoginUser(c, "core51-c@flynn.test", "core51-c", "pw-core51-c", false)
	s.storePAT(c, u.ID, "user")
	c.Assert(s.hc.db.Exec(`CREATE TABLE core51_user_refs (user_id uuid NOT NULL REFERENCES users (id))`), IsNil)
	defer s.hc.db.Exec(`DROP TABLE core51_user_refs`)
	c.Assert(s.hc.db.Exec(`INSERT INTO core51_user_refs (user_id) VALUES ($1)`, u.ID), IsNil)

	code, body := s.deleteUserStatus(c, u.ID)
	c.Assert(code, Equals, http.StatusConflict, Commentf("body=%s", body))
	c.Assert(body, Not(Matches), `(?s).*(violates|SQLSTATE|retry"?:\s*true).*`)
	c.Assert(body, Matches, `(?s).*still referenced.*`)
	_, err := s.api.tenancy.GetUser(u.ID)
	c.Assert(err, IsNil)
	recs, err := s.api.tenancy.ListPATs(u.ID)
	c.Assert(err, IsNil)
	c.Assert(recs, HasLen, 1)
}
