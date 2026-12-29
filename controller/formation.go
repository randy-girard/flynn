package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/schema"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/sse"
	"golang.org/x/net/context"
)

func (c *controllerAPI) PutFormation(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	app := c.getApp(ctx)
	release, err := c.appReleaseFromPath(ctx, app)
	if err != nil {
		respondWithError(w, err)
		return
	}

	formation := &ct.Formation{}
	if err = httphelper.DecodeJSON(r, formation); err != nil {
		respondWithError(w, err)
		return
	}

	if len(release.ArtifactIDs) == 0 {
		respondWithError(w, ct.ValidationError{Message: "release is not deployable"})
		return
	}

	formation.AppID = app.ID
	formation.ReleaseID = release.ID

	if formation.Processes != nil {
		var existing map[string]int
		if f, err := c.formationRepo.Get(app.ID, release.ID); err == nil {
			existing = f.Processes
		}
		formation.Processes = lockInternalProcessCounts(existing, formation.Processes)
	}

	if err = schema.Validate(formation); err != nil {
		respondWithError(w, err)
		return
	}
	if err = c.validateFormationScale(app, formation.Processes); err != nil {
		respondWithError(w, err)
		return
	}
	cur := existingFormation(c, app.ID, release.ID)
	if err = c.enforceUserScalePolicy(ctx, cur, formation.Processes, formation.Tags); err != nil {
		respondWithError(w, err)
		return
	}
	// A nil process map is stored as every release type at 0. Do that before
	// the quota check so memory sees the formation that will be saved.
	// lockInternalProcessCounts already ran only when the client sent counts.
	if formation.Processes == nil {
		formation.Processes = make(map[string]int, len(release.Processes))
		for typ := range release.Processes {
			formation.Processes[typ] = 0
		}
	}
	if err = c.enforceScale(ctx, app, release, existingProcesses(c, app.ID, release.ID), formation.Processes, formation.Tags, true); err != nil {
		respondWithError(w, err)
		return
	}

	req := newScaleRequest(formation, release)
	req, err = c.formationRepo.AddScaleRequest(req, false)
	if err != nil {
		respondWithError(w, err)
		return
	}
	out := scaleRequestAsFormation(req)
	if hideInternal(ctx, app) {
		out = redactFormation(out)
	}
	httphelper.JSON(w, 200, out)
}

func (c *controllerAPI) PutScaleRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	app := c.getApp(ctx)
	release, err := c.appReleaseFromPath(ctx, app)
	if err != nil {
		respondWithError(w, err)
		return
	}

	var req ct.ScaleRequest
	if err := httphelper.DecodeJSON(r, &req); err != nil {
		respondWithError(w, err)
		return
	}
	req.AppID = app.ID
	req.ReleaseID = release.ID

	if req.NewProcesses != nil {
		var existing map[string]int
		if f, err := c.formationRepo.Get(app.ID, release.ID); err == nil {
			existing = f.Processes
		}
		merged := lockInternalProcessCounts(existing, *req.NewProcesses)
		req.NewProcesses = &merged
	}

	if err := schema.Validate(req); err != nil {
		respondWithError(w, err)
		return
	}
	cur := existingFormation(c, app.ID, release.ID)
	// For another state only the state is stored. The scheduler says that a scale is done, also when the
	// account is above its quota.
	if req.NewProcesses != nil && req.State == ct.ScaleRequestStatePending {
		if err := c.validateFormationScale(app, *req.NewProcesses); err != nil {
			respondWithError(w, err)
			return
		}
		var tagOverlay map[string]map[string]string
		applyTags := req.NewTags != nil
		if applyTags {
			tagOverlay = *req.NewTags
		}
		if err := c.enforceScale(ctx, app, release, existingProcesses(c, app.ID, release.ID), *req.NewProcesses, tagOverlay, applyTags); err != nil {
			respondWithError(w, err)
			return
		}
	}
	var newProcs map[string]int
	if req.NewProcesses != nil {
		newProcs = *req.NewProcesses
	}
	var newTags map[string]map[string]string
	if req.NewTags != nil {
		newTags = *req.NewTags
	}
	if err := c.enforceUserScalePolicy(ctx, cur, newProcs, newTags); err != nil {
		respondWithError(w, err)
		return
	}

	if req.State == ct.ScaleRequestStatePending {
		_, err = c.formationRepo.AddScaleRequest(&req, false)
	} else {
		err = c.formationRepo.UpdateScaleRequest(&req)
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideInternal(ctx, app) {
		req = *redactScaleRequest(&req)
	}
	httphelper.JSON(w, 200, &req)
}

func (c *controllerAPI) GetFormation(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)

	app := c.getApp(ctx)
	releaseID := params.ByName("releases_id")
	if req.URL.Query().Get("expand") == "true" {
		formation, err := c.formationRepo.GetExpanded(app.ID, releaseID, false)
		if err != nil {
			respondWithError(w, err)
			return
		}
		httphelper.JSON(w, 200, presentExpandedFormation(ctx, formation))
		return
	}

	formation, err := c.formationRepo.Get(app.ID, releaseID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideInternal(ctx, app) {
		formation = redactFormation(formation)
	}
	httphelper.JSON(w, 200, formation)
}

func (c *controllerAPI) DeleteFormation(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	app := c.getApp(ctx)
	release, err := c.appReleaseFromPath(ctx, app)
	if err != nil {
		respondWithError(w, err)
		return
	}
	formation, err := c.formationRepo.Get(app.ID, release.ID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	formation.Processes = nil
	req := newScaleRequest(formation, release)
	if _, err := c.formationRepo.AddScaleRequest(req, true); err != nil {
		respondWithError(w, err)
		return
	}
	w.WriteHeader(200)
}

func (c *controllerAPI) ListFormations(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	list, err := c.formationRepo.List(app.ID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideInternal(ctx, app) {
		list = redactFormations(list)
	}
	httphelper.JSON(w, 200, list)
}

func (c *controllerAPI) GetFormations(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	if strings.Contains(req.Header.Get("Accept"), "text/event-stream") {
		c.streamFormations(ctx, w, req)
		return
	}

	if req.URL.Query().Get("active") == "true" {
		list, err := c.formationsFor(req).ListActive()
		if err != nil {
			respondWithError(w, err)
			return
		}
		httphelper.JSON(w, 200, presentExpandedFormations(ctx, list))
		return
	}

	// don't return a list of all formations, there will be lots of them
	// and no components currently need such a list
	httphelper.ValidationError(w, "", "must either request a stream or only active formations")
}

// marksUnreadable is true for a client that keeps what it has of a row whose secret cannot be
// decrypted: see ct.UnreadableHeader.
func marksUnreadable(req *http.Request) bool {
	return req.Header.Get(ct.UnreadableHeader) == "true"
}

func (c *controllerAPI) formationsFor(req *http.Request) *data.FormationRepo {
	if marksUnreadable(req) {
		return c.formationRepo.MarkUnreadable()
	}
	return c.formationRepo
}

func (c *controllerAPI) streamFormations(ctx context.Context, w http.ResponseWriter, req *http.Request) (err error) {
	l, _ := ctxhelper.LoggerFromContext(ctx)
	ch := make(chan *ct.ExpandedFormation)
	stream := sse.NewStream(w, ch, l)
	stream.Serve()
	defer func() {
		if err == nil {
			stream.Close()
		} else {
			stream.CloseWithError(err)
		}
	}()
	defer endWithAccess(ctx, stream)()

	since, err := time.Parse(time.RFC3339Nano, req.FormValue("since"))
	if err != nil {
		return err
	}

	eventListener, err := c.maybeStartEventListener()
	if err != nil {
		l.Error("error starting event listener", "err", err)
		return err
	}

	sub, err := eventListener.Subscribe(nil, []string{string(ct.EventTypeScaleRequest)}, nil)
	if err != nil {
		return err
	}
	defer sub.Close()

	repo := c.formationsFor(req)
	formations, err := repo.ListSince(since)
	if err != nil {
		return err
	}
	currentUpdatedAt := since
	for _, formation := range formations {
		formation = presentExpandedFormation(ctx, formation)
		select {
		case <-stream.Done:
			return nil
		case ch <- formation:
			if formation.UpdatedAt.After(currentUpdatedAt) {
				currentUpdatedAt = formation.UpdatedAt
			}
		}
	}

	select {
	case <-stream.Done:
		return nil
	case ch <- &ct.ExpandedFormation{}:
	}

	for {
		select {
		case <-stream.Done:
			return
		case event, ok := <-sub.Events:
			if !ok {
				return sub.Err
			}
			var req ct.ScaleRequest
			if err := json.Unmarshal(event.Data, &req); err != nil {
				l.Error("error deserializing scale event", "event.id", event.ID, "err", err)
				continue
			}
			formation, err := repo.GetExpanded(req.AppID, req.ReleaseID, true)
			if err != nil {
				l.Error("error expanding formation", "app.id", req.AppID, "release.id", req.ReleaseID, "err", err)
				continue
			}
			if formation.UpdatedAt.Before(currentUpdatedAt) {
				continue
			}
			formation = presentExpandedFormation(ctx, formation)
			select {
			case <-stream.Done:
				return nil
			case ch <- formation:
			}
		}
	}
}

func newScaleRequest(f *ct.Formation, release *ct.Release) *ct.ScaleRequest {
	// treat nil processes as a request to scale everything down
	if f.Processes == nil {
		f.Processes = make(map[string]int, len(release.Processes))
		for typ := range release.Processes {
			f.Processes[typ] = 0
		}
	}
	return &ct.ScaleRequest{
		AppID:        f.AppID,
		ReleaseID:    f.ReleaseID,
		NewProcesses: &f.Processes,
		NewTags:      &f.Tags,
	}
}

func scaleRequestAsFormation(sr *ct.ScaleRequest) *ct.Formation {
	var processes map[string]int
	if sr.NewProcesses != nil {
		processes = *sr.NewProcesses
	}
	var tags map[string]map[string]string
	if sr.NewTags != nil {
		tags = *sr.NewTags
	}
	return &ct.Formation{
		AppID:     sr.AppID,
		ReleaseID: sr.ReleaseID,
		Processes: processes,
		Tags:      tags,
		CreatedAt: sr.CreatedAt,
		UpdatedAt: sr.UpdatedAt,
	}
}

func (c *controllerAPI) enforceUserScalePolicy(ctx context.Context, cur *ct.Formation, newProcs map[string]int, newTags map[string]map[string]string) error {
	tok := authz.TokenFromContext(ctx)
	if tok == nil || tok.ClusterKey || tok.HasClusterAdmin() {
		return nil
	}
	if c == nil || c.runtimeProfileRepo == nil {
		return nil
	}
	s, err := c.runtimeProfileRepo.Settings()
	if err != nil {
		return err
	}
	return userScalePolicyError(tok, s, cur, newProcs, newTags)
}

func userScalePolicyError(tok *authorizer.Token, s *ct.RuntimeSettings, cur *ct.Formation, newProcs map[string]int, newTags map[string]map[string]string) error {
	if tok == nil || tok.ClusterKey || tok.HasClusterAdmin() || s == nil {
		return nil
	}
	var oldProcs map[string]int
	var oldTags map[string]map[string]string
	if cur != nil {
		oldProcs = cur.Processes
		oldTags = cur.Tags
	}
	if newProcs != nil && !s.AllowUserScale && ct.ProcessesChanged(oldProcs, newProcs) {
		return ct.ValidationError{Field: "processes", Message: "user scale is disabled; ask a cluster admin"}
	}
	if !s.AllowUserScaleTags && scaleTagsRequested(newTags) && ct.FormationTagsChanged(oldTags, newTags) {
		return ct.ValidationError{Field: "tags", Message: "user process tags are disabled; ask a cluster admin"}
	}
	return nil
}

func scaleTagsRequested(tags map[string]map[string]string) bool {
	for _, inner := range tags {
		if len(inner) > 0 {
			return true
		}
	}
	return false
}

func existingFormation(c *controllerAPI, appID, releaseID string) *ct.Formation {
	if c == nil || c.formationRepo == nil {
		return nil
	}
	f, err := c.formationRepo.Get(appID, releaseID)
	if err != nil {
		return nil
	}
	return f
}

func (c *controllerAPI) validateFormationScale(app *ct.App, processes map[string]int) error {
	if processes == nil {
		return nil
	}
	if err := rejectReleaseProcessScale(processes); err != nil {
		return err
	}
	skip, err := c.hostedOwnerSkipsProcessCap(app)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	if c == nil || c.runtimeProfileRepo == nil {
		return ct.ValidationError{Field: "processes", Message: "runtime settings are unavailable"}
	}
	s, err := c.runtimeProfileRepo.Settings()
	if err != nil {
		return err
	}
	return applyFormationProcessCap(s, processes)
}

func rejectReleaseProcessScale(processes map[string]int) error {
	for name, n := range processes {
		if ct.IsReleaseProcessType(name) && n > 0 {
			return ct.ValidationError{
				Field:   "processes." + name,
				Message: "release process runs once per deploy and cannot be scaled",
			}
		}
	}
	return nil
}

// hostedOwnerSkipsProcessCap is true only for a hosted app that has an
// owner. Self-hosted, an empty owner, and a missing tenancy repo keep the
// per-type cap. A settings read error is returned so the cap is not skipped
// by accident.
func (c *controllerAPI) hostedOwnerSkipsProcessCap(app *ct.App) (bool, error) {
	if c == nil || c.tenancy == nil || app == nil || app.OwnerAccount == "" {
		return false, nil
	}
	settings, err := c.tenancy.GetSettings()
	if err != nil {
		return false, err
	}
	return settings.Mode == tenancy.ModeHosted, nil
}

func applyFormationProcessCap(s *ct.RuntimeSettings, processes map[string]int) error {
	max, unlimited := s.ProcessCap()
	if unlimited {
		return nil
	}
	for name, n := range processes {
		if ct.IsInternalProcessType(name) || ct.IsReleaseProcessType(name) {
			continue
		}
		if n > max {
			return ct.ValidationError{
				Field:   "processes." + name,
				Message: fmt.Sprintf("scale %d exceeds cluster maximum of %d", n, max),
			}
		}
	}
	return nil
}
