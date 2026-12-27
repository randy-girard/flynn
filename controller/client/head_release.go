package controller

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// HeadReleaseID is the newest unfinished deployment's new release, else liveID.
// DeploymentList is newest-first.
func HeadReleaseID(liveID string, deps []*ct.Deployment) string {
	for _, d := range deps {
		if d == nil || d.FinishedAt != nil {
			continue
		}
		if id := strings.TrimSpace(d.NewReleaseID); id != "" {
			return id
		}
	}
	return strings.TrimSpace(liveID)
}

// HeadRelease is the release a new env/config change should fork: a queued or
// running deploy's new release, otherwise the live app release.
func HeadRelease(c Client, appID string) (*ct.Release, error) {
	if c == nil {
		return nil, nil
	}
	list, err := c.DeploymentList(appID)
	if err == nil {
		if id := HeadReleaseID("", list); id != "" {
			rel, err := ReleaseOfApp(c, appID, id)
			if err != nil { // the live one would drop what this deploy changes
				return nil, fmt.Errorf("read the release %s that is being deployed: %w", id, err)
			}
			return rel, nil
		}
	}
	return c.GetAppRelease(appID)
}

// ReleaseOfApp is the release id of app. Only a cluster admin may read a release by its ID
// alone: a user of the app gets it from the releases of the app (NEW-254).
func ReleaseOfApp(c Client, app, id string) (*ct.Release, error) {
	release, err := c.GetRelease(id)
	if app == "" || !httphelper.IsForbidden(err) {
		return release, err
	}
	// Most callers want the current one. It can belong to another app (CORE-52-F1), and
	// then it is not in the list.
	if release, err := c.GetAppRelease(app); err == nil && release.ID == id {
		return release, nil
	}
	list, err := c.AppReleaseList(app)
	if err != nil {
		return nil, err
	}
	for _, release := range list {
		if release.ID == id {
			return release, nil
		}
	}
	return nil, fmt.Errorf("%q has no release %s", app, id)
}

// OwnHeadRelease is HeadRelease for a push, which makes a new release of app (a
// name or an id) from it. An app can run the release of another one since before
// CORE-18: then it is an empty release, because a copy would give app the image
// and the env of the other one for good, and foreign is the id of what it runs. Only
// the build stack stays: it is no secret, and stack:set refuses such an app.
func OwnHeadRelease(c Client, app string) (release *ct.Release, foreign string, err error) {
	release, err = HeadRelease(c, app)
	if err != nil || release == nil || release.AppID == "" || release.AppID == app {
		return release, "", err // an older controller does not say whose it is
	}
	a, err := c.GetApp(app)
	if err != nil {
		return nil, "", err
	}
	if release.AppID == a.ID {
		return release, "", nil
	}
	empty := &ct.Release{}
	if stack := release.Env["FLYNN_STACK"]; stack != "" {
		empty.Env = map[string]string{"FLYNN_STACK": stack}
	}
	return empty, release.ID, nil
}

// ForeignReleaseNote tells the owner of app why a push starts from nothing.
func ForeignReleaseNote(app, foreign string) string {
	return fmt.Sprintf("%s runs release %s of another app. This push takes over neither its env nor its process types: set what the app needs with `flynn -a %s env:set`", app, foreign, app)
}
