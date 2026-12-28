package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/postgres"
	"golang.org/x/net/context"
)

type releaseID struct {
	ID string `json:"id"`
}

var errReleaseAppIDRequired = ct.ValidationError{
	Field:   "app_id",
	Message: "is required: every release belongs to an app",
}

// maxReleaseBody is far above the 2 MiB of environment and arguments that Linux
// starts a process with.
const maxReleaseBody = 16 << 20

func (c *controllerAPI) CreateRelease(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	release := &ct.Release{}
	req.Body = http.MaxBytesReader(w, req.Body, maxReleaseBody)
	if err := httphelper.DecodeJSON(req, release); err != nil {
		if e := new(http.MaxBytesError); errors.As(err, &e) {
			err = ct.ValidationError{Message: fmt.Sprintf("a release can have at most %d MiB", maxReleaseBody>>20)}
		}
		respondWithError(w, err)
		return
	}

	// Every release belongs to an app. Migration 27 forbids a live release
	// without one, so the cluster key gets the same 400 as anyone else
	// instead of a 500 from the insert (NEW-60).
	if release.AppID == "" {
		respondWithError(w, errReleaseAppIDRequired)
		return
	}
	tok := authz.TokenFromContext(ctx)

	data, err := c.appRepo.Get(release.AppID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	app := data.(*ct.App)
	if !mayCreateReleaseForApp(tok, app) {
		if !authz.SystemAppAllowed(tok, app.System()) {
			httphelper.Forbidden(w, "system apps require the cluster controller credential")
			return
		}
		httphelper.ForbiddenAppGrant(w, "this credential is not allowed to create a release for this app")
		return
	}
	if !authz.CanManageInternalProcessLimits(tok, app.ID) && !authz.CanManageInternalProcessLimits(tok, app.Name) {
		prev, err := c.appRepo.GetRelease(app.ID)
		if err != nil {
			prev = nil
		}
		release.Processes = preserveInternalProcessTypes(release.Processes, prev)
	}
	// The mark hides a release from the lists of the app. Only a build has such releases.
	if !tok.HasClusterAdmin() && !authz.GitreceiveBuildAllowed(tok, app.ID, app.Name) {
		delete(release.Meta, ct.MetaBuildPlaceholder)
	}
	sanitizeReleaseProcesses(app, release)

	if err := schema.Validate(release); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.releaseImagesError(tok, app, release); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.releaseServiceError(ctx, app, release); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.enforceClusterPolicy(app, release); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.releaseRepo.Add(release); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, presentRelease(ctx, app, release))
}

func (c *controllerAPI) GetAppReleases(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	page, err := parseListPage(req)
	if err != nil {
		respondWithError(w, err)
		return
	}
	var list []*ct.Release
	if page.paged() {
		list, err = c.releaseRepo.AppListPage(app.ID, page.Before, page.BeforeID, page.Count)
	} else {
		list, err = c.releaseRepo.AppList(app.ID)
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, presentReleases(ctx, app, list))
}

func (c *controllerAPI) SetAppRelease(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var rid releaseID
	if err := httphelper.DecodeJSON(req, &rid); err != nil {
		respondWithError(w, err)
		return
	}

	rel, err := c.releaseRepo.Get(rid.ID)
	if err != nil {
		if err == ErrNotFound {
			err = ct.ValidationError{
				Message: fmt.Sprintf("could not find release with ID %s", rid.ID),
			}
		}
		respondWithError(w, err)
		return
	}
	release := rel.(*ct.Release)

	if err := schema.Validate(release); err != nil {
		respondWithError(w, err)
		return
	}

	app := c.getApp(ctx)
	if !releaseBelongsToApp(release, app) {
		httphelper.Forbidden(w, "release does not belong to this app")
		return
	}
	if err := c.existingReleaseServiceError(ctx, app, release); err != nil {
		respondWithError(w, err)
		return
	}
	if stripped := sanitizeReleaseProcesses(app, release); stripped {
		if err := c.releaseRepo.UpdateProcesses(release.ID, release.Processes); err != nil {
			respondWithError(w, err)
			return
		}
	}
	if err := c.appRepo.SetRelease(app, release.ID); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, presentRelease(ctx, app, release))
}

func (c *controllerAPI) GetAppRelease(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	release, err := c.appRepo.GetRelease(app.ID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, presentRelease(ctx, app, release))
}

func (c *controllerAPI) DeleteRelease(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	release, err := c.appReleaseFromPath(ctx, app)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.releaseRepo.Delete(app, release); err != nil {
		if postgres.IsPostgresCode(err, postgres.CheckViolation) {
			err = ct.ValidationError{
				Message: "cannot delete current app release",
			}
		}
		respondWithError(w, err)
		return
	}
	w.WriteHeader(200)
}

// mayCreateReleaseForApp reports whether tok may mint a release for app.
// Cluster admins may; app-scoped tokens need env:write on this app. Scale-only
// is not enough. System and platform apps still require the cluster credential.
func mayCreateReleaseForApp(tok *authorizer.Token, app *ct.App) bool {
	if app == nil {
		return false
	}
	if !authz.SystemAppAllowed(tok, app.System()) {
		return false
	}
	if tok != nil && tok.HasClusterAdmin() {
		return true
	}
	if authz.IsPlatformAppName(app.Name) {
		return false
	}
	return authz.CanCreateReleaseForApp(tok, app.ID)
}

// appReleaseFromPath loads :releases_id for the formation, scale and
// release-delete routes and refuses a release minted for another app with
// the same ErrNotFound (404) as an unknown id, so the caller learns nothing
// about the other app. The app's current release is always usable (pre
// app_id releases may still be shared that way). Cluster admins keep
// cross-app formations (operator repair, flynn release:delete tests).
func (c *controllerAPI) appReleaseFromPath(ctx context.Context, app *ct.App) (*ct.Release, error) {
	release, err := c.getRelease(ctx)
	if err != nil {
		return nil, err
	}
	if releaseUsableByApp(release, app) {
		return release, nil
	}
	if tok := authz.TokenFromContext(ctx); tok != nil && tok.HasClusterAdmin() {
		return release, nil
	}
	return nil, ErrNotFound
}

// releaseUsableByApp is true when the release was minted for app or is the
// app's current release.
func releaseUsableByApp(release *ct.Release, app *ct.App) bool {
	if release == nil || app == nil {
		return false
	}
	return release.AppID == app.ID || (app.ReleaseID != "" && app.ReleaseID == release.ID)
}

// releaseBelongsToApp is true when the release is unscoped (legacy / admin
// created without app_id) or was minted for this app.
func releaseBelongsToApp(release *ct.Release, app *ct.App) bool {
	if release == nil || app == nil {
		return false
	}
	return release.AppID == "" || release.AppID == app.ID
}

// sanitizeReleaseProcesses strips host_network and other privileged process
// fields on non-system apps. System apps are left unchanged. Returns whether
// privileged fields were present so callers persist before attach.
func sanitizeReleaseProcesses(app *ct.App, release *ct.Release) bool {
	if app == nil || release == nil || app.System() {
		return false
	}
	needPersist := processTypesPrivileged(release.Processes)
	release.Processes = stripPrivilegedProcessTypes(release.Processes)
	return needPersist
}
