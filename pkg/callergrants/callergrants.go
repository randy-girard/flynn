// Package callergrants asks the controller what the user behind a request may do
// now. A service that only verifies the signature of a login token sees the
// rights of the moment in which it was signed: a user can have been demoted,
// suspended or deleted since then.
package callergrants

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
)

var (
	ErrUnauthorized = errors.New("the controller did not accept the credential")
	ErrForbidden    = errors.New("the controller refused the caller")
)

// Lookup asks the controller for the grants of the credential on r. Any error
// but ErrUnauthorized and ErrForbidden is a question without an answer.
type Lookup interface {
	CallerGrants(r *http.Request) (*ct.CallerGrants, error)
}

// Controller is Lookup over GET /whoami/grants. It sends the caller's own
// Authorization header and nothing else, so the controller authenticates the
// caller (login token or personal access token) and expands its grants exactly
// as it does for every other request.
type Controller struct {
	url    string
	client *http.Client
}

const timeout = 15 * time.Second

// New is the Controller at url.
func New(url string) *Controller {
	return &Controller{url: strings.TrimRight(url, "/"), client: &http.Client{Timeout: timeout}}
}

// FromEnv is the Controller at CONTROLLER_URL, by default the one that discoverd names.
func FromEnv() *Controller {
	url := os.Getenv("CONTROLLER_URL")
	if url == "" {
		url = "http://controller.discoverd"
	}
	return New(url)
}

func (c *Controller) CallerGrants(r *http.Request) (*ct.CallerGrants, error) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return nil, ErrUnauthorized
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, c.url+"/whoami/grants", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, ErrUnauthorized
	case http.StatusForbidden:
		return nil, ErrForbidden
	default:
		return nil, fmt.Errorf("GET /whoami/grants: unexpected status %d", res.StatusCode)
	}
	var g ct.CallerGrants
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&g); err != nil {
		return nil, fmt.Errorf("GET /whoami/grants: %w", err)
	}
	return &g, nil
}

// Current is tok with the rights that its user has now. Only a user's token with
// cluster:admin is asked about: what other tokens carry does not come from the
// role of a user. An error means that the request must be refused; Status is its
// status.
func Current(l Lookup, r *http.Request, tok *authorizer.Token) (*authorizer.Token, error) {
	if l == nil || !authz.UserBound(tok) || !tok.HasClusterAdmin() {
		return tok, nil
	}
	g, err := l.CallerGrants(r)
	if err != nil {
		return nil, err
	}
	if g.UserID != tok.UserID {
		return nil, fmt.Errorf("the controller answered for user %q, the token names %q", g.UserID, tok.UserID)
	}
	now := tok.Clone()
	now.Scopes = nil
	for _, s := range tok.Scopes {
		if s != "cluster:admin" && s != "*" {
			now.Scopes = append(now.Scopes, s)
		}
	}
	Apply(now, g)
	return now, nil
}

// Status is the HTTP status for an error of a Lookup or of Current. A client can
// forget its credential after a 401, so a question without an answer is no 401.
func Status(err error) int {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden
	}
	return http.StatusServiceUnavailable
}

// Apply adds the controller's grants to tok. They are keyed by
// app id; the checks of the services match on the id only, so a grant keyed by
// anything else never matches.
func Apply(tok *authorizer.Token, g *ct.CallerGrants) {
	if g.ClusterAdmin {
		tok.Scopes = append(tok.Scopes, "cluster:admin")
	}
	for _, ag := range g.AppGrants {
		if ag.AppID == "" || len(ag.Permissions) == 0 {
			continue
		}
		tok.AppGrants = append(tok.AppGrants, authorizer.AppGrant{AppID: ag.AppID, Permissions: append([]string(nil), ag.Permissions...)})
	}
}
