package main

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/sse"
	"golang.org/x/net/context"
)

func (c *controllerAPI) maybeStartEventListener() (*data.EventListener, error) {
	c.eventListenerMtx.Lock()
	defer c.eventListenerMtx.Unlock()
	if c.eventListener != nil && !c.eventListener.IsClosed() {
		return c.eventListener, nil
	}
	c.eventListener = data.NewEventListener(c.eventRepo)
	return c.eventListener, c.eventListener.Listen()
}

func (c *controllerAPI) GetEvent(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	id, err := strconv.ParseInt(params.ByName("id"), 10, 64)
	if err != nil {
		respondWithError(w, err)
		return
	}
	event, err := c.eventRepo.GetEvent(id)
	if err == ErrNotFound && readsEventsAsUser(authz.TokenFromContext(ctx)) {
		refuseEvents(w, req, authz.TokenFromContext(ctx), "app not granted", eventsNotGranted)
		return
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	var app *ct.App
	if event.AppID != "" {
		if data, err := c.appRepo.Get(event.AppID); err == nil {
			app, _ = data.(*ct.App)
		}
	}
	if app == nil && readsEventsAsUser(authz.TokenFromContext(ctx)) {
		refuseEvents(w, req, authz.TokenFromContext(ctx), "app not granted", eventsNotGranted)
		return
	}
	if _, _, ok := allowEventRead(ctx, w, req, app, []string{string(event.ObjectType)}); !ok {
		return
	}
	if hideInternalToken(ctx) && dropInternalEvent(event) {
		respondWithError(w, ErrNotFound)
		return
	}
	httphelper.JSON(w, 200, presentEvent(ctx, nil, event))
}

func (c *controllerAPI) Events(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	l, _ := ctxhelper.LoggerFromContext(ctx)
	log := l.New("fn", "Events")
	var app *ct.App
	if appID := req.FormValue("app_id"); appID != "" {
		data, err := c.appRepo.Get(appID)
		if err == ErrNotFound && readsEventsAsUser(authz.TokenFromContext(ctx)) {
			// Nobody finds out here which apps there are.
			refuseEvents(w, req, authz.TokenFromContext(ctx), "app not granted", eventsNotGranted)
			return
		}
		if err != nil {
			respondWithError(w, err)
			return
		}
		app = data.(*ct.App)
	}
	objectTypes := []string{}
	if types := req.FormValue("object_types"); types != "" {
		objectTypes = strings.Split(types, ",")
	}
	objectTypes, stillAllowed, ok := allowEventRead(ctx, w, req, app, objectTypes)
	if !ok {
		return
	}

	if req.Header.Get("Accept") == "application/json" {
		if err := listEvents(ctx, w, req, app, objectTypes, c.eventRepo); err != nil {
			log.Error("error listing events", "err", err)
			respondWithError(w, err)
		}
		return
	}

	eventListener, err := c.maybeStartEventListener()
	if err != nil {
		log.Error("error starting event listener", "err", err)
		respondWithError(w, err)
		return
	}
	ctx = context.WithValue(ctx, accessRuleKey{}, accessRule{also: stillAllowed})
	if err := streamEvents(ctx, w, req, eventListener, app, objectTypes, c.eventRepo); err != nil {
		log.Error("error streaming events", "err", err)
		respondWithError(w, err)
	}
}

func listEvents(ctx context.Context, w http.ResponseWriter, req *http.Request, app *ct.App, objectTypes []string, repo *data.EventRepo) (err error) {
	var appIDs []string
	if app != nil {
		appIDs = []string{app.ID}
	}

	var beforeID *int64
	if req.FormValue("before_id") != "" {
		id, err := strconv.ParseInt(req.FormValue("before_id"), 10, 64)
		if err != nil {
			return ct.ValidationError{Field: "before_id", Message: "is invalid"}
		}
		beforeID = &id
	}

	var sinceID *int64
	if req.FormValue("since_id") != "" {
		id, err := strconv.ParseInt(req.FormValue("since_id"), 10, 64)
		if err != nil {
			return ct.ValidationError{Field: "since_id", Message: "is invalid"}
		}
		sinceID = &id
	}

	var count int
	if req.FormValue("count") != "" {
		count, err = strconv.Atoi(req.FormValue("count"))
		if err != nil {
			return ct.ValidationError{Field: "count", Message: "is invalid"}
		}
	}

	var objectIDs []string
	if id := req.FormValue("object_id"); id != "" {
		objectIDs = []string{id}
	}

	list, err := repo.ListEvents(appIDs, objectTypes, objectIDs, beforeID, sinceID, userEventCount(ctx, count))
	if err != nil {
		return err
	}
	httphelper.JSON(w, 200, presentEvents(ctx, app, list))
	return nil
}

// userEventPerms are the events that a user may read, each with the permission
// on the app that it takes: the one of the route that shows the same thing
// (NEW-249). The client follows a scale, a deploy and a deletion with them. All
// other types stay with cluster admins and the scope events:read: they hold env
// or keys, or belong to no app.
var userEventPerms = map[ct.EventType]string{
	ct.EventTypeJob:             authz.PermAppJobsRead,     // GET /apps/:id/jobs
	ct.EventTypeDeployment:      authz.PermAppActivityRead, // GET /apps/:id/deployments
	ct.EventTypeScaleRequest:    authz.PermAppScaleRead,    // GET /apps/:id/formations
	ct.EventTypeReleaseDeletion: authz.PermAppActivityRead, // GET /apps/:id/releases
	ct.EventTypeAppDeletion:     authz.PermAppRead,         // GET /apps/:id
}

const eventsNotGranted = "this credential is not allowed to read events for this app"

// readsEventsAsUser reports whether userEventPerms are for tok.
func readsEventsAsUser(tok *authorizer.Token) bool {
	return !tok.HasClusterAdmin() && authz.UserBound(tok)
}

// userEventTypes are the types of events that the user of tok may read of app.
func userEventTypes(tok *authorizer.Token, app *ct.App) []string {
	if app == nil || app.System() || authz.IsPlatformAppName(app.Name) || !authz.UserBound(tok) {
		return nil
	}
	var types []string
	perms := authz.GrantFor(tok, app.ID)
	for typ, perm := range userEventPerms {
		if authz.HasAppPermission(perms, perm) {
			types = append(types, string(typ))
		}
	}
	sort.Strings(types)
	return types
}

func refuseEvents(w http.ResponseWriter, req *http.Request, tok *authorizer.Token, reason, msg string) {
	logTokenRejected(tok, req.Method, req.URL.Path, reason)
	httphelper.Forbidden(w, msg)
}

// allowEventRead decides which events the caller gets, and answers the request
// when it is none. asked are the object types of the request; none means all.
// types are the ones to serve, and stillAllowed is the rule for the open stream.
//
// Cluster admin, including the cluster key, may omit the app and receives every
// app. Every other caller must name an app. A token with the scope events:read
// needs a grant on it, and a mismatched account is denied even if the grant
// lists that app id; release env is stripped later by presentEvent because
// events:read does not expand to app:env:read. A user gets the types of
// userEventPerms.
func allowEventRead(ctx context.Context, w http.ResponseWriter, req *http.Request, app *ct.App, asked []string) (types []string, stillAllowed func(*authorizer.Token) bool, ok bool) {
	tok := authz.TokenFromContext(ctx)
	if tok.HasClusterAdmin() {
		// What is sent depends on the token that opened the stream.
		return asked, (*authorizer.Token).HasClusterAdmin, true
	}
	if app == nil {
		refuseEvents(w, req, tok, "app_id required", "app_id is required")
		return nil, nil, false
	}
	if !authz.UserBound(tok) {
		stillAllowed = func(tok *authorizer.Token) bool {
			return authz.EventsGrantAllows(tok, app.ID, app.Name, app.OwnerAccount)
		}
		if !stillAllowed(tok) {
			refuseEvents(w, req, tok, "app not granted", eventsNotGranted)
			return nil, nil, false
		}
		return asked, stillAllowed, true
	}
	readable := userEventTypes(tok, app)
	if len(readable) == 0 {
		refuseEvents(w, req, tok, "app not granted", eventsNotGranted)
		return nil, nil, false
	}
	if len(asked) == 0 {
		asked = readable
	}
	stillAllowed = func(tok *authorizer.Token) bool {
		readable := userEventTypes(tok, app)
		return !slices.ContainsFunc(asked, func(typ string) bool { return !slices.Contains(readable, typ) })
	}
	if !stillAllowed(tok) {
		refuseEvents(w, req, tok, "event type", "this credential may read only these events of this app: "+strings.Join(readable, ", ")+" (object_types)")
		return nil, nil, false
	}
	return asked, stillAllowed, true
}

// maxEventsBehind is how many events the listener can be behind when a stream opens. What
// it is behind more than that reaches the client twice.
const maxEventsBehind = 500

// maxUserEvents is how many stored events one request of a user gets: the newest.
var maxUserEvents = 10000

// userEventCount is count, or less for a user.
func userEventCount(ctx context.Context, count int) int {
	if readsEventsAsUser(authz.TokenFromContext(ctx)) && (count <= 0 || count > maxUserEvents) {
		return maxUserEvents
	}
	return count
}

func streamEvents(ctx context.Context, w http.ResponseWriter, req *http.Request, eventListener *data.EventListener, app *ct.App, objectTypes []string, repo *data.EventRepo) (err error) {
	var appIDs []string
	if app != nil {
		appIDs = []string{app.ID}
	}

	var lastID int64
	if req.Header.Get("Last-Event-Id") != "" {
		lastID, err = strconv.ParseInt(req.Header.Get("Last-Event-Id"), 10, 64)
		if err != nil {
			return ct.ValidationError{Field: "Last-Event-Id", Message: "is invalid"}
		}
	}

	var count int
	if req.FormValue("count") != "" {
		count, err = strconv.Atoi(req.FormValue("count"))
		if err != nil {
			return ct.ValidationError{Field: "count", Message: "is invalid"}
		}
	}

	var objectIDs []string
	if id := req.FormValue("object_id"); id != "" {
		objectIDs = []string{id}
	}
	past := req.FormValue("past")

	hide := hideInternal(ctx, app) || (app == nil && hideInternalToken(ctx))
	l, _ := ctxhelper.LoggerFromContext(ctx)
	log := l.New("fn", "streamEvents", "object_types", objectTypes, "object_ids", objectIDs)

	// Subscribe before the response headers go out: a client that opens the
	// stream and then lists (the router) must get every change made after
	// it has the headers.
	sub, err := eventListener.Subscribe(appIDs, objectTypes, objectIDs)
	if err != nil {
		return err
	}
	defer sub.Close()

	// The listener can be behind: what is stored by now is not sent as new. A
	// comparison of ids would lose events, because an event gets its id before
	// it is committed, so one with a lower id than these can still come (EDGE-101).
	stored, err := repo.LastIDs(maxEventsBehind)
	if err != nil {
		return err
	}
	sent := make(map[int64]struct{}, len(stored))
	for _, id := range stored {
		sent[id] = struct{}{}
	}

	// Tell the client which id the stream starts after (EDGE-94). Events
	// with a larger id come on this stream; the replay below covers those
	// up to now and the subscription the rest. A client that sees no event
	// before the stream drops resumes from this id instead of 0, for which
	// nothing is replayed. A stream that replays from the beginning has no
	// start id.
	switch {
	case lastID > 0:
		w.Header().Set(sse.LastEventIDHeader, strconv.FormatInt(lastID, 10))
	case past != "true":
		var startID int64
		if len(stored) > 0 {
			startID = stored[0]
		}
		w.Header().Set(sse.LastEventIDHeader, strconv.FormatInt(startID, 10))
	}

	ch := make(chan *ct.Event)
	s := sse.NewStream(w, ch, log)
	s.Serve()
	defer func() {
		if err == nil {
			s.Close()
		} else {
			s.CloseWithError(err)
		}
	}()
	defer endWithAccess(ctx, s)()

	if past == "true" || lastID > 0 {
		limit := userEventCount(ctx, count)
		resumes := lastID > 0 && limit != count
		if resumes {
			limit++
		}
		list, err := repo.ListEvents(appIDs, objectTypes, objectIDs, nil, &lastID, limit)
		if err != nil {
			return err
		}
		if resumes && len(list) == limit {
			// A shorter list would hide that some are missing.
			return ct.ValidationError{Field: "Last-Event-Id", Message: fmt.Sprintf("is from before more than %d events of the app: open a new stream", limit-1)}
		}
		// events are in ID DESC order, so iterate in reverse
		for i := len(list) - 1; i >= 0; i-- {
			e := list[i]
			sent[e.ID] = struct{}{}
			if hide && dropInternalEvent(e) {
				continue
			}
			e = presentEvent(ctx, app, e)
			// the SSE writer stops reading ch once the client has gone,
			// so every send must also watch s.Done (CORE-44)
			select {
			case <-s.Done:
				return nil
			case ch <- e:
			}
		}
	}

	for {
		select {
		case <-s.Done:
			return
		case event, ok := <-sub.Events:
			if !ok {
				return sub.Err
			}
			if _, ok := sent[event.ID]; ok {
				delete(sent, event.ID)
				continue
			}
			if hide && dropInternalEvent(event) {
				continue
			}
			select {
			case <-s.Done:
				return nil
			case ch <- presentEvent(ctx, app, event):
			}
		}
	}
}
