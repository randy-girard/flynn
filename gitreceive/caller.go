package main

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/pkg/callergrants"
)

// presentsPAT reports whether the request carries a personal access token.
// gitreceive cannot check one itself; only the controller holds the hashes.
func presentsPAT(r *http.Request) bool {
	secret := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		secret = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	} else {
		_, secret, _ = r.BasicAuth()
	}
	return strings.HasPrefix(secret, "flynn_pat_")
}

// authorizeCaller returns the principal for a git request. The cluster key,
// a cluster:admin token without a user, and an app-scoped token (dashboard,
// build) are decided from the credential alone. An admin's login token has the
// rights that the user has now. Another user's login token names the user and
// carries no grants: the controller derives them per request from the apps
// the user's account can reach. gitreceive asks the controller for those
// grants and checks the app by id, as the controller would. A personal access
// token is only known to the controller, so it is resolved the same way.
func (h *gitHandler) authorizeCaller(r *http.Request) (*authorizer.Token, error) {
	tok, err := h.auth.AuthorizeRequest(r)
	if err != nil {
		if h.callers == nil || !presentsPAT(r) {
			// git asks without a credential first.
			if r.Header.Get("Authorization") != "" {
				log.Printf("gitreceive: refused the credential for %q: %v", r.URL.Path, err)
			}
			return nil, callergrants.ErrUnauthorized
		}
		g, err := h.callers.CallerGrants(r)
		if err != nil {
			return nil, callerError(r, err)
		}
		if g.UserID == "" {
			return nil, callergrants.ErrUnauthorized
		}
		pat := &authorizer.Token{UserID: g.UserID}
		callergrants.Apply(pat, g)
		return pat, nil
	}
	if h.callers == nil || !authz.UserBound(tok) {
		return tok, nil
	}
	if tok.HasClusterAdmin() {
		if tok, err = callergrants.Current(h.callers, r, tok); err != nil {
			return nil, callerError(r, err)
		}
		return tok, nil
	}
	g, err := h.callers.CallerGrants(r)
	if err != nil {
		if errors.Is(err, callergrants.ErrForbidden) || errors.Is(err, callergrants.ErrUnauthorized) {
			return nil, callerError(r, err)
		}
		// Controller unreachable: keep the token's own grants. That fails
		// closed for a tenant, whose login token has none.
		log.Printf("gitreceive: caller grants for user %s: %v", tok.UserID, err)
		return tok, nil
	}
	if g.UserID != tok.UserID {
		log.Printf("gitreceive: caller grants answered for user %q, token names %q; ignoring", g.UserID, tok.UserID)
		return tok, nil
	}
	callergrants.Apply(tok, g)
	return tok, nil
}

func callerError(r *http.Request, err error) error {
	if callergrants.Status(err) == http.StatusServiceUnavailable {
		log.Printf("gitreceive: could not check the credential for %q: %v", r.URL.Path, err)
	} else {
		log.Printf("gitreceive: the controller refused the credential for %q: %v", r.URL.Path, err)
	}
	return err
}
