package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/callergrants"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/tarreceive/utils"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTarreceiveAuth(t *testing.T) {
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := tokensigner.ParseSigningKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	auth := authorizer.New([]string{"tar-secret"}, nil, pk, time.Hour)
	s := newServer(auth, nil)

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", status.Path, nil))
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("POST", "/artifact", nil))
	if rec.Code != 401 {
		t.Fatalf("unauthed=%d", rec.Code)
	}

	now := time.Now()
	appTok, err := sign.Sign(&api.AccessToken{
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(10 * time.Minute)),
		AppGrants:  []*api.AppGrant{{AppId: "app-1", Permissions: []string{"app:write"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/artifact", nil)
	req.Header.Set("Authorization", "Bearer "+appTok)
	s.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("app-scoped token must not push layers, status=%d", rec.Code)
	}
}

func TestTarreceiveURLs(t *testing.T) {
	if utils.ConfigURL("abc") != "http://blobstore.discoverd/tarreceive/layers/abc.json" {
		t.Fatal(utils.ConfigURL("abc"))
	}
	if utils.LayerURL("abc") != "http://blobstore.discoverd/tarreceive/layers/abc.squashfs" {
		t.Fatal(utils.LayerURL("abc"))
	}
}

// CORE-77: an admin's login token has the rights that the user has now.
func TestAnAdminTokenIsCheckedWithTheController(t *testing.T) {
	pubKey, privKey, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := tokensigner.ParseSigningKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	s, now := newServer(authorizer.New([]string{"tar-secret"}, nil, pk, time.Hour), nil), time.Now()
	adminTok, err := sign.Sign(&api.AccessToken{UserId: "u", Scopes: []string{"cluster:admin"},
		IssueTime: timestamppb.New(now), ExpireTime: timestamppb.New(now.Add(10 * time.Minute))})
	if err != nil {
		t.Fatal(err)
	}
	var status int
	var answer ct.CallerGrants
	ctrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(answer)
	}))
	defer ctrl.Close()
	s.callers = callergrants.New(ctrl.URL)
	s.fetchLayer = func(string, string) (*ct.ImageLayer, error) { return &ct.ImageLayer{}, nil }
	s.upload = func(io.Reader, string) error { return nil }
	s.layerExists = func(string) (bool, error) { return true, nil }
	for _, tc := range []struct {
		status, want int
		admin        bool
	}{{200, 200, true}, {200, 403, false}, {401, 401, false}, {403, 403, false}, {500, 503, false}} {
		status, answer = tc.status, ct.CallerGrants{UserID: "u", ClusterAdmin: tc.admin}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/layer/"+strings.Repeat("a", 64), nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		s.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("the controller answers %d, admin %v: status=%d, want %d", tc.status, tc.admin, rec.Code, tc.want)
		}
	}
}
