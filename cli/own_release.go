package main

import (
	"fmt"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// appRelease is the release id of app. Only a cluster admin may read a release by its ID
// alone: a user of the app gets it from the releases of the app (NEW-254).
func appRelease(client controller.Client, app, id string) (*ct.Release, error) {
	release, err := client.GetRelease(id)
	if app == "" || !httphelper.IsForbidden(err) {
		return release, err
	}
	// Most callers want the current one. It can belong to another app (CORE-52-F1), and
	// then it is not in the list.
	if release, err := client.GetAppRelease(app); err == nil && release.ID == id {
		return release, nil
	}
	list, err := client.AppReleaseList(app)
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
