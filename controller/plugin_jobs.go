package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/pluginjobtoken"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"golang.org/x/net/context"
)

// Plugin CLI jobs (NEW-44). `flynn redis:info`, `pg:wait`, `redis:cli` and
// the other plugin commands that start a job send a ct.PluginJobRequest
// instead of a release id. The controller picks the release, so the caller
// never reads a system app's release, and for a task that calls the plugin
// API it mints a token for that one job. The job calls the plugin API through
// the controller (PluginAPIProxy), which forwards the request with a signed
// caller identity that names the app and the job. No shared key is copied
// into the job.

// pluginAPIURL is the plugin API base URL a plugin API job on app calls.
func pluginAPIURL(app *ct.App) string {
	return "http://controller.discoverd/apps/" + app.ID + "/plugin-api"
}

// pluginAPILeaderURL is the same proxy aimed at the plugin API's discoverd
// leader (NEW-88): kafka, clickhouse and mongodb start maintenance and scale
// only there, and another instance answers "not the discoverd leader".
func pluginAPILeaderURL(app *ct.App) string {
	return "http://controller.discoverd/apps/" + app.ID + "/plugin-api-leader"
}

// resolvePluginJob checks a plugin job request and returns the release to run
// and the plugin app. It clears ReleaseEnv for a caller that is not a cluster
// admin: a plugin job runs another app's release, and that app's env (the
// appliance key, the server TLS key) is not the caller's.
func (c *controllerAPI) resolvePluginJob(app *ct.App, newJob *ct.NewJob, tok *authorizer.Token) (*ct.Release, *ct.App, error) {
	req := newJob.Plugin
	name := strings.TrimSpace(req.Plugin)
	if name == "" {
		return nil, nil, ct.ValidationError{Field: "plugin.plugin", Message: "is required"}
	}
	if strings.TrimSpace(newJob.ReleaseID) != "" {
		return nil, nil, ct.ValidationError{Field: "release", Message: "is chosen by the controller for a plugin job"}
	}
	pluginApp, err := c.lookupApp(name)
	if err != nil || pluginApp.Meta[metaPlugin] != "true" {
		return nil, nil, ct.ValidationError{Field: "plugin.plugin", Message: fmt.Sprintf("%s is not an installed plugin", name)}
	}
	if pluginApp.ID == app.ID {
		return nil, nil, ct.ValidationError{Field: "plugin.plugin", Message: "a plugin job runs on a user app; use flynn-host for the plugin app"}
	}
	releaseApp := pluginApp
	if res := strings.TrimSpace(req.Resource); res != "" {
		resApp, err := c.lookupApp(res)
		if err != nil || !c.pluginResourceAttached(app, pluginApp, resApp) {
			return nil, nil, ct.ValidationError{Field: "plugin.resource", Message: fmt.Sprintf("%s is not a %s resource attached to this app", res, pluginApp.Name)}
		}
		releaseApp = resApp
	}
	release, err := c.appRepo.GetRelease(releaseApp.ID)
	if err != nil {
		return nil, nil, ct.ValidationError{Field: "plugin", Message: fmt.Sprintf("%s has no release", releaseApp.Name)}
	}
	if req.MinImageVersion < 0 {
		return nil, nil, ct.ValidationError{Field: "plugin.min_image_version", Message: "must not be negative"}
	}
	if releaseApp != pluginApp {
		// The stored manifest decides (NEW-97): an older CLI sends no
		// minimum, and a lower one in the request does not count. Which
		// action it is comes from the request, so this helps users and
		// guards nothing.
		cli := plugin.CLIFromApp(pluginApp)
		need := max(req.MinImageVersion, cli.ResourceImageMinimum(req.Action, newJob.Args))
		hint := ""
		if req.Action == "" && req.MinImageVersion == 0 {
			hint = maintenanceHint(cli, app, releaseApp)
		}
		if err := c.checkResourceImage(releaseApp, release, need, hint); err != nil {
			return nil, nil, err
		}
	}
	if req.API && c.tokenSigner == nil {
		return nil, nil, ct.ValidationError{Field: "plugin.api", Message: "ACCESS_TOKEN_SIGNING_KEY is not configured"}
	}
	// A plugin API task runs the plugin's own release, whose env holds the
	// plugin's CONTROLLER_KEY: it never gets that env, not even for a cluster
	// admin, because the job runs on a user's app (NEW-89). It authenticates
	// with its job token.
	if req.API || !tok.HasClusterAdmin() {
		newJob.ReleaseEnv = false
	}
	return release, pluginApp, nil
}

// checkResourceImage refuses a resource-image job whose action needs a newer
// plugin image than the resource runs (NEW-54). A resource stays on the
// image it was created or last maintained with, while the action comes from
// the plugin's current manifest, so an older image may not have what the
// action runs. The 412 names the resource and both versions; the CLI adds
// how to roll the resource forward (<plugin>:maintenance). A CLI that is too
// old to know this 412 prints its message as it is, so hint says it there.
func (c *controllerAPI) checkResourceImage(resApp *ct.App, release *ct.Release, need int, hint string) error {
	if need <= 0 {
		return nil
	}
	var art *ct.Artifact
	if len(release.ArtifactIDs) > 0 {
		if data, err := c.artifactRepo.Get(release.ArtifactIDs[0]); err == nil {
			art = data.(*ct.Artifact)
		}
	}
	err := plugin.CheckImageVersion(resApp.Name, art, need)
	tooOld, ok := err.(*plugin.ImageTooOldError)
	if !ok {
		return err
	}
	detail := map[string]interface{}{
		"field":             "plugin.min_image_version",
		"resource":          resApp.Name,
		"min_image_version": tooOld.Need,
	}
	if tooOld.Known {
		detail["image_version"] = tooOld.Have
	}
	raw, _ := json.Marshal(detail)
	return httphelper.JSONError{Code: httphelper.PreconditionFailedErrorCode, Message: tooOld.Error() + hint, Detail: raw}
}

// maintenanceHint is what an older CLI has to add to the refusal.
func maintenanceHint(cli *plugin.CLI, app, resApp *ct.App) string {
	if cli == nil {
		return ""
	}
	maintenance := plugin.ColonName(cli.Command, "maintenance")
	if cli.HasOwnedMaintenance() {
		return fmt.Sprintf(". Run `flynn -a %s %s %s` to upgrade it, then try again", app.Name, maintenance, resApp.Name)
	}
	return fmt.Sprintf(". Ask an operator to run `flynn-host %s %s`, then try again", maintenance, resApp.Name)
}

// checkForeignReleaseImage is the same check for a job that names the release
// of an attached resource itself, as a CLI built before NEW-44 does and as an
// operator's CLI still does for an action that reads the resource's env.
// Only the argv tells which action it is. A job that brings its own artifacts
// does not run the resource's image.
func (c *controllerAPI) checkForeignReleaseImage(app *ct.App, release *ct.Release, newJob *ct.NewJob) error {
	if len(newJob.ArtifactIDs) > 0 {
		return nil
	}
	resApp, err := c.lookupApp(release.AppID)
	if err != nil {
		return nil
	}
	for _, p := range c.resourceProviders(app, resApp) {
		pluginApp, err := c.lookupApp(providerPluginName(p))
		if err != nil || pluginApp.Meta[metaPlugin] != "true" {
			continue
		}
		cli := plugin.CLIFromApp(pluginApp)
		return c.checkResourceImage(resApp, release, cli.ResourceImageMinimum("", newJob.Args), maintenanceHint(cli, app, resApp))
	}
	return nil
}

// pluginJobStarter is who starts a plugin job on app, for the job token
// (NEW-89): a cluster admin, or a user and the fine permissions that user's
// token holds on app.
func pluginJobStarter(tok *authorizer.Token, app *ct.App) pluginjobtoken.Starter {
	if tok.HasClusterAdmin() {
		return pluginjobtoken.Starter{Admin: true, Permissions: authz.ExpandedAppPermissions([]string{authz.PermAppAdmin})}
	}
	st := pluginjobtoken.Starter{Permissions: authz.ExpandedAppPermissions(authz.GrantFor(tok, app.ID))}
	if authz.UserBound(tok) {
		st.UserID = tok.UserID
	}
	return st
}

// pluginResourceAttached reports whether resApp is an instance of pluginApp
// attached to app: a resource row of app whose provider is that plugin's API
// and whose env names resApp (FLYNN_REDIS=redis-..., FLYNN_POSTGRES=...).
// Resource rows are written only by providers and the cluster key.
func (c *controllerAPI) pluginResourceAttached(app, pluginApp, resApp *ct.App) bool {
	return slices.ContainsFunc(c.resourceProviders(app, resApp), func(p *ct.Provider) bool {
		return providerServesPlugin(p, pluginApp)
	})
}

// resourceProviders are the providers of the resource rows of app whose env
// names resApp.
func (c *controllerAPI) resourceProviders(app, resApp *ct.App) []*ct.Provider {
	if c.resourceRepo == nil || c.providerRepo == nil || resApp == nil || !resApp.System() {
		return nil
	}
	list, err := c.resourceRepo.AppList(app.ID)
	if err != nil {
		return nil
	}
	var out []*ct.Provider
	for _, r := range list {
		if r == nil || !envNames(r.Env, resApp.Name) {
			continue
		}
		if data, err := c.providerRepo.Get(r.ProviderID); err == nil {
			out = append(out, data.(*ct.Provider))
		}
	}
	return out
}

func envNames(env map[string]string, name string) bool {
	for _, v := range env {
		if v == name {
			return true
		}
	}
	return false
}

// providerServesPlugin is true when the provider URL is the plugin app's
// discoverd service (http://redis-plugin.discoverd/clusters).
func providerServesPlugin(p *ct.Provider, pluginApp *ct.App) bool {
	name := providerPluginName(p)
	return name != "" && pluginApp != nil && strings.EqualFold(name, pluginApp.Name)
}

// providerPluginName is the plugin app a provider's URL names, or "".
func providerPluginName(p *ct.Provider) string {
	if p == nil {
		return ""
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return ""
	}
	name, ok := strings.CutSuffix(strings.ToLower(u.Hostname()), ".discoverd")
	if !ok {
		return ""
	}
	return name
}

// pluginAPIBase is where the controller sends a proxied plugin API call:
// any instance of the plugin's API, or its discoverd leader. Tests replace
// it.
func (c *controllerAPI) pluginAPIBase(pluginApp *ct.App, leader bool) string {
	if c.pluginAPIBaseFn != nil {
		return c.pluginAPIBaseFn(pluginApp, leader)
	}
	svc := c.pluginAPIService(pluginApp)
	if leader {
		return "http://leader." + svc + ".discoverd"
	}
	return "http://" + svc + ".discoverd"
}

// pluginAPIService is the discoverd service the plugin's API registers: the
// one its current release's web process names (scheduler, github; NEW-89),
// else the plugin app's name (redis-plugin, postgres-plugin).
func (c *controllerAPI) pluginAPIService(pluginApp *ct.App) string {
	if c.appRepo != nil {
		if rel, err := c.appRepo.GetRelease(pluginApp.ID); err == nil && rel != nil {
			if web, ok := rel.Processes["web"]; ok {
				for _, p := range web.Ports {
					if p.Service != nil && strings.TrimSpace(p.Service.Name) != "" {
						return strings.TrimSpace(p.Service.Name)
					}
				}
				if strings.TrimSpace(web.Service) != "" {
					return strings.TrimSpace(web.Service)
				}
			}
		}
	}
	return pluginApp.Name
}

// pluginCallerKey is the key the plugin verifies the caller header with:
// the cluster key every plugin holds as CONTROLLER_KEY.
func (c *controllerAPI) pluginCallerKey() string {
	for _, k := range c.config.keys {
		if k = strings.TrimSpace(k); k != "" {
			return k
		}
	}
	key := firstNonEmpty(os.Getenv("AUTH_KEY"), os.Getenv("CONTROLLER_KEY"))
	return strings.TrimSpace(strings.Split(key, ",")[0])
}

// PluginAPIProxy forwards a plugin API job's request to its plugin. The
// route requirement already checked that the caller is a plugin-job token
// for this app. The token stops working once its job is down (the job row
// says so), even before it expires. The plugin gets no controller key: only
// a signed caller identity naming the app and the job.
func (c *controllerAPI) PluginAPIProxy(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	c.pluginAPIProxy(ctx, w, req, false)
}

// PluginAPILeaderProxy is PluginAPIProxy to the plugin API's discoverd
// leader (/apps/:id/plugin-api-leader/*path, NEW-88).
func (c *controllerAPI) PluginAPILeaderProxy(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	c.pluginAPIProxy(ctx, w, req, true)
}

func (c *controllerAPI) pluginAPIProxy(ctx context.Context, w http.ResponseWriter, req *http.Request, leader bool) {
	app := c.getApp(ctx)
	claims, ok := pluginjobtoken.Parse(authz.TokenFromContext(ctx))
	if !ok || claims.AppID != app.ID {
		httphelper.Forbidden(w, "a plugin job token for this app is required")
		return
	}
	if job, err := c.jobRepo.Get(claims.JobID); err == nil {
		if job.AppID != app.ID {
			httphelper.Forbidden(w, "a plugin job token for this app is required")
			return
		}
		if job.IsDown() {
			httphelper.Error(w, httphelper.JSONError{Code: httphelper.UnauthorizedErrorCode, Message: "this plugin job token is no longer valid: its job has stopped"})
			return
		}
	}
	pluginApp, err := c.lookupApp(claims.PluginAppID)
	if err != nil || pluginApp.Meta[metaPlugin] != "true" {
		httphelper.Forbidden(w, "the plugin this token was minted for is not installed")
		return
	}
	params, _ := ctxhelper.ParamsFromContext(ctx)
	uri := "/" + strings.TrimPrefix(params.ByName("path"), "/")
	if req.URL.RawQuery != "" {
		uri += "?" + req.URL.RawQuery
	}
	// NEW-89: the grant on this app also carries the permissions the job's
	// starter held on it, so a plugin API applies that user's own rights
	// (caller.Can). They name this app only.
	perms := append([]string{authz.PermPluginJob}, claims.Starter.Permissions...)
	c.forwardToPlugin(w, req, pluginApp, leader, uri, plugincaller.Caller{
		AppGrants: []plugincaller.AppGrant{{AppID: app.ID, Permissions: perms}},
		PluginJob: &plugincaller.PluginJob{
			AppID:          app.ID,
			AppName:        app.Name,
			OwnerAccount:   app.OwnerAccount,
			JobID:          claims.JobID,
			Plugin:         pluginApp.ID,
			UserID:         claims.Starter.UserID,
			StartedByAdmin: claims.Starter.Admin,
		},
	})
}

// RunPluginAccountCommand is POST /plugin-api/:plugin/cli: a plugin that sets
// cli.account_api runs one of its account commands for the caller (NEW-92).
// The route requirement refuses every token that is not a user's own login or
// a cluster admin's. The plugin gets the caller's identity from their token as
// expandToken left it, no key, and nothing else that the client sent.
func (c *controllerAPI) RunPluginAccountCommand(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	caller := plugincaller.FromToken(authz.TokenFromContext(ctx))
	if caller == nil {
		httphelper.Forbidden(w, "a user login is required")
		return
	}
	if !caller.Admin {
		// The token of a user who was deleted is good until it expires, and
		// what they had in the plugin still has their name on it.
		if _, err := c.tenancy.GetUser(caller.UserID); err == data.ErrNotFound {
			httphelper.Forbidden(w, "the user of this login does not exist")
			return
		} else if err != nil {
			respondWithError(w, err)
			return
		}
	}
	params, _ := ctxhelper.ParamsFromContext(ctx)
	pluginApp, err := c.lookupApp(params.ByName("plugins_id"))
	if err == nil && pluginApp.Meta[metaPlugin] == "true" {
		if cli := plugin.CLIFromApp(pluginApp); cli != nil && cli.AccountAPI {
			body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxPluginCommand))
			if err != nil {
				httphelper.ValidationError(w, "args", err.Error())
				return
			}
			c.runPluginCommand(w, req, pluginApp, cli, authz.TokenFromContext(ctx), *caller, body)
			return
		}
	}
	if err != nil && err != data.ErrNotFound {
		respondWithError(w, err)
		return
	}
	httphelper.ObjectNotFoundError(w, "no installed plugin of this name runs account commands")
}

// forwardToPlugin sends req to uri of the plugin's API as caller. The plugin
// gets the signed identity instead of the client's credential.
func (c *controllerAPI) forwardToPlugin(w http.ResponseWriter, req *http.Request, pluginApp *ct.App, leader bool, uri string, caller plugincaller.Caller) {
	out, err := http.NewRequest(req.Method, c.pluginAPIBase(pluginApp, leader)+uri, req.Body)
	if err != nil {
		respondWithError(w, err)
		return
	}
	out = out.WithContext(req.Context())
	out.ContentLength = req.ContentLength
	for _, h := range []string{"Content-Type", "Accept", "Last-Event-Id"} {
		if v := req.Header.Get(h); v != "" {
			out.Header.Set(h, v)
		}
	}
	v, err := plugincaller.Sign(c.pluginCallerKey(), caller, out.Method, uri, time.Now())
	if err != nil {
		respondWithError(w, err)
		return
	}
	plugincaller.SetHeader(out.Header, v)
	res, sent := c.sendToPlugin(w, pluginApp, out)
	if res == nil {
		if sent {
			// The plugin may have done it: only a read is safe to repeat.
			httphelper.Error(w, httphelper.JSONError{
				Code:    httphelper.ServiceUnavailableErrorCode,
				Message: fmt.Sprintf("the API of %s did not answer: the request may have run", pluginApp.Name),
				Retry:   out.Method == http.MethodGet || out.Method == http.MethodHead,
			})
		}
		return
	}
	defer res.Body.Close()
	for k, vs := range res.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	flushCopy(w, res.Body)
}

// flushCopy copies body to w and flushes after each read, so progress lines
// and streamed dumps reach the job as the plugin writes them.
func flushCopy(w http.ResponseWriter, body io.Reader) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if f != nil {
				f.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
