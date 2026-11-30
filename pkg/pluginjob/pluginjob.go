// Package pluginjob is the plugin side of plugin CLI jobs (NEW-44).
//
// The controller starts `flynn <plugin>:<task>` jobs on the user's app with
// a token for that one job (ct.PluginJobTokenEnv) and the plugin API URL
// (ct.PluginJobURLEnv), which is the controller's proxy for that app. A task
// sends its API calls there with SetAuth; the controller checks the token
// and forwards the call with a signed plugincaller header whose PluginJob
// names the app and the job. The plugin API accepts such a call with
// FromRequest and must then act only on resources attached to that app
// (Attached). An operator's task (flynn-host, a job on the plugin app) has
// no token and keeps sending the plugin's own key.
package pluginjob

import (
	"errors"
	"net/http"
	"os"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/plugincaller"
)

// ErrNoJob means the request carries no caller identity at all.
var ErrNoJob = errors.New("not a plugin job request")

// errInvalid is a caller identity that is not a plugin job of this plugin.
var errInvalid = errors.New("invalid plugin job caller")

// Token is the job's plugin token, empty outside a plugin API job.
func Token() string { return strings.TrimSpace(os.Getenv(ct.PluginJobTokenEnv)) }

// APIBase is the plugin API base URL a task calls: the controller proxy in a
// plugin API job, def otherwise. A trailing slash is dropped.
func APIBase(def string) string {
	if u := strings.TrimSpace(os.Getenv(ct.PluginJobURLEnv)); u != "" {
		return strings.TrimRight(u, "/")
	}
	return strings.TrimRight(def, "/")
}

// LeaderAPIBase is APIBase for a call the plugin serves only on the
// discoverd leader of its API (maintenance, scale): the controller's leader
// proxy (ct.PluginJobLeaderURLEnv) in a plugin API job, def otherwise. A
// trailing slash is dropped.
func LeaderAPIBase(def string) string {
	if u := strings.TrimSpace(os.Getenv(ct.PluginJobLeaderURLEnv)); u != "" {
		return strings.TrimRight(u, "/")
	}
	return strings.TrimRight(def, "/")
}

// SetAuth authenticates a task's API request: the job token as a bearer in a
// plugin API job, the plugin's key (appliancehttp.Key) otherwise.
func SetAuth(req *http.Request) {
	if req == nil {
		return
	}
	if tok := Token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
		return
	}
	appliancehttp.SetAuth(req, appliancehttp.Key())
}

// FromRequest returns the plugin job a request comes from. key is the
// cluster key the plugin holds (the controller signs the caller header with
// it) and self is the plugin's own app id (FLYNN_APP_ID): a job token minted
// for another plugin is refused. ErrNoJob means there is no caller header.
func FromRequest(r *http.Request, key, self string) (*plugincaller.PluginJob, error) {
	c, err := CallerFromRequest(r, key, self)
	if err != nil {
		return nil, err
	}
	job := *c.PluginJob
	return &job, nil
}

// CallerFromRequest is FromRequest returning the whole caller (NEW-89). Its
// AppGrants hold, on PluginJob.AppID only, plugin:job and the permissions the
// job's starter had on that app, so c.Can(job.AppID, "app:scale:write") is
// that user's own right. PluginJob.UserID and StartedByAdmin name the
// starter. The caller is never an admin.
func CallerFromRequest(r *http.Request, key, self string) (*plugincaller.Caller, error) {
	c, err := plugincaller.FromRequest(r, key)
	if errors.Is(err, plugincaller.ErrNoCaller) {
		return nil, ErrNoJob
	}
	if err != nil {
		return nil, err
	}
	self = strings.TrimSpace(self)
	if c.Admin || c.PluginJob == nil || self == "" || c.PluginJob.Plugin != self || strings.TrimSpace(c.PluginJob.AppID) == "" {
		return nil, errInvalid
	}
	return c, nil
}

// Lister lists the resources attached to an app (the plugin's controller
// client).
type Lister interface {
	AppResourceList(appID string) ([]*ct.Resource, error)
}

// Attached reports whether instance is a resource attached to the job's app:
// a resource row of that app whose env[envKey] (FLYNN_REDIS, FLYNN_POSTGRES,
// ...) is instance. A lookup error refuses.
func Attached(l Lister, job *plugincaller.PluginJob, envKey, instance string) bool {
	instance = strings.TrimSpace(instance)
	if l == nil || job == nil || job.AppID == "" || instance == "" {
		return false
	}
	list, err := l.AppResourceList(job.AppID)
	if err != nil {
		return false
	}
	for _, r := range list {
		if r != nil && strings.TrimSpace(r.Env[envKey]) == instance {
			return true
		}
	}
	return false
}
