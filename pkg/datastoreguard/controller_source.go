package datastoreguard

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// Controller is the part of the controller client a datastore plugin hands
// the guard. The plugin's own client (CONTROLLER_KEY) satisfies it.
type Controller interface {
	AppList() ([]*ct.App, error)
	ResourceListAll() ([]*ct.Resource, error)
	GetAppRelease(appID string) (*ct.Release, error)
}

// ControllerSource is the guard's view of the cluster through the controller
// API, for plugins that cannot read the controller database. It lists apps
// and resources once, then reads the release of only those apps that can
// count as a reference: the datastore's own owner account, or an app
// attached to a resource that points at the datastore.
type ControllerSource struct {
	c Controller
}

// NewControllerSource wraps a controller client. A nil client refuses every
// check.
func NewControllerSource(c Controller) *ControllerSource {
	return &ControllerSource{c: c}
}

// AppRefs reads every app's release; ReferencingApp uses AppRefsFor instead.
func (s *ControllerSource) AppRefs() ([]AppRef, error) {
	return s.refs("")
}

// AppRefsFor is AppRefs with Env filled only for apps that could reference
// appName. The others keep a nil Env, which ReferencingApp skips anyway.
func (s *ControllerSource) AppRefsFor(appName string) ([]AppRef, error) {
	return s.refs(strings.TrimSpace(appName))
}

func (s *ControllerSource) refs(appName string) ([]AppRef, error) {
	if s == nil || s.c == nil {
		return nil, fmt.Errorf("no controller client")
	}
	apps, err := s.c.AppList()
	if err != nil {
		return nil, err
	}
	resources, err := s.c.ResourceListAll()
	if err != nil {
		return nil, err
	}
	resourceEnvs := make(map[string][]map[string]string)
	for _, r := range resources {
		if r == nil || len(r.Env) == 0 {
			continue
		}
		for _, id := range r.Apps {
			resourceEnvs[id] = append(resourceEnvs[id], r.Env)
		}
	}
	var target *ct.App
	if appName != "" {
		for _, app := range apps {
			if app != nil && strings.EqualFold(app.Name, appName) {
				target = app
				break
			}
		}
	}
	refs := make([]AppRef, 0, len(apps))
	for _, app := range apps {
		if app == nil {
			continue
		}
		ref := AppRef{ID: app.ID, Name: app.Name, OwnerAccount: app.OwnerAccount, ResourceEnvs: resourceEnvs[app.ID]}
		if appName != "" && strings.EqualFold(app.Name, appName) {
			refs = append(refs, ref)
			continue
		}
		if appName == "" || target == nil || app.OwnerAccount == target.OwnerAccount || attachedTo(ref, appName) {
			rel, err := s.c.GetAppRelease(app.ID)
			if err != nil && !notFound(err) {
				return nil, err
			}
			if err == nil && rel != nil {
				ref.Env = rel.Env
			}
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// targetedSource is a Source that can skip work for apps that cannot count
// for one datastore.
type targetedSource interface {
	AppRefsFor(appName string) ([]AppRef, error)
}

func notFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "404")
}
