package main

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// The log sinks of one app, for its users (CORE-90). A user makes one of the kind app_syslog,
// for which the hosts check all that a user could misuse: see logmux.AppSink. A cluster admin
// can make one of the kind syslog here, as with POST /sinks.

// CreateAppSink adds a log sink to the app.
func (c *controllerAPI) CreateAppSink(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	if err := c.rejectAppIfSuspended(app); err != nil {
		respondWithError(w, err)
		return
	}
	tok := authz.TokenFromContext(ctx)
	var sink ct.Sink
	if err := httphelper.DecodeJSON(req, &sink); err != nil {
		respondWithError(w, err)
		return
	}
	if sink.AppID != "" && sink.AppID != app.ID {
		respondWithError(w, ct.ValidationError{Field: "app_id", Message: "is not the app of this request"})
		return
	}
	if sink.Kind == "" {
		sink.Kind = ct.SinkKindSyslog
	}
	if tok.HasClusterAdmin() && sink.Kind != ct.SinkKindAppSyslog {
		sink.AppID = app.ID
		if err := schema.Validate(&sink); err != nil {
			respondWithError(w, err)
			return
		}
	} else {
		if authz.IsBuildCredential(tok) {
			httphelper.Forbidden(w, "a build cannot add a log sink")
			return
		}
		// AppLog takes the values of the env out for a caller who may not read them. A sink
		// sends the lines as they are.
		if !mayReadReleaseEnv(ctx, app) {
			httphelper.Forbidden(w, "a log sink needs "+authz.PermAppEnvRead+" too: the log can show values of the env")
			return
		}
		if sink.Kind != ct.SinkKindSyslog && sink.Kind != ct.SinkKindAppSyslog {
			respondWithError(w, ct.ValidationError{Field: "kind", Message: "must be syslog"})
			return
		}
		cfg, err := ct.ParseAppSyslogConfig(sink.Config)
		if err != nil {
			respondWithError(w, err)
			return
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			respondWithError(w, err)
			return
		}
		// Nothing else of the request counts.
		config := json.RawMessage(data)
		sink = ct.Sink{Kind: ct.SinkKindAppSyslog, AppID: app.ID, Config: &config}
	}
	if err := c.sinkRepo.Add(&sink); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, sink.WithoutSecrets())
}

// GetAppSinks lists the log sinks of the app.
func (c *controllerAPI) GetAppSinks(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	sinks, err := c.appSinks(ctx)
	if err != nil {
		respondWithError(w, err)
		return
	}
	out := make([]*ct.Sink, len(sinks))
	for i, sink := range sinks {
		out[i] = sink.WithoutSecrets()
	}
	httphelper.JSON(w, 200, out)
}

// DeleteAppSink removes a log sink of the app.
func (c *controllerAPI) DeleteAppSink(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	if authz.IsBuildCredential(authz.TokenFromContext(ctx)) {
		httphelper.Forbidden(w, "a build cannot remove a log sink")
		return
	}
	sinks, err := c.appSinks(ctx)
	if err != nil {
		respondWithError(w, err)
		return
	}
	params, _ := ctxhelper.ParamsFromContext(ctx)
	i := slices.IndexFunc(sinks, func(s *ct.Sink) bool { return s.ID == params.ByName("sink_id") })
	if i < 0 {
		respondWithError(w, ErrNotFound)
		return
	}
	if err := c.sinkRepo.Remove(sinks[i].ID); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, sinks[i].WithoutSecrets())
}

// appSinks is the sinks of the app that the caller can see. One that a cluster admin made is
// not for its users: its target can be inside of the network.
func (c *controllerAPI) appSinks(ctx context.Context) ([]*ct.Sink, error) {
	sinks, err := c.sinkRepo.MarkUnreadable().ListApp(c.getApp(ctx).ID)
	if err != nil || authz.TokenFromContext(ctx).HasClusterAdmin() {
		return sinks, err
	}
	return slices.DeleteFunc(sinks, func(s *ct.Sink) bool { return s.Kind != ct.SinkKindAppSyslog }), nil
}

// omitEventSinkSecret is for a caller who is no cluster admin: see appSinks.
func omitEventSinkSecret(e *ct.Event) *ct.Event {
	if e == nil || e.ObjectType != ct.EventTypeSink && e.ObjectType != ct.EventTypeSinkDeletion {
		return e
	}
	var sink ct.Sink
	if json.Unmarshal(e.Data, &sink) != nil || sink.Kind != ct.SinkKindAppSyslog {
		sink = ct.Sink{ID: sink.ID, Kind: sink.Kind, AppID: sink.AppID}
	}
	cp := *e
	cp.Data, _ = json.Marshal(sink.WithoutSecrets())
	return &cp
}
