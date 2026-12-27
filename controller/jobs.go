package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	"github.com/randy-girard/flynn/controller/schema"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/random"
	"golang.org/x/net/context"
)

func (c *controllerAPI) ListJobs(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	page, err := parseListPage(req)
	if err != nil {
		respondWithError(w, err)
		return
	}
	var list []*ct.Job
	switch {
	case page.State == "active":
		list, err = c.jobRepo.ListActiveForApp(app.ID)
	case page.paged():
		list, err = c.jobRepo.ListPage(app.ID, page.Before, page.BeforeID, page.Count, hideInternal(ctx, app) || page.ExcludeInternal)
	default:
		list, err = c.jobRepo.List(app.ID)
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideInternal(ctx, app) {
		list = redactJobs(list)
	}
	httphelper.JSON(w, 200, list)
}

func (c *controllerAPI) ListActiveJobs(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	page, err := parseListPage(req)
	if err != nil {
		respondWithError(w, err)
		return
	}
	var list []*ct.Job
	if page.paged() {
		list, err = c.jobRepo.ListActivePage(page.Before, page.BeforeID, page.Count, hideInternalToken(ctx))
	} else {
		list, err = c.jobRepo.ListActive()
	}
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideInternalToken(ctx) {
		list = redactJobs(list)
	}
	if page.paged() && list == nil {
		list = []*ct.Job{}
	}
	httphelper.JSON(w, 200, list)
}

func (c *controllerAPI) GetJob(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	appID := params.ByName("apps_id")
	// App lookup is optional so a job can still be fetched after the app is deleted.
	if data, err := c.appRepo.Get(appID); err == nil {
		appID = data.(*ct.App).ID
	}
	job, err := c.jobRepo.GetInApp(appID, params.ByName("jobs_id"))
	if err != nil {
		respondWithError(w, err)
		return
	}
	if hideProcessFromUser(job.Type) {
		hide := hideInternalToken(ctx)
		if app, err := c.appRepo.Get(job.AppID); err == nil {
			hide = hideInternal(ctx, app.(*ct.App))
		}
		if hide {
			respondWithError(w, ErrNotFound)
			return
		}
	}
	httphelper.JSON(w, 200, job)
}

func (c *controllerAPI) PutJob(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var job ct.Job
	if err := httphelper.DecodeJSON(req, &job); err != nil {
		respondWithError(w, err)
		return
	}

	if err := schema.Validate(job); err != nil {
		respondWithError(w, err)
		return
	}

	// Bind the job to the URL app. PutJob is not wrapped in appLookup so the
	// scheduler can still persist its own jobs after the app is deleted.
	params, _ := ctxhelper.ParamsFromContext(ctx)
	appID := params.ByName("apps_id")
	if data, err := c.appRepo.Get(appID); err == nil {
		appID = data.(*ct.App).ID
	}
	if job.UUID != params.ByName("jobs_id") {
		respondWithError(w, ct.ValidationError{Field: "uuid", Message: "must match the job in the URL"})
		return
	}
	if job.AppID == "" {
		job.AppID = appID
	} else if job.AppID != appID {
		respondWithError(w, ct.ValidationError{Field: "app", Message: "must match the app in the URL"})
		return
	}

	if err := c.jobRepo.Add(&job); err != nil {
		respondWithError(w, err)
		return
	}
	c.maybeArchiveJobOutput(&job)
	httphelper.JSON(w, 200, &job)
}

func (c *controllerAPI) KillJob(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	app := c.getApp(ctx)
	job, err := c.jobRepo.GetInApp(app.ID, params.ByName("jobs_id"))
	if err != nil {
		respondWithError(w, err)
		return
	} else if job.HostID == "" {
		if ct.IsBuilderProcessType(job.Type) {
			job.State = ct.JobStateDown
			if err := c.jobRepo.Add(job); err != nil {
				respondWithError(w, err)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		httphelper.ValidationError(w, "", "cannot kill a job which has not been placed on a host")
		return
	}
	if ct.IsInternalProcessType(job.Type) {
		hide := hideInternalToken(ctx)
		if app, err := c.appRepo.Get(job.AppID); err == nil {
			hide = hideInternal(ctx, app.(*ct.App))
		}
		if hide {
			respondWithError(w, ErrNotFound)
			return
		}
	}

	if err := c.stopPlacedJob(job); err != nil {
		respondWithError(w, err)
		return
	}
	// HTTP 200 with an empty body (same as DeleteApp / DeleteRoute).
	w.WriteHeader(200)
}

// stopPlacedJob stops a job on its host and waits for its end.
func (c *controllerAPI) stopPlacedJob(job *ct.Job) error {
	client, err := c.clusterClient.Host(job.HostID)
	if err != nil {
		return err
	}
	if err = client.StopJobAndWait(job.ID); err == nil || !hostStopFinished(err) {
		return err
	}
	// The host has already finished this job, or never had it. Persist
	// down so a stopping row does not stay active after DeleteJob.
	job.State = ct.JobStateDown
	if err := c.jobRepo.Add(job); err != nil {
		return err
	}
	c.maybeArchiveJobOutput(job)
	return nil
}

// hostStopFinished reports that a host stop failed because the job is already
// gone. A generic host failure is not finished: the container may still be running.
func hostStopFinished(err error) bool {
	if err == nil {
		return false
	}
	var gone ct.NotFoundError
	if errors.As(err, &gone) {
		return true
	}
	if httphelper.IsObjectNotFoundError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown job") || strings.Contains(msg, "already stopped")
}

var runJobAttempts = attempt.Strategy{
	Total: 30 * time.Second,
	Delay: 100 * time.Millisecond,
}

func (c *controllerAPI) RunJob(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var newJob ct.NewJob
	if err := httphelper.DecodeJSON(req, &newJob); err != nil {
		respondWithError(w, err)
		return
	}

	if err := schema.Validate(newJob); err != nil {
		respondWithError(w, err)
		return
	}
	// The hash that ties an idempotency key to its request is of the body
	// as sent, before the controller resolves or strips anything in it.
	runKeyHash, err := jobRunRequestHash(newJob)
	if err != nil {
		respondWithError(w, err)
		return
	}

	app := c.getApp(ctx)
	if err := refuseDatastoreRunJob(app, req); err != nil {
		respondWithError(w, err)
		return
	}
	if err := sanitizeOneOffJob(app, &newJob, authz.TokenFromContext(ctx)); err != nil {
		respondWithError(w, err)
		return
	}

	var release *ct.Release
	var pluginApp *ct.App
	if newJob.Plugin != nil {
		// A plugin CLI job: the controller picks the release (NEW-44).
		var err error
		release, pluginApp, err = c.resolvePluginJob(app, &newJob, authz.TokenFromContext(ctx))
		if err != nil {
			respondWithError(w, err)
			return
		}
		newJob.ReleaseID = release.ID
	} else {
		data, err := c.releaseRepo.Get(newJob.ReleaseID)
		if err != nil {
			respondWithError(w, err)
			return
		}
		release = data.(*ct.Release)
		if err := runJobAllowsRelease(release, app, authz.TokenFromContext(ctx), c.attachedResourceIDs(app)); err != nil {
			respondWithError(w, err)
			return
		}
		// An attached resource's release may run here, but its env (the
		// appliance key, the server TLS key) is the instance's, not this
		// caller's (NEW-44).
		if releaseOwnedByApp(release, app) != nil {
			if !authz.TokenFromContext(ctx).HasClusterAdmin() {
				newJob.ReleaseEnv = false
			}
			if err := c.checkForeignReleaseImage(app, release, &newJob); err != nil {
				respondWithError(w, err)
				return
			}
		}
	}
	attach := strings.Contains(req.Header.Get("Upgrade"), "flynn-attach/0")
	keyedRoute := strings.HasSuffix(req.URL.Path, "/keyed-jobs")
	switch {
	case attach && (keyedRoute || newJob.IdempotencyKey != ""):
		httphelper.ValidationError(w, "idempotency_key", "is not allowed on an attached job")
		return
	case keyedRoute && newJob.IdempotencyKey == "":
		httphelper.ValidationError(w, "idempotency_key", "is required on /keyed-jobs")
		return
	case !keyedRoute && newJob.IdempotencyKey != "":
		// An older controller would ignore the key here and start a second
		// job on a repeat, so no client may rely on it on this path.
		httphelper.ValidationError(w, "idempotency_key", "is only accepted on POST /apps/:id/keyed-jobs")
		return
	}
	runKey := newJob.IdempotencyKey
	if runKey != "" {
		if err := jobRunKeyAllowed(app, runKey, authz.TokenFromContext(ctx)); err != nil {
			respondWithError(w, err)
			return
		}
		// A repeat is answered here, before a host is picked: the hosts
		// that could run the job may all be gone or full by now.
		if prior, _, err := c.priorJobRun(app, runKey, runKeyHash); err != nil {
			respondWithError(w, err)
			return
		} else if prior != nil {
			httphelper.JSON(w, 200, prior)
			return
		}
		if earlier, err := c.earlierReleaseRun(app, runKey, runKeyHash); err != nil {
			respondWithError(w, err)
			return
		} else if earlier != nil {
			httphelper.JSON(w, 200, earlier)
			return
		}
	}
	procType := ct.NewJobProcessType(newJob, attach)
	artifactIDs := utils.JobArtifactIDs(release, procType, newJob.ArtifactIDs)
	if len(artifactIDs) == 0 {
		httphelper.ValidationError(w, "release.ArtifactIDs", "cannot be empty")
		return
	}

	artifacts := make([]*ct.Artifact, len(artifactIDs))
	artifactList, err := c.artifactRepo.ListIDs(artifactIDs...)
	if err != nil {
		respondWithError(w, err)
		return
	}
	for i, id := range artifactIDs {
		artifacts[i] = artifactList[id]
	}

	var entrypoint ct.ImageEntrypoint
	if e := utils.GetEntrypoint(artifacts, ""); e != nil {
		entrypoint = *e
	}

	uuid := random.UUID()
	client, releasePick, err := c.pickOneOffHost(app, uuid)
	if err != nil {
		respondWithError(w, err)
		return
	}
	started := false
	defer func() {
		if !started {
			releasePick()
		}
	}()

	hostID := client.ID()
	id := cluster.GenerateJobID(hostID, uuid)
	name := ""
	if existing, err := c.jobRepo.List(app.ID); err == nil {
		var used []string
		for _, j := range existing {
			if j.IsDown() {
				continue
			}
			if n := ct.JobNameFromMeta(j.Meta); n != "" {
				used = append(used, n)
			} else if j.Name != "" {
				used = append(used, j.Name)
			}
		}
		name = ct.AllocateJobName(procType, used)
	} else {
		name = ct.AllocateJobName(procType, nil)
	}
	env := make(map[string]string, len(entrypoint.Env)+len(release.Env)+len(newJob.Env)+4)
	env["FLYNN_APP_ID"] = app.ID
	env["FLYNN_RELEASE_ID"] = release.ID
	env["FLYNN_PROCESS_TYPE"] = procType
	env["FLYNN_JOB_ID"] = id
	if name != "" {
		env["FLYNN_JOB_NAME"] = name
	}
	for k, v := range entrypoint.Env {
		env[k] = v
	}
	if newJob.ReleaseEnv {
		for k, v := range release.Env {
			env[k] = v
		}
	}
	for k, v := range newJob.Env {
		env[k] = v
	}
	// Only the controller sets the plugin job token and URL.
	delete(env, ct.PluginJobTokenEnv)
	delete(env, ct.PluginJobURLEnv)
	delete(env, ct.PluginJobLeaderURLEnv)
	metadata := make(map[string]string, len(app.Meta)+len(newJob.Meta)+4)
	for k, v := range app.Meta {
		metadata[k] = v
	}
	for k, v := range newJob.Meta {
		metadata[k] = v
	}
	if pluginApp != nil && newJob.Plugin.API {
		// A plugin API task gets a token for this one job, and may open
		// the controller, which proxies its calls to the plugin.
		token, _, err := pluginjobtoken.MintFor(c.tokenSigner, app, pluginApp, id, pluginJobStarter(authz.TokenFromContext(ctx), app), 0)
		if err != nil {
			respondWithError(w, err)
			return
		}
		env[ct.PluginJobTokenEnv] = token
		env[ct.PluginJobURLEnv] = pluginAPIURL(app)
		env[ct.PluginJobLeaderURLEnv] = pluginAPILeaderURL(app)
		metadata[netpolicy.MetaJobPluginAPI] = pluginApp.ID
	}
	metadata["flynn-controller.app"] = app.ID
	metadata[host.MetaControllerAppName] = app.Name
	metadata["flynn-controller.release"] = release.ID
	metadata["flynn-controller.type"] = procType
	metadata[ct.MetaJobLaunchedAt] = time.Now().UTC().Format(time.RFC3339Nano)
	if name != "" {
		metadata[host.MetaControllerName] = name
	}
	if err := c.stampDiscoverdAllow(app, newJob.Meta, metadata); err != nil {
		respondWithError(w, err)
		return
	}
	job := &host.Job{
		ID:       id,
		Metadata: metadata,
		Config: host.ContainerConfig{
			Args:       entrypoint.Args,
			Env:        env,
			WorkingDir: entrypoint.WorkingDir,
			Uid:        entrypoint.Uid,
			Gid:        entrypoint.Gid,
			TTY:        newJob.TTY,
			Stdin:      attach,
			DisableLog: newJob.DisableLog,
		},
		Resources: newJob.Resources,
		Partition: string(newJob.Partition),
		Profiles:  newJob.Profiles,
	}
	if p, ok := release.Processes[procType]; ok {
		host.StampJobCommand(job, p.Command)
	}
	if app.System() {
		job.Partition = "system"
	}
	resource.SetDefaults(&job.Resources)
	answer := &ct.Job{
		ID:        job.ID,
		UUID:      uuid,
		HostID:    hostID,
		ReleaseID: newJob.ReleaseID,
		Type:      procType,
		Name:      name,
		Args:      newJob.Args,
		Meta:      map[string]string{ct.JobNameMetaKey: name},
	}
	// A keyed request claims its key before anything is reserved or
	// started. A repeat is answered with the first request's job (EDGE-80).
	releaseRunKey := func() {}
	if runKey != "" {
		prior, err := c.claimJobRunKey(app, runKey, runKeyHash, answer)
		if err != nil {
			respondWithError(w, err)
			return
		}
		if prior != nil {
			httphelper.JSON(w, 200, prior)
			return
		}
		releaseRunKey = func() {
			if err := c.jobRunKeyRepo.Release(app.ID, runKey, job.ID); err != nil {
				logger.Error("error releasing a job run key", "app", app.ID, "job.id", job.ID, "err", err)
			}
		}
	}
	cancelAdmit, err := c.admitOneOff(app, job, uuid)
	if err != nil {
		releaseRunKey()
		respondWithError(w, err)
		return
	}
	scheduled := false
	// addJobSent is set once the job may have reached the host: from then
	// on a failure does not prove that nothing was started.
	addJobSent := false
	defer func() {
		if !scheduled {
			cancelAdmit()
			if !addJobSent {
				releaseRunKey()
			}
		}
	}()
	if len(newJob.Args) > 0 {
		job.Config.Args = release.RunJobArgs(newJob.Args)
	}
	if typ := newJob.MountsFrom; typ != "" {
		job.Config.Mounts = release.Processes[typ].Mounts
	}
	utils.SetupMountspecs(job, artifacts)

	// provision data volume if required
	if newJob.Data {
		vol := &ct.VolumeReq{Path: "/data", DeleteOnStop: true}
		if _, err := utils.ProvisionVolume(vol, client, job); err != nil {
			respondWithError(w, err)
			return
		}
	}

	var attachClient cluster.AttachClient
	if attach {
		attachReq := &host.AttachReq{
			JobID:  job.ID,
			Flags:  host.AttachFlagStdout | host.AttachFlagStderr | host.AttachFlagStdin | host.AttachFlagStream,
			Height: uint16(newJob.Lines),
			Width:  uint16(newJob.Columns),
		}
		attachClient, err = client.Attach(attachReq, true)
		if err != nil {
			respondWithError(w, httphelper.JSONError{
				Code:    httphelper.UnknownErrorCode,
				Message: fmt.Sprintf("attach failed: %s", err.Error()),
			})
			return
		}
		defer attachClient.Close()
	}

	if runKey != "" {
		// A client that has gone away (the deployer gave up) gets no job
		// started behind its back; the deferred release frees the key.
		if err := req.Context().Err(); err != nil {
			logger.Warn("the client of a keyed run request went away before its job was sent, not starting it", "app", app.ID, "key", runKey, "job.id", job.ID, "err", err)
			return
		}
		// Renew the claim: the start grace runs from here, and a request
		// that stalled until a repeat took its key over sends nothing.
		mine, err := c.jobRunKeyRepo.Renew(app.ID, runKey, job.ID)
		if err == nil && !mine {
			err = httphelper.JSONError{
				Code:    httphelper.ConflictErrorCode,
				Message: fmt.Sprintf("idempotency key %q was taken over by a later request before this one sent its job; nothing was started", runKey),
			}
		}
		if err != nil {
			respondWithError(w, err)
			return
		}
	}
	addJobSent = true
	err = runJobAttempts.RunWithValidator(func() error {
		return client.AddJob(job)
	}, httphelper.IsRetryableError)
	if err != nil {
		if runKey != "" && jobNotStarted(err) {
			// Nothing was started, the key is free. After a timeout or a
			// connection that broke mid-request the claim stays, because
			// the host may still accept the job.
			releaseRunKey()
		}
		respondWithError(w, scheduleError(err))
		return
	}
	scheduled = true
	started = true
	if err := c.stopIfSuspended(app, client, job.ID); err != nil {
		respondWithError(w, err)
		return
	}
	if runKey != "" {
		mine, err := c.jobRunKeyRepo.MarkStarted(app.ID, runKey, job.ID)
		if err != nil {
			// The job runs and the claim stands (unstarted); a repeat finds
			// the job on the host.
			logger.Error("error marking a job run key started", "app", app.ID, "job.id", job.ID, "err", err)
		} else if !mine {
			// The host call outlasted jobRunKeyStartGrace and a repeat took
			// the key over: that one's job is the answer, stop ours.
			msg := "the job was stopped"
			if stopErr := stopSurplusJob(client, job.ID); stopErr != nil {
				logger.Error("error stopping the job of a run request whose key was taken over", "app", app.ID, "key", runKey, "job.id", job.ID, "err", stopErr)
				msg = fmt.Sprintf("stopping job %s failed (%s): stop it by hand", job.ID, stopErr)
			}
			respondWithError(w, httphelper.JSONError{
				Code:    httphelper.ConflictErrorCode,
				Message: fmt.Sprintf("idempotency key %q was taken over by a later request while this one was starting its job; %s", runKey, msg),
			})
			return
		}
	}

	if attach {
		// TODO(titanous): This Wait could block indefinitely if something goes
		// wrong, a context should be threaded in that cancels if the client
		// goes away.
		if err := attachClient.Wait(); err != nil {
			respondWithError(w, httphelper.JSONError{
				Code:    httphelper.UnknownErrorCode,
				Message: fmt.Sprintf("attach wait failed: %s", err.Error()),
			})
			return
		}
		w.Header().Set("Connection", "upgrade")
		w.Header().Set("Upgrade", "flynn-attach/0")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		defer conn.Close()

		done := make(chan struct{}, 2)
		cp := func(to io.Writer, from io.Reader) {
			io.Copy(to, from)
			done <- struct{}{}
		}
		go cp(conn, attachClient.Conn())
		// Read through the hijack's bufio.Reader: net/http may already have
		// buffered (or pulled in via its background read) the first stdin bytes
		// a client sent right after the 101, and the raw conn would drop them.
		go cp(attachClient.Conn(), rw.Reader)

		// Wait for one of the connections to be closed or interrupted. EOF is
		// framed inside the attach protocol, so a read/write error indicates
		// that we're done and should clean up.
		<-done

		// Closing the console / attach client must stop the job so a TTY
		// `/bin/sh` does not keep running after the UI disconnects.
		_ = client.StopJob(job.ID)
		return
	} else {
		httphelper.JSON(w, 200, answer)
	}
}

func (c *controllerAPI) startDetachedJob(app *ct.App, newJob *ct.NewJob) (*ct.Job, error) {
	if app == nil || newJob == nil {
		return nil, fmt.Errorf("missing job")
	}
	if err := sanitizeOneOffJob(app, newJob, nil); err != nil {
		return nil, err
	}
	data, err := c.releaseRepo.Get(newJob.ReleaseID)
	if err != nil {
		return nil, err
	}
	release := data.(*ct.Release)
	if err := releaseOwnedByApp(release, app); err != nil {
		return nil, err
	}
	procType := ct.NewJobProcessType(*newJob, false)
	artifactIDs := utils.JobArtifactIDs(release, procType, newJob.ArtifactIDs)
	if len(artifactIDs) == 0 {
		return nil, ct.ValidationError{Field: "release.ArtifactIDs", Message: "cannot be empty"}
	}
	artifactList, err := c.artifactRepo.ListIDs(artifactIDs...)
	if err != nil {
		return nil, err
	}
	artifacts := make([]*ct.Artifact, len(artifactIDs))
	for i, id := range artifactIDs {
		artifacts[i] = artifactList[id]
	}
	var entrypoint ct.ImageEntrypoint
	if e := utils.GetEntrypoint(artifacts, ""); e != nil {
		entrypoint = *e
	}
	uuid := random.UUID()
	client, releasePick, err := c.pickOneOffHost(app, uuid)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			releasePick()
		}
	}()
	hostID := client.ID()
	id := cluster.GenerateJobID(hostID, uuid)
	env := make(map[string]string, len(entrypoint.Env)+len(release.Env)+len(newJob.Env)+4)
	env["FLYNN_APP_ID"] = app.ID
	env["FLYNN_RELEASE_ID"] = release.ID
	env["FLYNN_PROCESS_TYPE"] = procType
	env["FLYNN_JOB_ID"] = id
	if newJob.ReleaseEnv {
		for k, v := range release.Env {
			env[k] = v
		}
	}
	for k, v := range newJob.Env {
		env[k] = v
	}
	metadata := make(map[string]string, len(app.Meta)+len(newJob.Meta)+4)
	for k, v := range app.Meta {
		metadata[k] = v
	}
	for k, v := range newJob.Meta {
		metadata[k] = v
	}
	metadata["flynn-controller.app"] = app.ID
	metadata[host.MetaControllerAppName] = app.Name
	metadata["flynn-controller.release"] = release.ID
	metadata["flynn-controller.type"] = procType
	metadata[ct.MetaJobLaunchedAt] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := c.stampDiscoverdAllow(app, newJob.Meta, metadata); err != nil {
		return nil, err
	}
	job := &host.Job{
		ID:       id,
		Metadata: metadata,
		Config: host.ContainerConfig{
			Args:       entrypoint.Args,
			Env:        env,
			WorkingDir: entrypoint.WorkingDir,
			Uid:        entrypoint.Uid,
			Gid:        entrypoint.Gid,
		},
		Resources: newJob.Resources,
		Partition: string(newJob.Partition),
		Profiles:  newJob.Profiles,
	}
	if p, ok := release.Processes[procType]; ok {
		host.StampJobCommand(job, p.Command)
	}
	if app.System() {
		job.Partition = "system"
	}
	resource.SetDefaults(&job.Resources)
	cancelAdmit, err := c.admitOneOff(app, job, uuid)
	if err != nil {
		return nil, err
	}
	if len(newJob.Args) > 0 {
		job.Config.Args = release.RunJobArgs(newJob.Args)
	}
	utils.SetupMountspecs(job, artifacts)
	if err := runJobAttempts.RunWithValidator(func() error {
		return client.AddJob(job)
	}, httphelper.IsRetryableError); err != nil {
		cancelAdmit()
		return nil, fmt.Errorf("schedule failed: %s", err.Error())
	}
	started = true
	if err := c.stopIfSuspended(app, client, job.ID); err != nil {
		return nil, err
	}
	return &ct.Job{
		ID:        job.ID,
		UUID:      uuid,
		HostID:    hostID,
		ReleaseID: newJob.ReleaseID,
		Type:      procType,
		Args:      newJob.Args,
		Meta:      newJob.Meta,
	}, nil
}

// stampDiscoverdAllow sets the discoverd DNS allowlist on a one-off job of a
// user app from the resources attached to it. Release and one-off env are
// tenant input and are not read. A trusted caller (cluster admin, system app)
// that passed the reserved key itself keeps it; a tenant's copy was already
// stripped by sanitizeOneOffJob. A failed lookup refuses the job rather than
// start it with a list that might be wrong.
func (c *controllerAPI) stampDiscoverdAllow(app *ct.App, jobMeta, metadata map[string]string) error {
	if app == nil || app.System() {
		return nil
	}
	if v, ok := jobMeta[netpolicy.MetaJobDiscoverdAllow]; ok {
		metadata[netpolicy.MetaJobDiscoverdAllow] = v
		metadata[netpolicy.MetaJobDiscoverdEngines] = jobMeta[netpolicy.MetaJobDiscoverdEngines]
		return nil
	}
	if c.resourceRepo == nil {
		return fmt.Errorf("cannot list attached resources")
	}
	allow, engines, err := c.resourceRepo.DiscoverdServices(app.ID)
	if err != nil {
		return err
	}
	netpolicy.StampDiscoverdAllow(metadata, allow, engines)
	return nil
}

func (c *controllerAPI) attachedResourceIDs(app *ct.App) []string {
	if c == nil || c.resourceRepo == nil || app == nil || app.ID == "" {
		return nil
	}
	list, err := c.resourceRepo.AppList(app.ID)
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(list)*2)
	for _, r := range list {
		if r == nil {
			continue
		}
		if r.ID != "" {
			ids = append(ids, r.ID)
		}
		if r.ExternalID != "" {
			ids = append(ids, r.ExternalID)
		}
	}
	return ids
}
