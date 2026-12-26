package pluginkit

import (
	"errors"
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
)

// SwapCopy finds the follower that a swap of a primary onto another image made
// and that did not take over yet. A follower that is somebody's resource, or
// that waits for a failover, is not one: it can be on the new image because it
// was refreshed there, and the primary still needs its swap (NEW-151).
type SwapCopy struct {
	AddOns AddOns
	// LeaderEnv is the env key with the app of a follower's leader.
	LeaderEnv string
	// RoleEnv is the env key with the role of an instance. A deposed one is the
	// old primary that a promote retired: it names the promoted one as its
	// leader, and is not a copy of it.
	RoleEnv string
	// Image is the image of the copies that count. "" counts all.
	Image string
	// Instance tells whether an app is an instance of the plugin, Failover
	// whether the release env of one is that of a failover replica.
	Instance func(app string) bool
	Failover func(env map[string]string) bool
}

// Of returns the app of the copy for the primary leader, "" when there is none.
func (q SwapCopy) Of(c interface {
	AppList() ([]*ct.App, error)
	GetAppRelease(string) (*ct.Release, error)
}, leader string) (string, error) {
	lister, ok := c.(interface {
		ResourceListAll() ([]*ct.Resource, error)
	})
	if !ok {
		return "", errors.New("the controller client cannot list the resources")
	}
	apps, err := c.AppList()
	if err != nil {
		return "", fmt.Errorf("list the apps: %w", err)
	}
	var resources []*ct.Resource
	for _, app := range apps {
		if app == nil || app.Name == leader || !q.Instance(app.Name) {
			continue
		}
		rel, err := c.GetAppRelease(app.ID)
		if errors.Is(err, ct.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read the release of an instance: %w", err)
		}
		if strings.TrimSpace(rel.Env[q.LeaderEnv]) != leader || q.Failover(rel.Env) || strings.EqualFold(strings.TrimSpace(rel.Env[q.RoleEnv]), "deposed") {
			continue
		}
		if q.Image != "" && (len(rel.ArtifactIDs) == 0 || strings.TrimSpace(rel.ArtifactIDs[0]) != q.Image) {
			continue
		}
		if resources == nil {
			if resources, err = lister.ResourceListAll(); err != nil {
				return "", fmt.Errorf("list the resources: %w", err)
			}
		}
		if (Destroy{keys: q.AddOns, list: resources}).Named(app.Name, app.ID, rel.Env[q.AddOns.IDKey]) {
			continue
		}
		return app.Name, nil
	}
	return "", nil
}
