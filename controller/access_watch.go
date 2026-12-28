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
	ct "github.com/randy-girard/flynn/controller/types"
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
// key, service and compile tokens, the event token of an app): no user row can
// take its access away.
//
// The scopes and grants that were signed into the token count until it expires,
// as for a new request. After that the stream goes on only with the access that
// the user has in the controller. With outlivesToken the end of the token changes
// nothing: only the access in the controller counts when that was enough at the start.
// Otherwise (SSO only, a role that only the dashboard knows) what was signed counts on,
// because nobody here can tell whether it was taken away.
func (c *controllerAPI) tokenCheck(signed *authorizer.Token, outlivesToken bool, allowed func(*authorizer.Token) bool) accessCheck {
	if c == nil || c.tenancy == nil || !authz.UserBound(signed) && !authz.EventsOfUser(signed) {
		return nil
	}
	signed = signed.Clone()
	drop := func() bool { return signed.Expired() }
	if outlivesToken {
		// Decided by the first answer, at once when the database gives one.
		var decided, enough bool
		decide := func() bool {
			if !decided {
				own := signed.Clone()
				own.Scopes, own.AppGrants = nil, nil
				err := c.tenancy.BoundedCheck(accessCheckTimeout, func(users *data.TenancyRepo) error {
					return expandTokenFrom(users, own)
				})
				decided = err == nil || credentialRefused(err)
				enough = err == nil && allowed(own)
			}
			return enough
		}
		decide()
		drop = decide
	}
	return c.userCheck(func(*data.TenancyRepo) (*authorizer.Token, error) {
		tok := signed.Clone()
		if drop() {
			tok.Scopes, tok.AppGrants = nil, nil
		}
		return tok, nil
	}, allowed)
}

// patCheck is the accessCheck of the personal access token with this hash.
func (c *controllerAPI) patCheck(hash string, allowed func(*authorizer.Token) bool) accessCheck {
	return c.userCheck(func(users *data.TenancyRepo) (*authorizer.Token, error) {
		tok, err := patToken(users, hash)
		if err == data.ErrNotFound {
			return nil, fmt.Errorf("%w: the token was revoked or has expired", errAccessLost)
		}
		return tok, err
	}, allowed)
}

// requestCheck makes the accessCheck of an HTTP request that muxHandler lets
// through: may the caller still use its route? signed is the token before
// expandToken. appID is the app that the handler works on, or "": the app that
// the path names may be another one later. rule is what the handler itself asked
// of the caller.
func (c *controllerAPI) requestCheck(r *http.Request, signed *authorizer.Token, byPAT bool) accessCheckFor {
	method, path, hash := r.Method, r.URL.Path, ""
	if byPAT {
		hash = patHash(r)
	}
	return func(appID string, rule accessRule) accessCheck {
		allowed := func(tok *authorizer.Token) bool {
			return routeAllowed(tok, method, path, func(string) string { return appID }) && (rule.also == nil || rule.also(tok))
		}
		if byPAT {
			return c.patCheck(hash, allowed)
		}
		return c.tokenCheck(signed, rule.outlivesToken, allowed)
	}
}

// userCheck is the accessCheck of the token that load returns.
func (c *controllerAPI) userCheck(load func(*data.TenancyRepo) (*authorizer.Token, error), allowed func(*authorizer.Token) bool) accessCheck {
	return func() error {
		err := c.tenancy.BoundedCheck(accessCheckTimeout, func(users *data.TenancyRepo) error {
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
			case allowed(tok):
				return nil
			case tok.Expired():
				return errTokenExpired
			}
			return fmt.Errorf("%w: this credential may not do this any more", errAccessLost)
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

type accessCheckFor func(appID string, rule accessRule) accessCheck

// accessRule is what a handler that decides more than the route does asks of the
// caller of an open stream.
type accessRule struct {
	also func(*authorizer.Token) bool // or nil
	// outlivesToken is for work that must not end because a login token has
	// expired, when nothing says that the access is gone.
	outlivesToken bool
}

// accessRuleKey is where such a handler puts its accessRule for watchRequest.
type accessRuleKey struct{}

// watchRequest is watch for the HTTP request of ctx, with the requestCheck that
// muxHandler has stored there and the app that appLookup has.
func watchRequest(ctx context.Context, end func(error)) (stop func()) {
	var check accessCheck
	if forApp, ok := ctx.Value(accessCheckKey{}).(accessCheckFor); ok {
		appID := ""
		if app, ok := ctx.Value("app").(*ct.App); ok {
			appID = app.ID
		}
		rule, _ := ctx.Value(accessRuleKey{}).(accessRule)
		check = forApp(appID, rule)
	}
	return apiFromContext(ctx).watch(check, end)
}

// endWithAccess ends an event stream when its caller may not open it any more.
// The handler has to call stop before it returns.
func endWithAccess(ctx context.Context, stream *sse.Stream) (stop func()) {
	return watchRequest(ctx, stream.CloseWithError)
}
