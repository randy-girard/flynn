package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	que "github.com/flynn/que-go"
	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/sse"
	"golang.org/x/net/context"
)

type appUpdate map[string]interface{}

func (c *controllerAPI) UpdateApp(ctx context.Context, rw http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)

	var data appUpdate
	if err := httphelper.DecodeJSON(req, &data); err != nil {
		respondWithError(rw, err)
		return
	}

	if v, ok := data["meta"]; ok && v == nil {
		// handle {"meta": null}
		delete(data, "meta")
	}

	if meta, ok := data["meta"]; ok {
		params, _ := ctxhelper.ParamsFromContext(ctx)
		var existing *ct.App
		if params != nil {
			if a, err := c.appRepo.Get(params.ByName("apps_id")); err == nil {
				existing, _ = a.(*ct.App)
			}
		}
		data["meta"] = sanitizeAppMetaUpdate(ctx, existing, meta)
	}

	if err := schema.Validate(data); err != nil {
		respondWithError(rw, err)
		return
	}

	if name, ok := data["name"].(string); ok {
		// An app that has the name keeps it; its owner may still update it.
		current, err := c.appRepo.Get(params.ByName("apps_id"))
		if err == nil && current.(*ct.App).Name != strings.TrimSpace(name) {
			err = c.pluginServiceError(ctx, "app name", name)
		}
		if err != nil {
			respondWithError(rw, err)
			return
		}
	}

	app, err := c.appRepo.UpdateNamed(params.ByName("apps_id"), data, databaseNames(ctx))
	if err != nil {
		respondWithError(rw, err)
		return
	}
	httphelper.JSON(rw, 200, app)
}

func (c *controllerAPI) DeleteApp(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	args, err := json.Marshal(c.getApp(ctx))
	if err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.que.Enqueue(&que.Job{
		Type: "app_deletion",
		Args: args,
	}); err != nil {
		respondWithError(w, err)
		return
	}
	// HTTP 200 with an empty body (same as KillJob / DeleteRoute).
	w.WriteHeader(200)
}

func (c *controllerAPI) ScheduleAppGarbageCollection(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	gc := &ct.AppGarbageCollection{AppID: c.getApp(ctx).ID}
	args, err := json.Marshal(gc)
	if err != nil {
		respondWithError(w, err)
		return
	}

	job := &que.Job{Type: "app_garbage_collection", Args: args}
	if err := c.que.Enqueue(job); err != nil {
		respondWithError(w, err)
		return
	}

	w.WriteHeader(200)
}

func (c *controllerAPI) scheduleAllAppGarbageCollection() {
	list, err := c.appRepo.List()
	if err != nil {
		return
	}
	apps, _ := list.([]*ct.App)
	for _, app := range apps {
		if app == nil {
			continue
		}
		args, err := json.Marshal(&ct.AppGarbageCollection{AppID: app.ID})
		if err != nil {
			continue
		}
		_ = c.que.Enqueue(&que.Job{Type: "app_garbage_collection", Args: args})
	}
}

func (c *controllerAPI) AppLog(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithCancel(ctx)

	opts := logagg.LogOpts{
		Follow: req.FormValue("follow") == "true",
		JobID:  req.FormValue("job_id"),
	}
	if vals, ok := req.Form["process_type"]; ok && len(vals) > 0 {
		opts.ProcessType = &vals[len(vals)-1]
	}
	if streamTypeVals := req.FormValue("stream_types"); streamTypeVals != "" {
		streamTypes := strings.Split(streamTypeVals, ",")
		opts.StreamTypes = make([]logagg.StreamType, len(streamTypes))
		for i, typ := range streamTypes {
			opts.StreamTypes[i] = logagg.StreamType(typ)
		}
	}
	if strLines := req.FormValue("lines"); strLines != "" {
		lines, err := strconv.Atoi(req.FormValue("lines"))
		if err != nil {
			respondWithError(w, err)
			return
		}
		opts.Lines = &lines
	}
	app := c.getApp(ctx)
	hide := hideInternal(ctx, app)
	if hide && opts.ProcessType != nil && hideProcessFromUser(*opts.ProcessType) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		return
	}
	rc, err := c.logaggc.GetLog(app.ID, &opts)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hide {
		rc = filterInternalProcessLogs(rc)
	}
	// Logs-only callers can read the stream, but current release env values
	// (and per-process env) are stripped. app:env:read, cluster-admin, and
	// the cluster key still see the raw lines.
	if !mayReadReleaseEnv(ctx, app) {
		rel, err := c.appRepo.GetRelease(app.ID)
		if err != nil && err != ErrNotFound {
			// Its env values would stay in the log.
			rc.Close()
			respondWithError(w, err)
			return
		}
		if secrets := releaseLogSecrets(rel); len(secrets) > 0 {
			rc = redactLogSecrets(rc, secrets)
		}
	}

	if cn, ok := w.(http.CloseNotifier); ok {
		ch := cn.CloseNotify()
		go func() {
			select {
			case <-ch:
				rc.Close()
			case <-ctx.Done():
			}
		}()
	}
	defer cancel()
	defer rc.Close()

	if !strings.Contains(req.Header.Get("Accept"), "text/event-stream") {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		// Send headers right away if following
		if wf, ok := w.(http.Flusher); ok && opts.Follow {
			wf.Flush()
		}

		defer watchRequest(ctx, func(error) { rc.Close() })()
		fw := httphelper.FlushWriter{Writer: w, Enabled: opts.Follow}
		io.Copy(fw, rc)
		return
	}

	ch := make(chan *ct.SSELogChunk)
	l, _ := ctxhelper.LoggerFromContext(ctx)
	s := sse.NewStream(w, ch, l)
	defer s.Close()
	s.Serve()
	defer endWithAccess(ctx, s)()

	relayLog(ctx, s.Done, ch, rc, l)
}

// relayLog sends the messages of rc to ch until rc ends, or nobody reads ch any more
// (done), or ctx ends. The caller ends ctx after it.
func relayLog(ctx context.Context, done <-chan struct{}, ch chan<- *ct.SSELogChunk, rc io.Reader, l log15.Logger) {
	msgc := make(chan *json.RawMessage)
	go func() {
		defer close(msgc)
		dec := json.NewDecoder(rc)
		for {
			var m json.RawMessage
			if err := dec.Decode(&m); err != nil {
				if err != io.EOF {
					l.Error("decoding logagg stream", err)
				}
				return
			}
			select {
			case msgc <- &m:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case m := <-msgc:
			if m == nil {
				select {
				case ch <- &ct.SSELogChunk{Event: "eof"}:
				case <-done:
				case <-ctx.Done():
				}
				return
			}
			// write to sse
			select {
			case ch <- &ct.SSELogChunk{Event: "message", Data: *m}:
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		case <-done:
			return
		case <-ctx.Done():
			return
		}
	}
}
