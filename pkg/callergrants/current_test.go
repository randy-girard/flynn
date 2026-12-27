package callergrants

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/randy-girard/flynn/controller/authorizer"
	ct "github.com/randy-girard/flynn/controller/types"
)

func TestCurrent(t *testing.T) {
	var answer interface{}
	status, asked := 200, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer x")
	admin := func() *authorizer.Token {
		return &authorizer.Token{UserID: "u", Scopes: []string{"user", "cluster:admin", "*"}}
	}
	grants := []ct.CallerAppGrant{{AppID: "a", Permissions: []string{"app:read"}}}

	answer = ct.CallerGrants{UserID: "u", ClusterAdmin: true}
	if tok, err := Current(New(srv.URL), req, admin()); err != nil || !tok.HasClusterAdmin() || asked != 1 {
		t.Fatalf("still an admin: %+v, %v, asked %d times", tok, err, asked)
	}
	answer = ct.CallerGrants{UserID: "u", AppGrants: grants}
	signed := admin()
	tok, err := Current(New(srv.URL), req, signed)
	if err != nil || tok.HasClusterAdmin() || !reflect.DeepEqual(tok.Scopes, []string{"user"}) ||
		!reflect.DeepEqual(tok.AppGrants, []authorizer.AppGrant{{AppID: "a", Permissions: []string{"app:read"}}}) {
		t.Fatalf("a demoted admin: %+v, %v", tok, err)
	}
	if !signed.HasClusterAdmin() {
		t.Fatal("the token of the caller was changed")
	}
	// Everything else is an error, never the rights in the token.
	for name, tc := range map[string]struct {
		status int
		answer interface{}
		want   error
	}{
		"deleted": {401, nil, ErrUnauthorized}, "suspended": {403, nil, ErrForbidden}, "a failed database": {500, nil, nil},
		"another user": {200, ct.CallerGrants{UserID: "v", ClusterAdmin: true}, nil}, "no answer": {200, "?", nil},
	} {
		status, answer = tc.status, tc.answer
		if tok, err := Current(New(srv.URL), req, admin()); err == nil || tok != nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: %+v, %v", name, tok, err)
		}
	}

	asked = 0
	for name, tok := range map[string]*authorizer.Token{
		"cluster key": {ClusterKey: true}, "admin without a user": {Scopes: []string{"cluster:admin"}},
		"user": {UserID: "u"}, "build": {UserID: "build:u", Scopes: []string{"build:artifacts"}, AppGrants: []authorizer.AppGrant{{AppID: "a"}}},
	} {
		if got, err := Current(New(srv.URL), req, tok); err != nil || got != tok {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	if got, err := Current(nil, req, admin()); err != nil || !got.HasClusterAdmin() {
		t.Errorf("without a lookup: %+v, %v", got, err)
	}
	if asked != 0 {
		t.Errorf("the controller was asked %d times", asked)
	}
}
