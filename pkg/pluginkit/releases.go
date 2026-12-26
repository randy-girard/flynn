package pluginkit

import (
	"maps"
	"sync"

	ct "github.com/randy-girard/flynn/controller/types"
)

// AppReleaser is the part of the controller client that Releases needs.
type AppReleaser interface {
	AppList() ([]*ct.App, error)
	GetAppRelease(appID string) (*ct.Release, error)
}

// Releases keeps the last release read of each app. A plugin runs several API
// processes, and what one of them did to an instance is only in the instance's
// release, so each reads all of them on every request and every pass of its
// watch. A release never changes and the app list names the current one of each
// app, so only a new one has to be read. The zero value is ready to use.
type Releases struct {
	mu    sync.Mutex
	byApp map[string]*ct.Release
}

// Reader is c for one pass: AppList first, then GetAppRelease by app ID, which
// asks c only for a release that is new since an earlier pass. The caller may
// change the env of a release it gets.
func (r *Releases) Reader(c AppReleaser) AppReleaser {
	return &releaseReader{AppReleaser: c, have: r, listed: map[string]string{}}
}

type releaseReader struct {
	AppReleaser
	have   *Releases
	listed map[string]string
}

func (r *releaseReader) AppList() ([]*ct.App, error) {
	apps, err := r.AppReleaser.AppList()
	if err != nil {
		return nil, err
	}
	for _, app := range apps {
		if app != nil && app.ReleaseID != "" {
			r.listed[app.ID] = app.ReleaseID
		}
	}
	r.have.mu.Lock()
	defer r.have.mu.Unlock()
	maps.DeleteFunc(r.have.byApp, func(id string, _ *ct.Release) bool { return r.listed[id] == "" })
	return apps, nil
}

func (r *releaseReader) GetAppRelease(id string) (*ct.Release, error) {
	r.have.mu.Lock()
	rel := r.have.byApp[id]
	r.have.mu.Unlock()
	if rel == nil || rel.ID != r.listed[id] {
		var err error
		rel, err = r.AppReleaser.GetAppRelease(id)
		if err != nil || rel == nil || rel.ID == "" || rel.ID != r.listed[id] {
			return rel, err
		}
		r.have.mu.Lock()
		if r.have.byApp == nil {
			r.have.byApp = map[string]*ct.Release{}
		}
		r.have.byApp[id] = rel
		r.have.mu.Unlock()
	}
	out := *rel
	out.Env = maps.Clone(rel.Env)
	return &out, nil
}
