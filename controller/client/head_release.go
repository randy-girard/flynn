package controller

import (
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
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
			if rel, rerr := c.GetRelease(id); rerr == nil {
				return rel, nil
			}
		}
	}
	return c.GetAppRelease(appID)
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
