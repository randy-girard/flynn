package main

import (
	"context"
	"encoding/json"
	"errors"
	fmt "fmt"
	"net"
	"strings"
	"sync"
	"time"

	middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	log "github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	emptypb "google.golang.org/protobuf/types/known/emptypb"
)

type grpcAPI struct {
	*controllerAPI

	db *postgres.DB
}

// limitBearer applies the same buckets as HTTP. gRPC has no install-key
// form, so a cluster-admin JWT uses that user's bucket. One stream open
// counts once because this runs in the interceptor, not per message.
func (g *grpcAPI) limitBearer(ctx context.Context, tok *authorizer.Token) error {
	if g == nil || g.controllerAPI == nil {
		return nil
	}
	decision := g.limiter.allow(tok)
	if decision.allowed {
		return nil
	}
	if decision.log {
		logRateLimit(decision.class, decision.userID, decision.key)
	}
	_ = grpc.SetHeader(ctx, metadata.Pairs("retry-after", retryAfterHeader(decision.retryAfter)))
	return status.Error(codes.ResourceExhausted, "too many requests, try again later")
}

func (g *grpcAPI) authorizeWithToken(ctx context.Context) (context.Context, *authorizer.Token, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx, nil, grpc.Errorf(codes.Unauthenticated, "metadata missing")
	}

	auth := md["authorization"]
	if len(auth) == 0 || auth[0] == "" {
		return ctx, nil, grpc.Errorf(codes.Unauthenticated, "no Authorization provided")
	}

	token, err := g.authorizer.AuthorizeToken(auth[0])
	if err != nil {
		return ctx, nil, grpc.Errorf(codes.Unauthenticated, "%s", err.Error())
	}
	ctx = ctxhelper.NewContextLogger(ctx, g.logger(ctx).New("auth_token_id", token.ID, "auth_user", token.User))

	return ctx, token, nil
}

// expandToken applies the user row to a login token, as the HTTP middleware
// does: admin comes from users.cluster_admin, a disabled or suspended user or
// account is refused, and a token signed before a password change, or of a
// deleted user, is revoked.
// It runs after limitBearer so it is counted before the user lookup, like
// HTTP.
func (g *grpcAPI) expandToken(ctx context.Context, tok *authorizer.Token) error {
	if g == nil || g.controllerAPI == nil {
		return nil
	}
	if err := g.controllerAPI.expandToken(tok); err != nil {
		if credentialRefused(err) {
			return status.Error(codes.Unauthenticated, err.Error())
		}
		g.logger(ctx).Error("error expanding gRPC token", "err", err)
		return status.Error(codes.Unavailable, "could not check the caller's account, try again")
	}
	if tok != nil && tok.Blocked {
		return status.Error(codes.PermissionDenied, "this account is suspended")
	}
	return nil
}

func (g *grpcAPI) logger(ctx context.Context) log.Logger {
	log, ok := ctxhelper.LoggerFromContext(ctx)
	if !ok {
		log = logger
	}
	return log
}

func (g *grpcAPI) logRequest(ctx context.Context, rpcMethod string) (context.Context, func(context.Context, error)) {
	startTime := time.Now()

	var clientIP string
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		var reqID []string
		if id, ok := ctxhelper.RequestIDFromContext(ctx); ok {
			reqID = []string{id}
		} else {
			reqID = md.Get("x-request-id")
		}
		if len(reqID) == 0 {
			reqID = []string{random.UUID()}
		}
		ctx = ctxhelper.NewContextRequestID(ctx, reqID[0])
		ctx = ctxhelper.NewContextLogger(ctx, g.logger(ctx).New("req_id", reqID[0]))

		xForwardedFor := md.Get("x-forwarded-for")
		if len(xForwardedFor) > 0 {
			clientIPs := strings.Split(xForwardedFor[0], ",")
			if len(clientIPs) > 0 {
				clientIP = strings.TrimSpace(clientIPs[len(clientIPs)-1])
			}
		}
	}
	if clientIP == "" {
		if remoteHost, ok := ctx.Value(ctxKeyRemoteHost).(string); ok {
			clientIP = remoteHost
		}
	}

	g.logger(ctx).Info("gRPC request started", "rpcMethod", rpcMethod, "client_ip", clientIP)
	return ctx, func(ctx context.Context, err error) {
		args := []interface{}{
			"rpcMethod", rpcMethod,
			"duration", time.Since(startTime),
		}
		if err != nil {
			args = append(args, "err", err)
		}
		g.logger(ctx).Info("gRPC request ended", args...)
	}
}

// subscribeEvents subscribes until ctx is done or the subscriber is closed.
func (g *grpcAPI) subscribeEvents(ctx context.Context, appIDs []string, objectTypes []ct.EventType, objectIDs []string) (*data.EventSubscriber, error) {
	eventListener, err := g.maybeStartEventListener()
	if err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	objectTypeStrings := make([]string, len(objectTypes))
	for i, t := range objectTypes {
		objectTypeStrings[i] = string(t)
	}
	sub, err := eventListener.Subscribe(appIDs, objectTypeStrings, objectIDs)
	if err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	context.AfterFunc(ctx, func() { sub.CloseWithError(ctx.Err()) })
	return sub, nil
}

// storedEvents returns the ids of the events that are stored by now. A stream subscribes,
// calls this and then reads its list: the listener can be behind, so these events can still
// come, but the list has them already. A comparison of ids would lose events: see
// streamEvents.
func (g *grpcAPI) storedEvents() (map[int64]struct{}, error) {
	ids, err := g.eventRepo.LastIDs(maxEventsBehind)
	if err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	stored := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		stored[id] = struct{}{}
	}
	return stored, nil
}

func (g *grpcAPI) grpcServer() *grpc.Server {
	s := grpc.NewServer(
		grpc.StatsHandler(&grpcStatsHandler{}),
		grpc.StreamInterceptor(g.streamInterceptor),
		grpc.UnaryInterceptor(g.unaryInterceptor),
	)
	api.RegisterControllerServer(s, g)
	// Register reflection service on gRPC server.
	reflection.Register(s)
	return s
}

type grpcStatsHandler struct{}

func (g *grpcStatsHandler) TagRPC(ctx context.Context, rpcTagInfo *stats.RPCTagInfo) context.Context {
	return ctx
}

func (g *grpcStatsHandler) HandleRPC(context.Context, stats.RPCStats) {
}

const ctxKeyRemoteHost = "remote-host"

func (g *grpcStatsHandler) TagConn(ctx context.Context, connTagInfo *stats.ConnTagInfo) context.Context {
	remoteHost, _, _ := net.SplitHostPort(connTagInfo.RemoteAddr.String())
	ctx = context.WithValue(ctx, ctxKeyRemoteHost, remoteHost)
	return ctx
}

func (g *grpcStatsHandler) HandleConn(context.Context, stats.ConnStats) {
}

func (g *grpcAPI) streamInterceptor(srv interface{}, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	ctx, logRequestEnd := g.logRequest(stream.Context(), info.FullMethod)
	defer func() {
		logRequestEnd(ctx, err)
	}()

	ctx, tok, err := g.authorizeWithToken(stream.Context())
	if err != nil {
		return err
	}
	if err := g.limitBearer(ctx, tok); err != nil {
		return err
	}
	check := g.tokenCheck(tok, false, func(tok *authorizer.Token) bool { return authz.GRPCAllowed(tok, info.FullMethod) })
	if err := g.expandToken(ctx, tok); err != nil {
		return err
	}
	if !authz.GRPCAllowed(tok, info.FullMethod) {
		return status.Error(codes.PermissionDenied, "insufficient scopes for this gRPC method (dashboard app-scoped tokens use controller HTTP)")
	}

	wrappedStream := middleware.WrapServerStream(stream)
	if _, ok := auditGRPCActions[info.FullMethod]; !ok {
		// CreateDeployment, the other branch, is not watched: a deployment
		// that was allowed runs to its end.
		watched, end := context.WithCancelCause(ctx)
		defer end(nil)
		wrappedStream.WrappedContext = watched
		stop := g.watch(check, end)
		err = handler(srv, wrappedStream)
		stop()
		if lost := context.Cause(watched); errors.Is(lost, errAccessLost) {
			return accessLostStatus(lost)
		}
		return err
	}
	wrappedStream.WrappedContext = ctx
	audited := &auditServerStream{ServerStream: wrappedStream}
	if err = handler(srv, audited); err == nil && audited.first != nil {
		g.auditGRPC(tok, info.FullMethod, audited.first)
	}
	return err
}

// accessLostStatus is what expandToken and streamInterceptor would answer a new
// call with.
func accessLostStatus(lost error) error {
	if credentialRefused(lost) {
		return status.Error(codes.Unauthenticated, lost.Error())
	}
	return status.Error(codes.PermissionDenied, lost.Error())
}

// auditServerStream keeps the first request message for auditGRPC.
type auditServerStream struct {
	grpc.ServerStream
	first interface{}
}

func (s *auditServerStream) RecvMsg(m interface{}) error {
	err := s.ServerStream.RecvMsg(m)
	if err == nil && s.first == nil {
		s.first = m
	}
	return err
}

func (g *grpcAPI) unaryInterceptor(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (res interface{}, err error) {
	ctx, logRequestEnd := g.logRequest(ctx, info.FullMethod)
	defer func() {
		logRequestEnd(ctx, err)
	}()

	ctx, tok, err := g.authorizeWithToken(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.limitBearer(ctx, tok); err != nil {
		return nil, err
	}
	if err := g.expandToken(ctx, tok); err != nil {
		return nil, err
	}
	if !authz.GRPCAllowed(tok, info.FullMethod) {
		return nil, status.Error(codes.PermissionDenied, "insufficient scopes for this gRPC method (dashboard app-scoped tokens use controller HTTP)")
	}

	res, err = handler(context.WithValue(ctx, authz.TokenContextKey, tok), req)
	if err == nil {
		g.auditGRPC(tok, info.FullMethod, req)
	}
	return res, err
}

func (g *grpcAPI) Status(context.Context, *emptypb.Empty) (*api.StatusResponse, error) {
	healthy := true
	if err := g.db.Exec("ping"); err != nil {
		healthy = false
	}
	return api.NewStatusResponse(healthy, nil), nil
}

func (g *grpcAPI) listApps(req *api.StreamAppsRequest) ([]*api.App, *data.PageToken, error) {
	pageSize := int(req.GetPageSize())
	pageToken, err := data.ParsePageToken(req.PageToken)
	if err != nil {
		return nil, nil, err
	}

	if pageSize > 0 {
		pageToken.Size = pageSize
	} else {
		pageSize = pageToken.Size
	}

	appIDs := api.ParseIDsFromNameFilters(req.GetNameFilters(), "apps")
	ctApps, nextPageToken, err := g.appRepo.ListPage(data.ListAppOptions{
		PageToken:    *pageToken,
		AppIDs:       appIDs,
		LabelFilters: api.NewControllerLabelFilters(req.GetLabelFilters()),
	})
	if err != nil {
		return nil, nil, err
	}

	if pageSize == 0 {
		pageSize = len(ctApps)
	}

	if len(appIDs) == 0 {
		appIDs = nil
	}

	apps := make([]*api.App, 0, pageSize)
	n := 0
	for _, a := range ctApps {
		apps = append(apps, api.NewApp(a))
		n++

		if n == pageSize {
			break
		}
	}

	return apps, nextPageToken, nil
}

func (g *grpcAPI) StreamApps(req *api.StreamAppsRequest, stream api.Controller_StreamAppsServer) error {
	unary := !(req.StreamUpdates || req.StreamCreates)

	var sub *data.EventSubscriber
	var stored map[int64]struct{}
	if !unary {
		appIDs := api.ParseIDsFromNameFilters(req.GetNameFilters(), "apps")
		var err error
		sub, err = g.subscribeEvents(stream.Context(), appIDs, []ct.EventType{ct.EventTypeApp, ct.EventTypeAppDeletion, ct.EventTypeAppRelease}, nil)
		if err != nil {
			return api.NewError(err, "%s", err.Error())
		}
		defer sub.Close()
		if stored, err = g.storedEvents(); err != nil {
			return err
		}
	}

	apps, nextPageToken, err := g.listApps(req)
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}

	stream.Send(&api.StreamAppsResponse{
		Apps:          apps,
		NextPageToken: nextPageToken.String(),
		PageComplete:  true,
	})

	if sub == nil {
		return nil
	}

	maybeSendApp := func(event *ct.Event, app *api.App) {
		shouldSend := false
		if (req.StreamCreates && event.Op == ct.EventOpCreate) || (req.StreamUpdates && event.Op == ct.EventOpUpdate) || (req.StreamUpdates && event.ObjectType == ct.EventTypeAppRelease) {
			shouldSend = api.MatchLabelFilters(app.Labels, req.GetLabelFilters())
		}
		if shouldSend {
			stream.Send(&api.StreamAppsResponse{
				Apps: []*api.App{app},
			})
		}
	}

outer:
	for {
		select {
		case event, ok := <-sub.Events:
			if !ok {
				err = sub.Err
				break outer
			}
			if _, ok := stored[event.ID]; ok {
				delete(stored, event.ID)
				continue // the list has it
			}
			switch event.ObjectType {
			case ct.EventTypeApp:
				var ctApp *ct.App
				if err := json.Unmarshal(event.Data, &ctApp); err != nil {
					logger.Error("error unmarshalling event", "rpcMethod", "StreamApps", "event_id", event.ID, "error", err)
					continue
				}
				maybeSendApp(event, api.NewApp(ctApp))
			case ct.EventTypeAppDeletion:
				if !req.StreamUpdates {
					continue
				}
				var ctAppDeletionEvent *ct.AppDeletionEvent
				if err := json.Unmarshal(event.Data, &ctAppDeletionEvent); err != nil {
					logger.Error("error unmarshalling app deletion event", "rpcMethod", "StreamApps", "event_id", event.ID, "error", err)
					continue
				}
				if ctAppDeletionEvent.AppDeletion == nil {
					continue
				}
				app := api.NewApp(&ct.App{ID: ctAppDeletionEvent.AppDeletion.AppID})
				app.DeleteTime = api.NewTimestamp(event.CreatedAt)
				stream.Send(&api.StreamAppsResponse{
					Apps: []*api.App{app},
				})
			case ct.EventTypeAppRelease:
				if !req.StreamUpdates {
					continue
				}
				ctApp, err := g.appRepo.Get(event.AppID)
				if err != nil {
					logger.Error("error fetching app", "rpcMethod", "StreamApps", "app_id", event.AppID, "error", err)
					continue
				}
				maybeSendApp(event, api.NewApp(ctApp.(*ct.App)))
			}
		case <-stream.Context().Done():
			err = stream.Context().Err()
			break outer
		}
	}
	if err != nil {
		err = api.NewError(err, "%s", err.Error())
	}
	return err
}

func (g *grpcAPI) UpdateApp(ctx context.Context, req *api.UpdateAppRequest) (*api.App, error) {
	app := req.App
	data := map[string]interface{}{
		"meta": app.Labels,
	}

	if app.Strategy != "" {
		data["strategy"] = app.Strategy
	}

	if app.DeployTimeout > 0 {
		data["deploy_timeout"] = app.DeployTimeout
	}

	if mask := req.GetUpdateMask(); mask != nil {
		if paths := mask.GetPaths(); len(paths) > 0 {
			maskedData := make(map[string]interface{}, len(paths))
			for _, path := range paths {
				if path == "labels" {
					path = "meta"
				}
				if v, ok := data[path]; ok {
					maskedData[path] = v
				}
			}
			data = maskedData
		}
	}

	ctApp, err := g.appRepo.Update(api.ParseIDFromName(app.Name, "apps"), data)
	if err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	return api.NewApp(ctApp.(*ct.App)), nil
}

func (g *grpcAPI) createScale(req *api.CreateScaleRequest) (*api.ScaleRequest, error) {
	appID := api.ParseIDFromName(req.Parent, "apps")
	releaseID := api.ParseIDFromName(req.Parent, "releases")
	processes := parseDeploymentProcesses(req.Processes)
	tags := parseDeploymentTags(req.Tags)
	// An empty process map stores the existing counts. Only a real process
	// change goes through the same quota check as PutScaleRequest.
	// CreateDeployment calls createScale again after the deploy completes.
	if len(req.Processes) > 0 {
		if err := g.enforceCreateScale(appID, releaseID, processes, tags, req.Tags != nil); err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
	}

	sub, err := g.subscribeEvents(context.Background(), []string{appID}, []ct.EventType{ct.EventTypeScaleRequest, ct.EventTypeScaleRequestCancelation}, nil)
	if err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	defer sub.Close()

	scaleReq := &ct.ScaleRequest{
		AppID:     appID,
		ReleaseID: releaseID,
		State:     ct.ScaleRequestStatePending,
	}
	if processes != nil {
		scaleReq.NewProcesses = &processes
	}
	if tags != nil {
		scaleReq.NewTags = &tags
	}
	if _, err := g.formationRepo.AddScaleRequest(scaleReq, false); err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}

	timeout := time.After(ct.DefaultScaleTimeout)
outer:
	for {
		select {
		case event, ok := <-sub.Events:
			if !ok {
				break outer
			}
			switch event.ObjectType {
			case ct.EventTypeScaleRequest, ct.EventTypeScaleRequestCancelation:
				var req ct.ScaleRequest
				if err := json.Unmarshal(event.Data, &req); err != nil {
					continue
				}
				if req.ID != scaleReq.ID {
					continue
				}
				switch req.State {
				case ct.ScaleRequestStateCancelled:
					return nil, status.Error(codes.Canceled, "scale request canceled")
				case ct.ScaleRequestStateComplete:
					break outer
				}
			}
		case <-timeout:
			return nil, status.Errorf(codes.DeadlineExceeded, "timed out waiting for scale to complete (waited %.f seconds)", ct.DefaultScaleTimeout.Seconds())
		}
	}

	if err := sub.Err; err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}

	return api.NewScaleRequest(scaleReq), nil
}

func (g *grpcAPI) CreateScale(ctx context.Context, req *api.CreateScaleRequest) (*api.ScaleRequest, error) {
	return g.createScale(req)
}

func (g *grpcAPI) StreamScales(req *api.StreamScalesRequest, stream api.Controller_StreamScalesServer) error {
	unary := !(req.StreamUpdates || req.StreamCreates)

	pageSize := int(req.PageSize)
	pageToken, err := data.ParsePageToken(req.PageToken)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid page token: %q", req.PageToken)
	}

	if pageSize > 0 {
		pageToken.Size = pageSize
	} else {
		pageSize = pageToken.Size
	}

	appIDs := api.ParseIDsFromNameFilters(req.NameFilters, "apps")
	releaseIDs := api.ParseIDsFromNameFilters(req.NameFilters, "releases")
	scaleIDs := api.ParseIDsFromNameFilters(req.NameFilters, "scales")

	streamAppIDs := appIDs
	streamScaleIDs := scaleIDs
	if len(releaseIDs) > 0 {
		// we can't filter releaseIDs in the subscription, so don't filter anything
		streamAppIDs = nil
		streamScaleIDs = nil
	}
	sub, err := g.subscribeEvents(stream.Context(), streamAppIDs, []ct.EventType{ct.EventTypeScaleRequest, ct.EventTypeScaleRequestCancelation}, streamScaleIDs)
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	defer sub.Close()
	stored, err := g.storedEvents()
	if err != nil {
		return err
	}

	// get all events up until now
	stateFilters := make([]ct.ScaleRequestState, 0, len(req.StateFilters))
	for _, state := range req.StateFilters {
		stateFilters = append(stateFilters, state.ControllerType())
	}
	list, nextPageToken, err := g.formationRepo.ListScaleRequests(data.ListScaleRequestOptions{
		PageToken:    *pageToken,
		AppIDs:       appIDs,
		ReleaseIDs:   releaseIDs,
		ScaleIDs:     scaleIDs,
		StateFilters: stateFilters,
	})
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	scaleRequests := make([]*api.ScaleRequest, 0, len(list))
	for _, ctScale := range list {
		scaleRequests = append(scaleRequests, api.NewScaleRequest(ctScale))
	}
	stream.Send(&api.StreamScalesResponse{
		ScaleRequests: scaleRequests,
		PageComplete:  true,
		NextPageToken: nextPageToken.String(),
	})

	if unary {
		return nil
	}

	stateFilterMap := make(map[api.ScaleRequestState]struct{}, len(req.StateFilters))
	for _, state := range req.StateFilters {
		stateFilterMap[state] = struct{}{}
	}

	releaseIDsMap := make(map[string]struct{}, len(releaseIDs))
	for _, releaseID := range releaseIDs {
		releaseIDsMap[releaseID] = struct{}{}
	}

	appIDsMap := make(map[string]struct{}, len(appIDs))
	for _, appID := range appIDs {
		appIDsMap[appID] = struct{}{}
	}

	scaleIDsMap := make(map[string]struct{}, len(scaleIDs))
	for _, scaleID := range scaleIDs {
		scaleIDsMap[scaleID] = struct{}{}
	}

	unmarshalScaleRequest := func(event *ct.Event) (*api.ScaleRequest, error) {
		var ctReq *ct.ScaleRequest
		if err := json.Unmarshal(event.Data, &ctReq); err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
		return api.NewScaleRequest(ctReq), nil
	}

	// stream new events as they are created
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			event, ok := <-sub.Events
			if !ok {
				break
			}

			if _, ok := stored[event.ID]; ok {
				delete(stored, event.ID)
				continue // the list has it
			}

			if !((req.StreamCreates && event.Op == ct.EventOpCreate) || (req.StreamUpdates && event.Op == ct.EventOpUpdate)) {
				// EventOp doesn't match the stream type
				continue
			}

			scale, err := unmarshalScaleRequest(event)
			if err != nil {
				logger.Error("error unmarshalling event", "rpcMethod", "StreamScales", "event_id", event.ID, "error", err)
				continue
			}

			if len(stateFilterMap) > 0 {
				if _, ok := stateFilterMap[scale.State]; !ok {
					continue
				}
			}

			releaseIDMatches := false
			if len(releaseIDsMap) > 0 {
				if _, ok := releaseIDsMap[api.ParseIDFromName(scale.Name, "releases")]; ok {
					releaseIDMatches = true
				}
			}

			appIDMatches := false
			if len(appIDsMap) > 0 {
				if _, ok := appIDsMap[api.ParseIDFromName(scale.Name, "apps")]; ok {
					appIDMatches = true
				}
			}

			scaleIDMatches := false
			if len(scaleIDsMap) > 0 {
				if _, ok := scaleIDsMap[api.ParseIDFromName(scale.Name, "scales")]; ok {
					scaleIDMatches = true
				}
			}

			if !(releaseIDMatches || appIDMatches || scaleIDMatches) {
				if len(releaseIDsMap) > 0 || len(appIDsMap) > 0 || len(scaleIDsMap) > 0 {
					continue
				}
			}

			stream.Send(&api.StreamScalesResponse{
				ScaleRequests: []*api.ScaleRequest{scale},
			})
		}
	}()
	wg.Wait()

	return maybeError(sub.Err)
}

func (g *grpcAPI) StreamReleases(req *api.StreamReleasesRequest, stream api.Controller_StreamReleasesServer) error {
	unary := !(req.StreamUpdates || req.StreamCreates)
	pageToken, err := data.ParsePageToken(req.PageToken)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid page token: %q", req.PageToken)
	}
	pageSize := int(req.PageSize)
	if pageSize > 0 {
		pageToken.Size = pageSize
	} else {
		pageSize = pageToken.Size
	}
	appIDs := api.ParseIDsFromNameFilters(req.NameFilters, "apps")
	releaseIDs := api.ParseIDsFromNameFilters(req.NameFilters, "releases")

	sub, err := g.subscribeEvents(stream.Context(), appIDs, []ct.EventType{ct.EventTypeRelease}, releaseIDs)
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	defer sub.Close()
	stored, err := g.storedEvents()
	if err != nil {
		return err
	}

	// get all releases up until now
	ctReleases, nextPageToken, err := g.releaseRepo.ListPage(data.ListReleaseOptions{
		PageToken:    *pageToken,
		AppIDs:       appIDs,
		ReleaseIDs:   releaseIDs,
		LabelFilters: api.NewControllerLabelFilters(req.GetLabelFilters()),
	})
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	releases := make([]*api.Release, 0, len(ctReleases))
	for _, ctRelease := range ctReleases {
		r := api.NewRelease(ctRelease)
		if !api.MatchLabelFilters(r.Labels, req.GetLabelFilters()) {
			continue
		}
		releases = append(releases, r)
	}

	stream.Send(&api.StreamReleasesResponse{
		Releases:      releases,
		NextPageToken: nextPageToken.String(),
		PageComplete:  true,
	})

	if unary {
		return nil
	}

	unmarshalRelease := func(event *ct.Event) (*api.Release, error) {
		var ctRelease *ct.Release
		if err := json.Unmarshal(event.Data, &ctRelease); err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
		return api.NewRelease(ctRelease), nil
	}

	maybeAcceptRelease := func(event *ct.Event) (release *api.Release, accepted bool) {
		r, err := unmarshalRelease(event)
		if err != nil {
			logger.Error("error unmarshalling event", "rpcMethod", "StreamReleases", "event_id", event.ID, "error", err)
			return
		}

		if !api.MatchLabelFilters(r.Labels, req.GetLabelFilters()) {
			return
		}

		return r, true
	}

	// stream new events as they are created
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			event, ok := <-sub.Events
			if !ok {
				break
			}

			if _, ok := stored[event.ID]; ok {
				delete(stored, event.ID)
				continue // the list has it
			}

			if release, ok := maybeAcceptRelease(event); ok {
				stream.Send(&api.StreamReleasesResponse{
					Releases: []*api.Release{release},
				})
			}
		}
	}()
	wg.Wait()

	return maybeError(sub.Err)
}

func (g *grpcAPI) CreateRelease(ctx context.Context, req *api.CreateReleaseRequest) (*api.Release, error) {
	ctRelease := req.Release.ControllerType()
	ctRelease.AppID = api.ParseIDFromName(req.Parent, "apps")
	if ctRelease.AppID != "" {
		a, err := g.appRepo.Get(ctRelease.AppID)
		if err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
		if err := g.releaseServiceError(ctx, a.(*ct.App), ctRelease); err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
		if err := g.enforceClusterPolicy(a.(*ct.App), ctRelease); err != nil {
			return nil, api.NewError(err, "%s", err.Error())
		}
	}
	if err := g.releaseRepo.Add(ctRelease); err != nil {
		return nil, api.NewError(err, "%s", err.Error())
	}
	return api.NewRelease(ctRelease), nil
}

func (g *grpcAPI) listDeployments(req *api.StreamDeploymentsRequest) ([]*api.ExpandedDeployment, *data.PageToken, error) {
	pageToken, err := data.ParsePageToken(req.PageToken)
	if err != nil {
		return nil, nil, err
	}
	if req.PageSize > 0 {
		pageToken.Size = int(req.PageSize)
	}
	statusFilters := make([]string, 0, len(req.StatusFilters))
	for _, status := range req.StatusFilters {
		statusFilters = append(statusFilters, status.ControllerType())
	}
	typeFilters := make([]ct.ReleaseType, 0, len(req.TypeFilters))
	for _, t := range req.TypeFilters {
		var ctReleaseType ct.ReleaseType
		switch t {
		case api.ReleaseType_CODE:
			ctReleaseType = ct.ReleaseTypeCode
			break
		case api.ReleaseType_CONFIG:
			ctReleaseType = ct.ReleaseTypeConfig
			break
		default:
			ctReleaseType = ct.ReleaseTypeAny
		}
		if ctReleaseType == ct.ReleaseTypeAny {
			typeFilters = []ct.ReleaseType{}
			break
		}
		typeFilters = append(typeFilters, ctReleaseType)
	}
	ctExpandedDeployments, nextPageToken, err := g.deploymentRepo.ListPage(data.ListDeploymentOptions{
		PageToken:     *pageToken,
		AppIDs:        api.ParseIDsFromNameFilters(req.NameFilters, "apps"),
		DeploymentIDs: api.ParseIDsFromNameFilters(req.NameFilters, "deployments"),
		StatusFilters: statusFilters,
		TypeFilters:   typeFilters,
	})
	if err != nil {
		return nil, nil, err
	}

	deployments := make([]*api.ExpandedDeployment, 0, len(ctExpandedDeployments))
	for _, d := range ctExpandedDeployments {
		deployments = append(deployments, api.NewExpandedDeployment(d))
	}
	return deployments, nextPageToken, nil
}

func (g *grpcAPI) StreamDeployments(req *api.StreamDeploymentsRequest, stream api.Controller_StreamDeploymentsServer) error {
	unary := !(req.StreamUpdates || req.StreamCreates)

	appIDs := api.ParseIDsFromNameFilters(req.NameFilters, "apps")
	deploymentIDs := api.ParseIDsFromNameFilters(req.NameFilters, "deployments")

	var deploymentsMtx sync.RWMutex
	var deployments []*api.ExpandedDeployment
	var nextPageToken *data.PageToken
	refreshDeployments := func() error {
		deploymentsMtx.Lock()
		defer deploymentsMtx.Unlock()
		var err error
		deployments, nextPageToken, err = g.listDeployments(req)
		return err
	}

	sendResponse := func() {
		deploymentsMtx.RLock()
		stream.Send(&api.StreamDeploymentsResponse{
			Deployments:   deployments,
			PageComplete:  true,
			NextPageToken: nextPageToken.String(),
		})
		deploymentsMtx.RUnlock()
	}

	// subscribe before the list is read: a change between the two would be lost
	var sub *data.EventSubscriber
	var stored map[int64]struct{}
	if !unary {
		var err error
		sub, err = g.subscribeEvents(stream.Context(), appIDs, []ct.EventType{ct.EventTypeDeployment}, deploymentIDs)
		if err != nil {
			return api.NewError(err, "%s", err.Error())
		}
		defer sub.Close()
		if stored, err = g.storedEvents(); err != nil {
			return err
		}
	}

	if err := refreshDeployments(); err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	sendResponse()

	if unary {
		return nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		typeMatcher := api.NewReleaseTypeMatcher(req.TypeFilters)
		for {
			event, ok := <-sub.Events
			if !ok {
				break
			}

			if _, ok := stored[event.ID]; ok {
				delete(stored, event.ID)
				continue // the list has it
			}

			if !((req.StreamCreates && event.Op == ct.EventOpCreate) || (req.StreamUpdates && event.Op == ct.EventOpUpdate)) {
				// EventOp doesn't match the stream type
				continue
			}

			var deploymentEvent *ct.DeploymentEvent
			if err := json.Unmarshal(event.Data, &deploymentEvent); err != nil {
				logger.Error("error unmarshalling event", "rpcMethod", "StreamDeployments", "error", err)
				continue
			}
			ctd, err := g.deploymentRepo.GetExpanded(event.ObjectID)
			if err != nil {
				logger.Error("error fetching deployment for event", "rpcMethod", "StreamDeployments", "deployment_id", event.ObjectID, "error", err)
				continue
			}
			ctd.Status = deploymentEvent.Status
			d := api.NewExpandedDeployment(ctd)

			if !typeMatcher.Match(d.Type) {
				continue
			}

			if len(req.StatusFilters) > 0 {
				statusMatched := false
				for _, status := range req.StatusFilters {
					if status == d.Status {
						statusMatched = true
						break
					}
				}
				if !statusMatched {
					continue
				}
			}

			stream.Send(&api.StreamDeploymentsResponse{
				Deployments: []*api.ExpandedDeployment{d},
			})
		}
	}()
	wg.Wait()

	return maybeError(sub.Err)
}

func parseDeploymentTags(from map[string]*api.DeploymentProcessTags) map[string]map[string]string {
	to := make(map[string]map[string]string, len(from))
	for k, v := range from {
		to[k] = v.Tags
	}
	return to
}

// enforceCreateScale applies the memory quota before AddScaleRequest.
// Suspension to zero does not come through here.
func (g *grpcAPI) enforceCreateScale(appID, releaseID string, processes map[string]int, tags map[string]map[string]string, applyTags bool) error {
	if g == nil || g.controllerAPI == nil || g.appRepo == nil || g.releaseRepo == nil {
		return nil
	}
	raw, err := g.appRepo.Get(appID)
	if err != nil {
		return err
	}
	app, _ := raw.(*ct.App)
	if err := g.validateFormationScale(app, processes); err != nil {
		return err
	}
	if g.tenancy == nil || app == nil || app.OwnerAccount == "" {
		return nil
	}
	rawRel, err := g.releaseRepo.Get(releaseID)
	if err != nil {
		return err
	}
	release, _ := rawRel.(*ct.Release)
	if release == nil {
		return ct.ValidationError{Field: "release", Message: "release is required"}
	}
	return g.enforceScale(context.Background(), app, release, existingProcesses(g.controllerAPI, appID, releaseID), processes, tags, applyTags)
}

func parseDeploymentProcesses(from map[string]int32) map[string]int {
	to := make(map[string]int, len(from))
	for k, v := range from {
		to[k] = int(v)
	}
	return to
}

func (g *grpcAPI) CreateDeployment(req *api.CreateDeploymentRequest, ds api.Controller_CreateDeploymentServer) error {
	appID := api.ParseIDFromName(req.Parent, "apps")
	releaseID := api.ParseIDFromName(req.Parent, "releases")
	rawApp, err := g.appRepo.Get(appID)
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	if err := g.enforceDeploy(rawApp.(*ct.App), releaseID); err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	d, err := g.deploymentRepo.Add(appID, releaseID)
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}

	// Wait for deployment to complete and perform scale

	// Not ds.Context(): the scale below has to follow also when the client has
	// gone.
	sub, err := g.subscribeEvents(context.Background(), []string{appID}, []ct.EventType{ct.EventTypeDeployment}, []string{d.ID})
	if err != nil {
		return api.NewError(err, "%s", err.Error())
	}
	defer sub.Close()

	for {
		event, ok := <-sub.Events
		if !ok {
			break
		}
		if event.ObjectType != "deployment" {
			continue
		}
		var de *ct.DeploymentEvent
		if err := json.Unmarshal(event.Data, &de); err != nil {
			logger.Error("failed to unmarshal deployment event", "event_id", event.ID, "deployment_id", event.ObjectID, "error", err)
			continue
		}

		// Scale release to requested processes/tags once deployment is complete
		if de.Status == "complete" {
			if sr := req.ScaleRequest; sr != nil {
				if _, err := g.createScale(&api.CreateScaleRequest{
					Parent:    fmt.Sprintf("apps/%s/releases/%s", de.AppID, de.ReleaseID),
					Processes: sr.Processes,
					Tags:      sr.Tags,
				}); err != nil {
					return err
				}
			}
		}

		ds.Send(&api.DeploymentEvent{
			Parent:     fmt.Sprintf("apps/%s/deployments/%s", de.AppID, de.DeploymentID),
			JobType:    de.JobType,
			JobState:   api.NewJobState(de.JobState),
			Error:      de.Error,
			CreateTime: api.NewTimestamp(event.CreatedAt),
		})

		if de.Status == "failed" {
			return status.Errorf(codes.FailedPrecondition, "%s", de.Error)
		}
		if de.Status == "complete" {
			break
		}
	}

	return maybeError(sub.Err)
}

func maybeError(err error) error {
	if err == nil {
		return nil
	}
	return api.NewError(err, "%s", err.Error())
}
