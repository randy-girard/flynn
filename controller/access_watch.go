package main

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/sse"
	"golang.org/x/net/context"
)

// defaultAccessRecheck is how often the caller of an open stream is checked
// again. A new request is checked at once; an open stream goes on for at most
// this long after its user was demoted, suspended, disabled or deleted.
const defaultAccessRecheck = 15 * time.Second

// accessCheckTimeout is how long one query of a check may take. A lock on the
// users must not keep a connection from the requests.
var accessCheckTimeout = 2 * time.Second

// accessCheckSlot is held while a check runs. One check runs at a time in this
// process, so that the checks of all open streams use one connection of the
// small pool.
var accessCheckSlot = make(chan struct{}, 1)

// errAccessLost is why a stream ended whose caller may not open it any more.
var errAccessLost = errors.New("this stream ended because your access changed")

// accessCheck checks the caller of an open stream again. It returns an
// errAccessLost when a new request would be refused, and nil when it would
// not or when that could not be found out.
type accessCheck func() error

// tokenCheck is the accessCheck of a login token. signed is the token before
// expandToken. It is nil for a credential that speaks for no user (the cluster
// key, service, compile and event tokens): no user row can take its access
// away.
//
// The scopes and grants that were signed into the token count until it expires,
// as for a new request. After that the stream goes on only with the access that
// the user has in the controller.
func (c *controllerAPI) tokenCheck(signed *authorizer.Token, appRef, appID string, allowed func(tok *authorizer.Token, appID string) bool) accessCheck {
	if c == nil || c.tenancy == nil || !authz.UserBound(signed) {
		return nil
	}
	signed = signed.Clone()
	return c.userCheck(func(*data.TenancyRepo) (*authorizer.Token, error) {
		tok := signed.Clone()
		if tok.Expired() {
			tok.Scopes, tok.AppGrants = nil, nil
		}
		return tok, nil
	}, appRef, appID, allowed)
}

// patCheck is the accessCheck of the personal access token with this hash.
func (c *controllerAPI) patCheck(hash, appRef, appID string, allowed func(tok *authorizer.Token, appID string) bool) accessCheck {
	return c.userCheck(func(users *data.TenancyRepo) (*authorizer.Token, error) {
		tok, err := patToken(users, hash)
		if err == data.ErrNotFound {
			return nil, fmt.Errorf("%w: the token was revoked or has expired", errAccessLost)
		}
		return tok, err
	}, appRef, appID, allowed)
}

// requestCheck is the accessCheck of an HTTP request that muxHandler lets
// through: may the caller still use its route? signed is the token before
// expandToken. appID is the app that the path named then, if it was looked up:
// a rename does not end the stream.
func (c *controllerAPI) requestCheck(r *http.Request, signed *authorizer.Token, byPAT bool, appID string) accessCheck {
	method, path := r.Method, r.URL.Path
	_, appRef, _ := controllerRoutes.Lookup(method, path)
	allowed := func(tok *authorizer.Token, appID string) bool {
		return routeAllowed(tok, method, path, func(string) string { return appID })
	}
	if byPAT {
		return c.patCheck(patHash(r), appRef, appID, allowed)
	}
	return c.tokenCheck(signed, appRef, appID, allowed)
}

// userCheck is the accessCheck of the token that load returns. appRef names the
// app of the request, or is "", and appID is its id when that is known.
func (c *controllerAPI) userCheck(load func(*data.TenancyRepo) (*authorizer.Token, error), appRef, appID string, allowed func(tok *authorizer.Token, appID string) bool) accessCheck {
	return func() error {
		err := c.tenancy.BoundedCheck(accessCheckTimeout, func(users *data.TenancyRepo) error {
			if appRef != "" && appID == "" {
				// Before the user: the id of a user that only the dashboard
				// has is no UUID, and asking for it ends the transaction.
				id, err := users.AppID(appRef)
				if err != nil && err != data.ErrNotFound {
					return err
				}
				appID = id
			}
			tok, err := load(users)
			if err != nil {
				return err
			}
			if err := expandTokenFrom(users, tok); err != nil {
				return err
			}
			switch {
			case tok.Blocked:
				return fmt.Errorf("%w: this account is suspended", errAccessLost)
			case allowed(tok, appID):
				return nil
			case tok.Expired():
				return errTokenExpired
			}
			return fmt.Errorf("%w: this credential may not read this any more", errAccessLost)
		})
		switch {
		case err == nil || errors.Is(err, errAccessLost):
			return err
		case credentialRefused(err):
			return fmt.Errorf("%w: %w", errAccessLost, err)
		}
		logger.Error("could not check the caller of an open stream again", "err", err)
		return nil
	}
}

func (c *controllerAPI) recheckEvery() time.Duration {
	if every := time.Duration(c.accessRecheck.Load()); every > 0 {
		return every
	}
	return defaultAccessRecheck
}

// watch runs check until stop is called, and calls end once with the first
// errAccessLost. When stop returns, end has returned or will never be called.
// stop does not wait for a check that runs.
func (c *controllerAPI) watch(check accessCheck, end func(error)) (stop func()) {
	if check == nil {
		return func() {}
	}
	var mtx sync.Mutex // held while end runs
	isStopped := false
	stopped := make(chan struct{})
	go func() {
		tick := time.NewTicker(c.recheckEvery())
		defer tick.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-tick.C:
			}
			select {
			case <-stopped:
				return
			case accessCheckSlot <- struct{}{}:
			}
			err := check()
			<-accessCheckSlot
			if err == nil {
				continue
			}
			mtx.Lock()
			defer mtx.Unlock()
			if !isStopped {
				logger.Info("ending an open stream", "reason", err)
				end(err)
			}
			return
		}
	}()
	return func() {
		mtx.Lock()
		defer mtx.Unlock()
		if !isStopped {
			isStopped = true
			close(stopped)
		}
	}
}

type accessCheckKey struct{}

// watchRequest is watch for the HTTP request of ctx, whose check muxHandler
// has stored there.
func watchRequest(ctx context.Context, end func(error)) (stop func()) {
	check, _ := ctx.Value(accessCheckKey{}).(accessCheck)
	return apiFromContext(ctx).watch(check, end)
}

// endWithAccess ends an event stream when its caller may not open it any more.
// The handler has to call stop before it returns.
func endWithAccess(ctx context.Context, stream *sse.Stream) (stop func()) {
	return watchRequest(ctx, stream.CloseWithError)
}
