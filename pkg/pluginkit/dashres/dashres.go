// Package dashres is what the dashboard of a datastore plugin does with add-ons:
// provision, detach and destroy (DATA-08).
package dashres

import (
	"errors"
	"fmt"
	"strings"

	"github.com/randy-girard/flynn/controller/authz"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// Provision, Detach and Destroy go through the controller like flynn
// addons:create, addons:detach and addons:destroy, so every instance has a
// resource row (provider, owner app, owner account, quota, events) and its env
// on the app.
//
// The controller calls are made with the dashboard user's own controller
// token (UserController), never the plugin's CONTROLLER_KEY, so the controller
// applies its own checks to the user: Manage on the app to provision, attach
// env or unbind, admin of the owner account to delete. The plugin also checks
// the session first, for a clear answer and so a session grant never widens
// what the user token allows:
//   - Provision and Detach need Manage or Admin on the app.
//   - Destroy needs Admin on the app, the owning app, and a typed
//     confirmation.
//   - Detach only unbinds an app attached to another app's resource; the
//     owning app cannot detach, it can only destroy.

// Client is the controller client these functions use. For a datastore that
// flynn has no rules for they also ask it for the plugin catalog, which the
// client of UserController has (see plugin.EnginesFor).
type Client interface {
	ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error)
	DeleteResource(providerID, resourceID string) (*ct.Resource, error)
	DeleteResourceApp(providerID, resourceID, appID string) (*ct.Resource, error)
	GetAppRelease(appID string) (*ct.Release, error)
	CreateRelease(appID string, release *ct.Release) error
	SetAppRelease(appID, releaseID string) error
	CreateDeployment(appID, releaseID string) (*ct.Deployment, error)
	AppResourceList(appID string) ([]*ct.Resource, error)
}

var (
	ErrNeedsManage = errors.New("permission denied: Provision and Detach need Manage or Admin on this app")
	ErrNeedsAdmin  = errors.New("permission denied: Destroy needs Admin on this app")
	ErrOwnerDetach = errors.New("this app owns the resource, so Detach does not apply; Destroy deletes it for every attached app")
	ErrNotOwner    = errors.New("this app is attached to the resource but does not own it; Detach unbinds it, only the owning app can Destroy it")
	ErrConfirm     = errors.New("Destroy needs confirm set to the resource name")
	ErrEnvLeft     = errors.New("deleted the resource, but its env is still on app")
	ErrNoClient    = errors.New("controller client is not configured")
	ErrNoToken     = errors.New("the dashboard session has no controller token; reload the dashboard and sign in again")
)

// ControllerURL is the controller the user's client calls; empty means
// http://controller.discoverd.
var ControllerURL = ""

// UserController is the controller client acting as the dashboard user
// whose token this is. Tests replace it.
var UserController = func(token string) (Client, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrNoToken
	}
	return controller.NewClientWithToken(ControllerURL, token)
}

// CanManage is Manage or Admin on the app, or cluster admin. The dashboard sends what
// a team role stands for, not its name.
func CanManage(perms []string) bool { return authz.HasAppPermission(perms, authz.PermAppWrite) }

// CanAdmin is Admin on the app, or cluster admin.
func CanAdmin(perms []string) bool { return authz.HasAppPermission(perms, authz.PermAppAdmin) }

func App(id, name string) *ct.App {
	return &ct.App{ID: strings.TrimSpace(id), Name: strings.TrimSpace(name)}
}

func appRef(app *ct.App) string {
	if app == nil {
		return ""
	}
	if app.ID != "" {
		return app.ID
	}
	return app.Name
}

// Provision creates a resource for appID through the controller (which
// calls this plugin's provider API and stores the resource) and sets its
// attachment env on the app, as flynn addons:create does.
func Provision(c Client, provider, appID string) (*ct.Resource, error) {
	if c == nil {
		return nil, ErrNoClient
	}
	res, err := c.ProvisionResource(&ct.ResourceReq{ProviderID: provider, Apps: []string{appID}})
	if err != nil {
		return nil, err
	}
	engines, err := plugin.EnginesFor(c, res.Env)
	if err == nil {
		err = applyEnv(c, appID, func(cur map[string]string) map[string]*string {
			out := map[string]*string{}
			for k, v := range engines.MergeAttachment(cur, res.Env, "", true) {
				out[k] = &v
			}
			return out
		})
	}
	if err != nil {
		return res, fmt.Errorf("created resource %s, but setting its env on the app failed: %w", res.ID, err)
	}
	return res, nil
}

// Detach unbinds app from a resource it is attached to but does not own,
// and removes the attachment env from the app. The resource stays.
func Detach(c Client, provider string, res *ct.Resource, app *ct.App) error {
	if c == nil {
		return ErrNoClient
	}
	if res.OwnedByApp(app) {
		return ErrOwnerDetach
	}
	engines, err := plugin.EnginesFor(c, res.Env)
	if err != nil {
		return err
	}
	if _, err := c.DeleteResourceApp(provider, res.ID, appRef(app)); err != nil {
		return err
	}
	return removeEnv(c, appRef(app), res, engines.UnsetAttachmentDetaching)
}

// Destroy deletes the resource app owns through the controller (which
// deprovisions it and drops the resource row) once confirm names it, then
// removes the attachment env from every app that was attached to it. After
// ErrEnvLeft the resource is gone.
func Destroy(c Client, provider string, res *ct.Resource, app *ct.App, confirm string, names ...string) error {
	if c == nil {
		return ErrNoClient
	}
	if !res.OwnedByApp(app) {
		return ErrNotOwner
	}
	if !Confirmed(confirm, append([]string{res.ID}, names...)...) {
		return ErrConfirm
	}
	engines, err := plugin.EnginesFor(c, res.Env)
	if err != nil {
		return err
	}
	if _, err := c.DeleteResource(provider, res.ID); err != nil {
		return err
	}
	var errs []error
	for i, id := range append([]string{appRef(app)}, res.Apps...) {
		if i > 0 && (id == "" || strings.EqualFold(id, app.ID) || strings.EqualFold(id, app.Name)) {
			continue
		}
		if err := removeEnv(c, id, res, engines.UnsetAttachmentKeeping); err != nil {
			errs = append(errs, fmt.Errorf("%w %s: %w", ErrEnvLeft, id, err))
		}
	}
	return errors.Join(errs...)
}

// removeEnv removes the attachment env of res from an app. A shared key that
// another resource of the app has too (a primary's TLS or ROLE next to its
// follower's) keeps, or gets back, that one's value.
func removeEnv(c Client, appID string, res *ct.Resource, unset func(release, resource map[string]string, remaining []map[string]string) map[string]*string) error {
	list, err := c.AppResourceList(appID)
	if err != nil {
		return err
	}
	var remaining []map[string]string
	for _, r := range list {
		if r != nil && r.ID != res.ID {
			remaining = append(remaining, r.Env)
		}
	}
	return applyEnv(c, appID, func(cur map[string]string) map[string]*string {
		return unset(cur, res.Env, remaining)
	})
}

// Confirmed is true when confirm equals one of names (case-insensitive).
func Confirmed(confirm string, names ...string) bool {
	confirm = strings.TrimSpace(confirm)
	if confirm == "" {
		return false
	}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && strings.EqualFold(n, confirm) {
			return true
		}
	}
	return false
}

// applyEnv mirrors flynn env:set: a new release with change applied,
// made current with SetAppRelease when it has no artifacts (no jobs start),
// deployed otherwise. An empty change does nothing.
func applyEnv(c Client, appID string, change func(map[string]string) map[string]*string) error {
	rel, err := c.GetAppRelease(appID)
	if err != nil && !errors.Is(err, controller.ErrNotFound) {
		return err
	}
	if rel == nil {
		rel = &ct.Release{}
	}
	diff := change(rel.Env)
	if len(diff) == 0 {
		return nil
	}
	next := *rel
	next.ID = ""
	next.Env = make(map[string]string, len(rel.Env)+len(diff))
	for k, v := range rel.Env {
		next.Env[k] = v
	}
	for k, v := range diff {
		if v == nil {
			delete(next.Env, k)
		} else {
			next.Env[k] = *v
		}
	}
	if err := c.CreateRelease(appID, &next); err != nil {
		return err
	}
	if len(next.ArtifactIDs) == 0 {
		return c.SetAppRelease(appID, next.ID)
	}
	_, err = c.CreateDeployment(appID, next.ID)
	return err
}
