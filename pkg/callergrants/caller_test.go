package callergrants

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
)

type lookup struct {
	asked  int
	answer *ct.CallerGrants
	err    error
}

func (l *lookup) CallerGrants(*http.Request) (*ct.CallerGrants, error) {
	l.asked++
	return l.answer, l.err
}

// CORE-90: users call a service that only admins and builds called. What their token says is
// no right.
func TestCaller(t *testing.T) {
	const pat, jwt = "flynn_pat_x", "a.b.c"
	bad := errors.New("no such key")
	down := errors.New("down")
	signed := []authorizer.AppGrant{{AppID: "a", Permissions: []string{"app:admin"}}}
	now := &ct.CallerGrants{UserID: "u", AppGrants: []ct.CallerAppGrant{{AppID: "b", Permissions: []string{"app:read"}}}}
	want := []authorizer.AppGrant{{AppID: "b", Permissions: []string{"app:read"}}}
	build := &authorizer.Token{UserID: "build:x", Scopes: []string{authz.ScopeBuildArtifacts}, AppGrants: signed}
	for name, tc := range map[string]struct {
		secret  string
		tok     *authorizer.Token
		authErr error
		answer  *ct.CallerGrants
		err     error
		asked   int
		want    []authorizer.AppGrant
		status  int
	}{
		"garbage":                       {jwt, nil, bad, now, nil, 0, nil, 401},
		"access token":                  {pat, nil, bad, now, nil, 1, want, 0},
		"access token, no answer":       {pat, nil, bad, nil, down, 1, nil, 503},
		"access token, revoked":         {pat, nil, bad, nil, ErrUnauthorized, 1, nil, 401},
		"access token, nobody":          {pat, nil, bad, &ct.CallerGrants{ClusterAdmin: true}, nil, 1, nil, 401},
		"user":                          {jwt, &authorizer.Token{UserID: "u"}, nil, now, nil, 1, want, 0},
		"user, the token says more":     {jwt, &authorizer.Token{UserID: "u", AppGrants: signed}, nil, now, nil, 1, want, 0},
		"user, suspended":               {jwt, &authorizer.Token{UserID: "u"}, nil, nil, ErrForbidden, 1, nil, 403},
		"user, no answer":               {jwt, &authorizer.Token{UserID: "u", AppGrants: signed}, nil, nil, down, 1, nil, 503},
		"user, an answer about another": {jwt, &authorizer.Token{UserID: "v", AppGrants: signed}, nil, now, nil, 1, nil, 503},
		"admin until now":               {jwt, &authorizer.Token{UserID: "u", Scopes: []string{"cluster:admin"}}, nil, now, nil, 1, want, 0},
		"build":                         {jwt, build, nil, now, nil, 0, signed, 0},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+tc.secret)
		l := &lookup{answer: tc.answer, err: tc.err}
		got, err := Caller(l, r, tc.tok, tc.authErr)
		if l.asked != tc.asked {
			t.Errorf("%s: asked %d times", name, l.asked)
		}
		if tc.status != 0 {
			if err == nil || got != nil || Status(err) != tc.status {
				t.Errorf("%s: %+v, %v", name, got, err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got.AppGrants, tc.want) || got.HasClusterAdmin() {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	// Without a controller a user is nobody.
	r := httptest.NewRequest("GET", "/", nil)
	if got, err := Caller(nil, r, &authorizer.Token{UserID: "u", AppGrants: signed}, nil); err == nil || Status(err) != 503 {
		t.Errorf("no controller: %+v, %v", got, err)
	}
}
