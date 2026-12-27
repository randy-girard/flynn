package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/callergrants"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type refusingCallers struct{ err error }

func (c refusingCallers) CallerGrants(*http.Request) (*ct.CallerGrants, error) { return nil, c.err }

// EDGE-104: a push failed with an expired login token, and nothing told why.
func TestARefusedCredentialIsLoggedWithItsReason(t *testing.T) {
	pub, priv, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pk, err := authorizer.ParseTokenKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := tokensigner.ParseSigningKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	expired, err := sign.Sign(&api.AccessToken{UserId: "u", IssueTime: timestamppb.New(old), ExpireTime: timestamppb.New(old.Add(time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	h := newGitHandler(&fakeApps{}, authorizer.New([]string{"cluster-secret"}, nil, pk, time.Hour))
	ask := func(password string) string {
		out.Reset()
		req := httptest.NewRequest("GET", "/mine.git/info/refs?service=git-receive-pack", nil)
		if password != "" {
			req.SetBasicAuth("Bearer", password)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("status %d", rec.Code)
		}
		return out.String()
	}
	if got := ask(expired); !strings.Contains(got, "expired token") || strings.Contains(got, expired) {
		t.Errorf("logged %q", got)
	}
	// The controller decides about a personal access token, and about the user
	// of a login token.
	h.callers = refusingCallers{callergrants.ErrUnauthorized}
	if got := ask("flynn_pat_secret"); !strings.Contains(got, "refused") || strings.Contains(got, "flynn_pat_secret") {
		t.Errorf("logged %q", got)
	}
	valid, err := sign.Sign(&api.AccessToken{UserId: "u", IssueTime: timestamppb.Now(), ExpireTime: timestamppb.New(time.Now().Add(time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	if got := ask(valid); !strings.Contains(got, "refused") || strings.Contains(got, valid) {
		t.Errorf("logged %q", got)
	}
	// git asks without a credential first, on every push.
	if got := ask(""); got != "" {
		t.Errorf("logged %q", got)
	}
}
