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
func (c *controllerAPI) tokenCheck(signed *authorizer.Token, allowed func(*authorizer.Token) bool) accessCheck {
	if c == nil || c.tenancy == nil || !authz.UserBound(signed) {
		return nil
	}
	signed = signed.Clone()
	return c.userCheck(func() (*authorizer.Token, error) { return signed.Clone(), nil }, allowed)
}

// patCheck is the accessCheck of the personal access token with this hash.
func (c *controllerAPI) patCheck(hash string, allowed func(*authorizer.Token) bool) accessCheck {
	return c.userCheck(func() (*authorizer.Token, error) { return c.patToken(hash) }, allowed)
}

// requestCheck is the accessCheck of an HTTP request that muxHandler lets
// through: may the caller still use its route? signed is the token before
// expandToken. appID is the app that the path named then, if it was looked up:
// a rename does not end the stream, and neither does a lookup that fails.
func (c *controllerAPI) requestCheck(r *http.Request, signed *authorizer.Token, byPAT bool, appID string, resolveApp func(string) string) accessCheck {
	method, path := r.Method, r.URL.Path
	allowed := func(tok *authorizer.Token) bool {
		return routeAllowed(tok, method, path, func(ref string) string {
			if appID == "" && resolveApp != nil {
				appID = resolveApp(ref)
			}
			return appID
		})
	}
	if byPAT {
		return c.patCheck(patHash(r), allowed)
	}
	return c.tokenCheck(signed, allowed)
}

func (c *controllerAPI) userCheck(load func() (*authorizer.Token, error), allowed func(*authorizer.Token) bool) accessCheck {
	return func() error {
		tok, err := load()
		if err == data.ErrNotFound {
			return fmt.Errorf("%w: the token was revoked or has expired", errAccessLost)
		}
		if err == nil {
			err = c.expandToken(tok)
		}
		switch {
		case credentialRefused(err):
			return fmt.Errorf("%w: %w", errAccessLost, err)
		case err != nil:
			logger.Error("could not check the caller of an open stream again", "err", err)
			return nil
		case tok.Blocked:
			return fmt.Errorf("%w: this account is suspended", errAccessLost)
		case !allowed(tok):
			return fmt.Errorf("%w: this credential may not read this any more", errAccessLost)
		}
		return nil
	}
}

// watch runs check until stop is called, and calls end once with the first
// errAccessLost. When stop returns, end has returned or will never be called.
func (c *controllerAPI) watch(check accessCheck, end func(error)) (stop func()) {
	if check == nil {
		return func() {}
	}
	every := time.Duration(c.accessRecheck.Load())
	if every <= 0 {
		every = defaultAccessRecheck
	}
	stopped, returned := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(returned)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-tick.C:
				if err := check(); err != nil {
					logger.Info("ending an open stream", "reason", err)
					end(err)
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stopped) })
		<-returned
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
