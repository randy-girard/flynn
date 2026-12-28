// Package v1controller provides a client for v1 of the controller API.
package v1controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/stream"
	router "github.com/randy-girard/flynn/router/types"
)

// Client is a client for the v1 of the controller API.
type Client struct {
	*httpclient.Client
}

func (c *Client) SetKey(newKey string) {
	c.Key = newKey
}

// MarkUnreadable asks the controller for the rows whose secret cannot be decrypted, with the
// field Unreadable: see ct.UnreadableHeader. Call it before the first request.
func (c *Client) MarkUnreadable() {
	if c.Header == nil {
		c.Header = http.Header{}
	}
	c.Header.Set(ct.UnreadableHeader, "true")
}

type jobWatcher struct {
	events    chan *ct.Job
	stream    stream.Stream
	releaseID string
}

func (w *jobWatcher) WaitFor(expected ct.JobEvents, timeout time.Duration, callback func(*ct.Job) error) error {
	actual := make(ct.JobEvents)
	timeoutCh := time.After(timeout)
	for {
		select {
		case e, ok := <-w.events:
			if !ok {
				if err := w.stream.Err(); err != nil {
					return err
				}
				return fmt.Errorf("Event stream unexpectedly ended")
			}
			if _, ok := actual[e.Type]; !ok {
				actual[e.Type] = make(map[ct.JobState]int)
			}
			if w.releaseID != "" && w.releaseID != e.ReleaseID {
				continue
			}
			// treat the legacy "crashed" and "failed" states as "down"
			if e.State == ct.JobStateCrashed || e.State == ct.JobStateFailed {
				e.State = ct.JobStateDown
			}
			actual[e.Type][e.State] += 1
			if callback != nil {
				err := callback(e)
				if err != nil {
					return err
				}
			}
			if jobEventsEqual(expected, actual) {
				return nil
			}
		case <-timeoutCh:
			return fmt.Errorf("Timed out waiting for job events. Waited %.f seconds.\nexpected: %v\nactual: %v", timeout.Seconds(), expected, actual)
		}
	}
}

func (w *jobWatcher) Close() error {
	return w.stream.Close()
}

func newJobWatcher(events chan *ct.Job, stream stream.Stream, releaseID string) ct.JobWatcher {
	w := &jobWatcher{
		events:    events,
		stream:    stream,
		releaseID: releaseID,
	}
	return w
}

func jobEventsEqual(expected, actual ct.JobEvents) bool {
	for typ, events := range expected {
		diff, ok := actual[typ]
		if !ok {
			if len(events) == 0 {
				continue
			}
			return false
		}
		for state, count := range events {
			actualCount, ok := diff[state]
			if !ok || actualCount != count {
				return false
			}
		}
	}
	return true
}

// GetCACert returns the CA cert for the controller
func (c *Client) GetCACert() ([]byte, error) {
	var cert bytes.Buffer
	res, err := c.RawReq("GET", "/ca-cert", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if _, err := io.Copy(&cert, res.Body); err != nil {
		return nil, err
	}
	return cert.Bytes(), nil
}

// StreamFormations yields a series of ExpandedFormation into the provided channel.
// If since is not nil, only retrieves formation updates since the specified time.
func (c *Client) StreamFormations(since *time.Time, output chan<- *ct.ExpandedFormation) (stream.Stream, error) {
	if since == nil {
		s := time.Unix(0, 0)
		since = &s
	}
	t := since.UTC().Format(time.RFC3339Nano)
	return c.Stream("GET", "/formations?since="+t, nil, output)
}

// PutDomain migrates the cluster domain
func (c *Client) PutDomain(dm *ct.DomainMigration) error {
	if dm.Domain == "" {
		return errors.New("controller: missing domain")
	}
	if dm.OldDomain == "" {
		return errors.New("controller: missing old domain")
	}
	return c.Put("/domain", dm, dm)
}

// CreateArtifact creates a new artifact.
func (c *Client) CreateArtifact(artifact *ct.Artifact) error {
	return c.Post("/artifacts", artifact, artifact)
}

// CreateRelease creates a new release.
func (c *Client) CreateRelease(appID string, release *ct.Release) error {
	release.AppID = appID
	return c.Post("/releases", release, release)
}

// CreateApp creates a new app.
func (c *Client) CreateApp(app *ct.App) error {
	return c.Post("/apps", app, app)
}

// UpdateApp updates the meta and strategy using app.ID.
func (c *Client) UpdateApp(app *ct.App) error {
	if app.ID == "" {
		return errors.New("controller: missing id")
	}
	return c.Post(fmt.Sprintf("/apps/%s", app.ID), app, app)
}

// UpdateAppMeta updates the meta using app.ID, allowing empty meta to be set explicitly.
func (c *Client) UpdateAppMeta(app *ct.App) error {
	if app.ID == "" {
		return errors.New("controller: missing id")
	}
	return c.Post(fmt.Sprintf("/apps/%s/meta", app.ID), app, app)
}

// deletePollInterval is how often DeleteApp polls the app when it cannot
// read the app_deletion event. Tests shorten it.
var deletePollInterval = time.Second

// deleteAppTimeout bounds the wait for the deletion worker.
const deleteAppTimeout = 60 * time.Second

// DeleteApp deletes an app and waits for the deletion worker. A failed
// attempt is an *ct.AppDeletionRetryError: the worker keeps retrying. A
// token that may not read the app's events (a tenant's login token, with a
// controller from before NEW-249) gets a 403 on the event stream; DeleteApp then sends the DELETE anyway and
// polls the app until it is gone, and the result has SummaryUnknown set.
func (c *Client) DeleteApp(appID string) (*ct.AppDeletion, error) {
	events := make(chan *ct.Event)
	stream, err := c.StreamEvents(ct.StreamEventsOptions{
		AppID:       appID,
		ObjectTypes: []ct.EventType{ct.EventTypeAppDeletion},
	}, events)
	if err != nil {
		if eventsRefused(err) {
			return c.deleteAppPolling(appID)
		}
		return nil, err
	}
	defer stream.Close()

	if err := c.Delete(fmt.Sprintf("/apps/%s", appID), nil); err != nil {
		return nil, err
	}

	select {
	case event, ok := <-events:
		if !ok {
			// The access to the app goes away with the app, and the
			// controller can notice that before it sends the event.
			if err := stream.Err(); !eventsRefused(err) {
				return nil, err
			}
			return c.waitAppGone(appID)
		}
		var e ct.AppDeletionEvent
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return nil, err
		}
		if e.Error != "" {
			return nil, &ct.AppDeletionRetryError{Reason: e.Error}
		}
		return e.AppDeletion, nil
	case <-time.After(deleteAppTimeout):
		return nil, errors.New("timed out waiting for app deletion")
	}
}

// eventsRefused is a 401 or 403: this credential may do the work but not read
// the events of it, or not read the state in another way.
func eventsRefused(err error) bool {
	var jsonErr httphelper.JSONError
	if errors.As(err, &jsonErr) {
		return jsonErr.Code == httphelper.ForbiddenErrorCode || jsonErr.Code == httphelper.UnauthorizedErrorCode
	}
	return httpclient.IsUnauthorized(err)
}

func (c *Client) deleteAppPolling(appRef string) (*ct.AppDeletion, error) {
	app, err := c.GetApp(appRef)
	if err != nil {
		return nil, err
	}
	if err := c.Delete(fmt.Sprintf("/apps/%s", appRef), nil); err != nil {
		return nil, err
	}
	return c.waitAppGone(app.ID)
}

func (c *Client) waitAppGone(appID string) (*ct.AppDeletion, error) {
	deadline := time.Now().Add(deleteAppTimeout)
	for {
		cur, err := c.GetApp(appID)
		switch {
		// A tenant's grant goes away with its app, so the controller
		// answers a deleted app with 403 rather than 404.
		case isNotFound(err), eventsRefused(err):
			return &ct.AppDeletion{AppID: appID, SummaryUnknown: true}, nil
		case err != nil:
			return nil, err
		}
		if msg := strings.TrimSpace(cur.Meta[ct.AppMetaDeletionError]); msg != "" {
			return nil, &ct.AppDeletionRetryError{Reason: msg}
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for app deletion")
		}
		time.Sleep(deletePollInterval)
	}
}

func isNotFound(err error) bool {
	return err != nil && (err == ct.ErrNotFound || httphelper.IsObjectNotFoundError(err) || errors.Is(err, ct.ErrNotFound))
}

// CreateProvider creates a new provider.
func (c *Client) CreateProvider(provider *ct.Provider) error {
	return c.Post("/providers", provider, provider)
}

// UpdateProvider sets tenant_safe, and the URL if it is not empty, on the provider
// named by provider.ID, or provider.Name when ID is empty. It fills provider with
// the result: an older controller does not change the URL.
func (c *Client) UpdateProvider(provider *ct.Provider) error {
	id := provider.ID
	if id == "" {
		id = provider.Name
	}
	if id == "" {
		return errors.New("controller: provider id or name required")
	}
	body := struct {
		TenantSafe bool   `json:"tenant_safe"`
		URL        string `json:"url,omitempty"`
	}{provider.TenantSafe, provider.URL}
	return c.Put(fmt.Sprintf("/providers/%s", id), body, provider)
}

// DeleteProvider deletes the provider with this id or name. The controller
// refuses it while a resource of the provider exists.
func (c *Client) DeleteProvider(providerID string) error {
	return c.Delete(fmt.Sprintf("/providers/%s", providerID), nil)
}

// GetProvider returns the provider identified by providerID.
func (c *Client) GetProvider(providerID string) (*ct.Provider, error) {
	provider := &ct.Provider{}
	return provider, c.Get(fmt.Sprintf("/providers/%s", providerID), provider)
}

// ProvisionResource uses a provider to provision a new resource for the
// application. Returns details about the resource.
func (c *Client) ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error) {
	if req.ProviderID == "" {
		return nil, errors.New("controller: missing provider id")
	}
	res := &ct.Resource{}
	// Keep this client's dialer. flynn-host resolves *.discoverd without
	// system DNS; swapping in ProvisionClient makes that lookup fail.
	_, err := c.RawReqWithHTTP("POST", fmt.Sprintf("/providers/%s/resources", req.ProviderID), http.Header{
		"Accept":       []string{"application/json"},
		"Content-Type": []string{"application/json"},
	}, req, res, httphelper.ClientForProvision(c.HTTP))
	return res, err
}

// GetResource returns the resource identified by resourceID under providerID.
func (c *Client) GetResource(providerID, resourceID string) (*ct.Resource, error) {
	res := &ct.Resource{}
	err := c.Get(fmt.Sprintf("/providers/%s/resources/%s", providerID, resourceID), res)
	return res, err
}

// ResourceListAll returns all resources.
func (c *Client) ResourceListAll() ([]*ct.Resource, error) {
	var resources []*ct.Resource
	return resources, c.Get("/resources", &resources)
}

// ResourceList returns all resources under providerID.
func (c *Client) ResourceList(providerID string) ([]*ct.Resource, error) {
	var resources []*ct.Resource
	return resources, c.Get(fmt.Sprintf("/providers/%s/resources", providerID), &resources)
}

// AddResourceApp adds appID to the resource identified by resourceID and returns the resource
func (c *Client) AddResourceApp(providerID, resourceID, appID string) (*ct.Resource, error) {
	var resource *ct.Resource
	return resource, c.Put(fmt.Sprintf("/providers/%s/resources/%s/apps/%s", providerID, resourceID, appID), nil, &resource)
}

// DeleteResourceApp removes appID from the resource identified by resourceID and returns the resource
func (c *Client) DeleteResourceApp(providerID, resourceID, appID string) (*ct.Resource, error) {
	var resource *ct.Resource
	return resource, c.Delete(fmt.Sprintf("/providers/%s/resources/%s/apps/%s", providerID, resourceID, appID), &resource)
}

// ListPluginAddons returns plugin-owned add-ons on appID (scheduler).
func (c *Client) ListPluginAddons(appID string) ([]*ct.PluginAddon, error) {
	var addons []*ct.PluginAddon
	return addons, c.Get(fmt.Sprintf("/apps/%s/plugin-addons", appID), &addons)
}

// PutPluginAddon adds a plugin-owned add-on such as scheduler.
func (c *Client) PutPluginAddon(appID, addonType string) (*ct.PluginAddon, error) {
	var addon *ct.PluginAddon
	return addon, c.Put(fmt.Sprintf("/apps/%s/plugin-addons/%s", appID, addonType), nil, &addon)
}

// DeletePluginAddon removes a plugin-owned add-on.
func (c *Client) DeletePluginAddon(appID, addonType string) error {
	return c.Delete(fmt.Sprintf("/apps/%s/plugin-addons/%s", appID, addonType), nil)
}

// AppResourceList returns a list of all resources under appID.
func (c *Client) AppResourceList(appID string) ([]*ct.Resource, error) {
	var resources []*ct.Resource
	return resources, c.Get(fmt.Sprintf("/apps/%s/resources", appID), &resources)
}

// PutResource updates a resource.
func (c *Client) PutResource(resource *ct.Resource) error {
	if resource.ID == "" || resource.ProviderID == "" {
		return errors.New("controller: missing id and/or provider id")
	}
	return c.Put(fmt.Sprintf("/providers/%s/resources/%s", resource.ProviderID, resource.ID), resource, resource)
}

// DeleteResource deprovisions and deletes the resource identified by resourceID under providerID.
func (c *Client) DeleteResource(providerID, resourceID string) (*ct.Resource, error) {
	res := &ct.Resource{}
	_, err := c.RawReqWithHTTP("DELETE", fmt.Sprintf("/providers/%s/resources/%s", providerID, resourceID), http.Header{
		"Accept": []string{"application/json"},
	}, nil, res, httphelper.ClientForProvision(c.HTTP))
	return res, err
}

func (c *Client) PutScaleRequest(req *ct.ScaleRequest) error {
	if req.AppID == "" || req.ReleaseID == "" {
		return errors.New("controller: missing app id and/or release id")
	}
	return c.Put(fmt.Sprintf("/apps/%s/scale/%s", req.AppID, req.ReleaseID), req, req)
}

func (c *Client) ScaleAppRelease(appID, releaseID string, opts ct.ScaleOptions) error {
	if opts.Processes == nil && opts.Tags == nil {
		return errors.New("controller: missing processes or tags")
	}
	if opts.Timeout == nil {
		opts.Timeout = &ct.DefaultScaleTimeout
	}

	var events chan *ct.Event
	var stream stream.Stream
	var refused bool
	var before []*ct.Job
	var beforeErr error
	if !opts.NoWait {
		events = make(chan *ct.Event)
		var err error
		stream, err = c.StreamEvents(ct.StreamEventsOptions{
			AppID: appID,
			ObjectTypes: []ct.EventType{
				ct.EventTypeJob,
				ct.EventTypeScaleRequest,
			},
		}, events)
		switch {
		case eventsRefused(err):
			refused = true
			before, beforeErr = c.appJobsActive(appID)
		case err != nil:
			return err
		default:
			defer stream.Close()
		}
	}

	scaleReq := &ct.ScaleRequest{
		AppID:     appID,
		ReleaseID: releaseID,
		State:     ct.ScaleRequestStatePending,
	}
	if opts.Processes != nil {
		scaleReq.NewProcesses = &opts.Processes
	}
	if opts.Tags != nil {
		scaleReq.NewTags = &opts.Tags
	}
	if err := c.PutScaleRequest(scaleReq); err != nil {
		return err
	}

	if opts.ScaleRequestCallback != nil {
		opts.ScaleRequestCallback(scaleReq)
	}

	if opts.NoWait {
		return nil
	}
	if refused {
		return c.pollScale(appID, releaseID, opts, before, beforeErr)
	}

	timeout := time.After(*opts.Timeout)
	var stall <-chan time.Time
	if probeScaleStall(*opts.Timeout) {
		tick := time.NewTicker(ct.ScaleStallPollInterval)
		defer tick.Stop()
		stall = tick.C
	}
	seenStarting := make(map[string]time.Time)
	var loading string // the jobs that waited for image layers at the last look
	satisfiedPolls := 0
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("event stream closed unexpectedly: %s", stream.Err())
			}
			switch event.ObjectType {
			case ct.EventTypeJob:
				if opts.JobEventCallback == nil {
					continue
				}
				var job ct.Job
				if err := json.Unmarshal(event.Data, &job); err != nil {
					continue
				}
				if job.ReleaseID != releaseID {
					continue
				}
				if err := opts.JobEventCallback(&job); err != nil {
					return err
				}
			case ct.EventTypeScaleRequest:
				var req ct.ScaleRequest
				if err := json.Unmarshal(event.Data, &req); err != nil {
					continue
				}
				if req.ID != scaleReq.ID {
					continue
				}
				switch req.State {
				case ct.ScaleRequestStateCancelled:
					return errScaleCancelled
				case ct.ScaleRequestStateComplete:
					return nil
				}
			}
		case <-opts.Stop:
			return ct.ErrScalingStopped
		case <-timeout:
			err := fmt.Errorf("timed out waiting for scale to complete (waited %.f seconds)", opts.Timeout.Seconds())
			if loading != "" {
				err = fmt.Errorf("%s: a host took long to fetch or unpack the image layers of %s", err, loading)
			}
			return err
		case <-stall:
			jobs, err := c.jobListProbe(appID, ct.ScaleJobListProbeTimeout, c.JobList)
			if err == errJobListTimeout {
				return ct.ErrScaleJobListHung(ct.ScaleJobListProbeTimeout)
			}
			if err != nil {
				continue
			}
			if err := ct.ErrJobsStuckStarting(jobs, releaseID, time.Now(), seenStarting); err != nil {
				return err
			}
			loading = ct.JobsLoadingLayers(jobs, releaseID)
			if !ct.ScaleSatisfied(jobs, releaseID, opts.Processes) {
				satisfiedPolls = 0
				continue
			}
			if satisfiedPolls++; satisfiedPolls >= 2 {
				return nil
			}
		}
	}
}

// probeScaleStall is ct.ShouldProbeScaleStall. Tests look at every scale.
var probeScaleStall = ct.ShouldProbeScaleStall

var errJobListTimeout = errors.New("job list probe timed out")

func (c *Client) jobListProbe(appID string, d time.Duration, get func(appID string) ([]*ct.Job, error)) ([]*ct.Job, error) {
	type result struct {
		jobs []*ct.Job
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		jobs, err := get(appID)
		ch <- result{jobs, err}
	}()
	select {
	case r := <-ch:
		return r.jobs, r.err
	case <-time.After(d):
		return nil, errJobListTimeout
	}
}

// PutFormation updates an existing formation.
func (c *Client) PutFormation(formation *ct.Formation) error {
	if formation.AppID == "" || formation.ReleaseID == "" {
		return errors.New("controller: missing app id and/or release id")
	}
	return c.Put(fmt.Sprintf("/apps/%s/formations/%s", formation.AppID, formation.ReleaseID), formation, formation)
}

// PutJob updates an existing job.
func (c *Client) PutJob(job *ct.Job) error {
	if job.UUID == "" || job.AppID == "" {
		return errors.New("controller: missing job uuid and/or app id")
	}
	return c.Put(fmt.Sprintf("/apps/%s/jobs/%s", job.AppID, job.UUID), job, job)
}

// DeleteJob kills a specific job id under the specified app.
func (c *Client) DeleteJob(appID, jobID string) error {
	// The host lets the process end first.
	res, err := c.RawReqWithHTTP("DELETE", fmt.Sprintf("/apps/%s/jobs/%s", appID, jobID), http.Header{
		"Accept": []string{"application/json"},
	}, nil, nil, httphelper.ClientForStop(c.HTTP))
	if err == nil {
		res.Body.Close()
	}
	return err
}

// SetAppRelease sets the specified release as the current release for an app.
func (c *Client) SetAppRelease(appID, releaseID string) error {
	return c.Put(fmt.Sprintf("/apps/%s/release", appID), &ct.Release{ID: releaseID}, nil)
}

// GetAppRelease returns the current release of an app.
func (c *Client) GetAppRelease(appID string) (*ct.Release, error) {
	release := &ct.Release{}
	return release, c.Get(fmt.Sprintf("/apps/%s/release", appID), release)
}

// RouteList returns every route the caller can see. It walks pages of
// controllerListPageSize. A short page is the end. The first body longer
// than that is an old controller that ignored count, and it is the whole
// list. A later page that repeats an id or ignores the cursor is an error.
// An error returns no slice, so a caller cannot treat page one as complete.
func (c *Client) RouteList() ([]*router.Route, error) {
	var out []*router.Route
	seen := map[string]struct{}{}
	var before, beforeID string
	for {
		q := url.Values{}
		q.Set("count", strconv.Itoa(controllerListPageSize))
		if before != "" {
			q.Set("before", before)
			q.Set("before_id", beforeID)
		}
		var page []*router.Route
		if err := c.Get("/routes?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		if before == "" && len(out) == 0 && len(page) > controllerListPageSize {
			return page, nil
		}
		if before != "" && len(page) > controllerListPageSize {
			return nil, errors.New("controller: route list page ignored cursor")
		}
		if len(page) == 0 {
			if out == nil {
				out = []*router.Route{}
			}
			return out, nil
		}
		if before != "" && sameIDs(len(out), len(page), func(i int) (string, string) {
			return routeListID(out[i]), routeListID(page[i])
		}) {
			// A controller from before paging ignores count and the cursor and
			// sent the whole list again: the first page was all of it.
			return out, nil
		}
		for _, route := range page {
			if route == nil || route.ID == "" {
				continue
			}
			id := route.Type + "/" + route.ID
			if _, ok := seen[id]; ok {
				return nil, fmt.Errorf("controller: route list page repeated %s", id)
			}
			seen[id] = struct{}{}
			out = append(out, route)
		}
		if len(page) < controllerListPageSize {
			return out, nil
		}
		last := page[len(page)-1]
		if last == nil || last.ID == "" || last.CreatedAt.IsZero() {
			return nil, errors.New("controller: route list page missing cursor")
		}
		nextID := last.Type + "/" + last.ID
		nextBefore := last.CreatedAt.UTC().Format(time.RFC3339Nano)
		if nextBefore == before && nextID == beforeID {
			return nil, errors.New("controller: route list cursor did not advance")
		}
		before, beforeID = nextBefore, nextID
	}
}

// AppRouteList returns all routes for an app.
func (c *Client) AppRouteList(appID string) ([]*router.Route, error) {
	var routes []*router.Route
	return routes, c.Get(fmt.Sprintf("/apps/%s/routes", appID), &routes)
}

// GetRoute returns details for the routeID under the specified app.
func (c *Client) GetRoute(appID string, routeID string) (*router.Route, error) {
	route := &router.Route{}
	return route, c.Get(fmt.Sprintf("/apps/%s/routes/%s", appID, routeID), route)
}

// CreateRoute creates a new route for the specified app.
func (c *Client) CreateRoute(appID string, route *router.Route) error {
	return c.Post(fmt.Sprintf("/apps/%s/routes", appID), route, route)
}

// UpdateRoute updates details for the routeID under the specified app.
func (c *Client) UpdateRoute(appID string, routeID string, route *router.Route) error {
	return c.Put(fmt.Sprintf("/apps/%s/routes/%s", appID, routeID), route, route)
}

// DeleteRoute deletes a route under the specified app.
func (c *Client) DeleteRoute(appID string, routeID string) error {
	return c.Delete(fmt.Sprintf("/apps/%s/routes/%s", appID, routeID), nil)
}

// DeleteRouteForAppDeletion deletes a route, including the undeletable cluster
// hostname, while an app is being removed.
func (c *Client) DeleteRouteForAppDeletion(appID string, routeID string) error {
	return c.Delete(fmt.Sprintf("/apps/%s/routes/%s?app_deletion=1", appID, routeID), nil)
}

// GetFormation returns details for the specified formation under app and
// release.
func (c *Client) GetFormation(appID, releaseID string) (*ct.Formation, error) {
	formation := &ct.Formation{}
	return formation, c.Get(fmt.Sprintf("/apps/%s/formations/%s", appID, releaseID), formation)
}

// GetExpandedFormation returns expanded details for the specified formation
// under app and release.
func (c *Client) GetExpandedFormation(appID, releaseID string) (*ct.ExpandedFormation, error) {
	formation := &ct.ExpandedFormation{}
	return formation, c.Get(fmt.Sprintf("/apps/%s/formations/%s?expand=true", appID, releaseID), formation)
}

// FormationList returns a list of all formations under appID.
func (c *Client) FormationList(appID string) ([]*ct.Formation, error) {
	var formations []*ct.Formation
	return formations, c.Get(fmt.Sprintf("/apps/%s/formations", appID), &formations)
}

// FormationListActive returns a list of all active formations (i.e. formations
// whose process count is greater than zero).
func (c *Client) FormationListActive() ([]*ct.ExpandedFormation, error) {
	var formations []*ct.ExpandedFormation
	return formations, c.Get("/formations?active=true", &formations)
}

// DeleteFormation deletes the formation matching appID and releaseID.
func (c *Client) DeleteFormation(appID, releaseID string) error {
	return c.Delete(fmt.Sprintf("/apps/%s/formations/%s", appID, releaseID), nil)
}

// GetRelease returns details for the specified release.
func (c *Client) GetRelease(releaseID string) (*ct.Release, error) {
	release := &ct.Release{}
	return release, c.Get(fmt.Sprintf("/releases/%s", releaseID), release)
}

// GetArtifact returns details for the specified artifact.
func (c *Client) GetArtifact(artifactID string) (*ct.Artifact, error) {
	artifact := &ct.Artifact{}
	return artifact, c.Get(fmt.Sprintf("/artifacts/%s", artifactID), artifact)
}

// GetApp returns details for the specified app.
func (c *Client) GetApp(appID string) (*ct.App, error) {
	app := &ct.App{}
	return app, c.Get(fmt.Sprintf("/apps/%s", appID), app)
}

// GetAppLog returns a ReadCloser log stream of the app with ID appID. If lines
// is zero or above, the number of lines returned will be capped at that value.
// Otherwise, all available logs are returned. If follow is true, new log lines
// are streamed after the buffered log.
func (c *Client) GetAppLog(appID string, opts *logagg.LogOpts) (io.ReadCloser, error) {
	path := fmt.Sprintf("/apps/%s/log", appID)
	if opts != nil {
		if encodedQuery := opts.EncodedQuery(); encodedQuery != "" {
			path = fmt.Sprintf("%s?%s", path, encodedQuery)
		}
	}
	res, err := c.RawReq("GET", path, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// PutReleaseOutput stores the git-push transcript for a release.
func (c *Client) PutReleaseOutput(appID, releaseID string, body []byte) error {
	path := fmt.Sprintf("/apps/%s/releases/%s/output", appID, releaseID)
	header := http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}}
	res, err := c.RawReq("PUT", path, header, bytes.NewReader(body), nil)
	if res != nil && res.Body != nil {
		res.Body.Close()
	}
	return err
}

// StreamAppLog is the same as GetAppLog but returns log lines via an SSE stream
func (c *Client) StreamAppLog(appID string, opts *logagg.LogOpts, output chan<- *ct.SSELogChunk) (stream.Stream, error) {
	path := fmt.Sprintf("/apps/%s/log", appID)
	if opts != nil {
		if encodedQuery := opts.EncodedQuery(); encodedQuery != "" {
			path = fmt.Sprintf("%s?%s", path, encodedQuery)
		}
	}
	return c.Stream("GET", path, nil, output)
}

// GetDeployment returns a deployment queued on the deployer.
func (c *Client) GetDeployment(deploymentID string) (*ct.Deployment, error) {
	res := &ct.Deployment{}
	return res, c.Get(fmt.Sprintf("/deployments/%s", deploymentID), res)
}

func (c *Client) CreateDeployment(appID, releaseID string) (*ct.Deployment, error) {
	deployment := &ct.Deployment{}
	// The deploy endpoint takes a release id. Posting a full Release also
	// sends blob_available (a bool, so it is never omitted) and the recorded
	// example no longer matches the deployment schema.
	body := struct {
		ID string `json:"id"`
	}{ID: releaseID}
	return deployment, c.Post(fmt.Sprintf("/apps/%s/deploy", appID), &body, deployment)
}

// DeploymentList returns a list of all deployments.
func (c *Client) DeploymentList(appID string) ([]*ct.Deployment, error) {
	var deployments []*ct.Deployment
	return deployments, c.Get(fmt.Sprintf("/apps/%s/deployments", appID), &deployments)
}

func convertEvents(appEvents chan *ct.Event, outputCh interface{}) {
	outValue := reflect.ValueOf(outputCh)
	msgType := outValue.Type().Elem().Elem()
	defer outValue.Close()
	for {
		a, ok := <-appEvents
		if !ok {
			return
		}
		e := reflect.New(msgType)
		if err := json.Unmarshal(a.Data, e.Interface()); err != nil {
			return
		}
		outValue.Send(e)
	}
}

func (c *Client) StreamDeployment(d *ct.Deployment, output chan *ct.DeploymentEvent) (stream.Stream, error) {
	appEvents := make(chan *ct.Event)
	go convertEvents(appEvents, output)
	return c.StreamEvents(ct.StreamEventsOptions{
		AppID:       d.AppID,
		ObjectID:    d.ID,
		ObjectTypes: []ct.EventType{ct.EventTypeDeployment},
		Past:        true,
	}, appEvents)
}

func (c *Client) DeployAppRelease(appID, releaseID string, stopWait <-chan struct{}) error {
	var d *ct.Deployment
	for {
		var err error
		d, err = c.CreateDeployment(appID, releaseID)
		if !ct.IsDeployInProgress(err) {
			if err != nil {
				return err
			}
			break
		}
		select {
		case <-time.After(deployWaitPollInterval):
		case <-stopWait:
			return errors.New("deploy wait cancelled")
		}
	}

	// if initial deploy, just stop here
	if d.FinishedAt != nil {
		return nil
	}

	interval := deployWaitPollInterval
	get := c.deploymentGetter(d)
	events := make(chan *ct.DeploymentEvent)
	stream, err := c.StreamDeployment(d, events)
	switch {
	case eventsRefused(err):
		// The deployment goes on, whoever may look at it.
		if _, err := get(); eventsRefused(err) {
			return errors.New("the deployment was started, but this credential may not read the deployments of the app, so it is not known when it is complete")
		}
		interval, stream = refusedPollInterval, nil
	case err != nil:
		return err
	default:
		defer stream.Close()
	}

	err = deployWait{
		events: events,
		get:    get,
		isCurrent: func(dep *ct.Deployment) (bool, error) {
			rel, err := c.GetAppRelease(dep.AppID)
			if err != nil {
				return false, err
			}
			return rel.ID == dep.NewReleaseID, nil
		},
		onFailed: func() error {
			return c.deploymentFailedMessage(d)
		},
		stopWait:   stopWait,
		interval:   interval,
		grace:      finishedWithoutOutcomeGrace,
		onProgress: logDeployProgress,
	}.run()
	if err != nil && stream != nil && stream.Err() != nil {
		return fmt.Errorf("%w (event stream ended: %s)", err, stream.Err())
	}
	return err
}

// deployWaitPollInterval is how often DeployAppRelease asks the controller
// whether a deployment finished. Postgres sirenia HA kills the primary mid-
// wait; the SSE stream can stay open without ever delivering "complete".
const deployWaitPollInterval = time.Second

// finishedWithoutOutcomeGrace is how long a deploy wait gives a deployment
// that has finished_at but no complete or failed status to show its outcome.
// A current controller writes finished_at and the outcome in one write
// (EDGE-75), so this only happens with an older one: it set finished_at
// before rolling a failed deploy back (up to about 40 s) and wrote the
// failed event after, and the complete event could be lost when the
// platform Postgres primary moved.
const finishedWithoutOutcomeGrace = 2 * time.Minute

// deploymentSucceeded reports whether GetDeployment shows a successful
// deploy. deployment_status() is the latest event's status, so only
// "complete" is a success: finished_at alone is not (EDGE-75).
func deploymentSucceeded(d *ct.Deployment) bool {
	return d != nil && d.Status == "complete"
}

// maxLookRefused is after how many answers in a row that the deployment is not there, or not for
// this credential, a wait without the events ends. A controller that starts can say that for a moment.
const maxLookRefused = 3

func logDeployProgress(e *ct.DeploymentEvent) {
	if e == nil {
		return
	}
	if e.Progress != "" {
		log15.Info("deployment progress", "progress", e.Progress, "job.type", e.JobType)
		return
	}
	if e.JobState != "" {
		log15.Info("deployment job event", "job.type", e.JobType, "job.state", e.JobState, "status", e.Status)
	}
}

// waitAppRelease waits for a deployment's outcome; see deployWait.
func waitAppRelease(events <-chan *ct.DeploymentEvent, get func() (*ct.Deployment, error), onFailed func() error, stopWait <-chan struct{}, interval time.Duration, onProgress func(*ct.DeploymentEvent)) error {
	return deployWait{
		events:     events,
		get:        get,
		onFailed:   onFailed,
		stopWait:   stopWait,
		interval:   interval,
		grace:      finishedWithoutOutcomeGrace,
		onProgress: onProgress,
	}.run()
}

// deployWait waits for a deployment to succeed or fail. It watches the
// event stream and also polls GetDeployment so a stalled SSE connection
// after a postgres restart cannot hang flynn-host update until stopWait
// (30m). The poll runs beside the stream read: GetDeployment blocks while
// the platform Postgres primary is down, and doing that poll on the stream
// goroutine drops the completion event.
//
// Success is a complete event or status. A failed event or status is a
// failure. finished_at with any other status is neither: the wait goes on
// for grace, and then fails with an error that says so, unless isCurrent
// shows the deployment's new release is the app's current release (the
// worker makes it current only after Perform succeeded, before finished_at:
// an older controller whose complete event was lost).
type deployWait struct {
	events     <-chan *ct.DeploymentEvent
	get        func() (*ct.Deployment, error)
	isCurrent  func(*ct.Deployment) (bool, error)
	onFailed   func() error
	stopWait   <-chan struct{}
	interval   time.Duration
	grace      time.Duration
	onProgress func(*ct.DeploymentEvent)
}

type deployPoll struct {
	dep *ct.Deployment
	err error
	// current: the new release is the app's current release (asked only
	// for a finished deployment without an outcome).
	current bool
}

func (w deployWait) run() error {
	interval := w.interval
	if interval <= 0 {
		interval = deployWaitPollInterval
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	failed := func() error {
		if w.onFailed != nil {
			return w.onFailed()
		}
		return errors.New("deployment failed")
	}
	// One poll at a time, off the select. A GetDeployment that blocks on a
	// down primary must not stop this loop from reading the event stream.
	polls := make(chan deployPoll, 1)
	var polling int32
	launchPoll := func() {
		if !atomic.CompareAndSwapInt32(&polling, 0, 1) {
			return
		}
		go func() {
			defer atomic.StoreInt32(&polling, 0)
			dep, err := w.get()
			if err == nil && dep == nil {
				return
			}
			p := deployPoll{dep: dep, err: err}
			if err == nil && dep.FinishedAt != nil && dep.Status != "complete" && dep.Status != "failed" && w.isCurrent != nil {
				p.current, _ = w.isCurrent(dep)
			}
			select {
			case polls <- p:
			default:
			}
		}()
	}
	events := w.events
	lookRefused := 0
	var finishedSeen time.Time
	for {
		select {
		case e, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			switch e.Status {
			case "complete":
				return nil
			case "failed":
				if err := e.Err(); err != nil {
					return err
				}
				return failed()
			default:
				if w.onProgress != nil {
					w.onProgress(e)
				}
			}
		case p := <-polls:
			if p.err != nil {
				// Without the events nobody else says how it ends. An app that is gone answers a
				// user with 403.
				if !eventsRefused(p.err) && !isNotFound(p.err) {
					lookRefused = 0
				} else if lookRefused++; events == nil && lookRefused >= maxLookRefused {
					return fmt.Errorf("the deployment was started, but it is not known when it is complete: %w", p.err)
				}
				continue
			}
			lookRefused = 0
			dep := p.dep
			switch {
			case dep.Status == "failed":
				return failed()
			case deploymentSucceeded(dep):
				return nil
			case dep.FinishedAt == nil:
				continue
			case p.current:
				log15.Warn("deployment has finished_at but no outcome; the app runs its new release, taking it as complete", "deployment.id", dep.ID, "status", dep.Status, "release.id", dep.NewReleaseID)
				return nil
			}
			if finishedSeen.IsZero() {
				finishedSeen = time.Now()
				log15.Info("deployment has finished_at but no outcome yet, waiting for it", "deployment.id", dep.ID, "status", dep.Status)
			}
			if time.Since(finishedSeen) >= w.grace {
				return fmt.Errorf("deployment %s has finished_at but no complete or failed status after %s (status %q), and the app's current release is not %s: treating it as failed", dep.ID, w.grace, dep.Status, dep.NewReleaseID)
			}
		case <-tick.C:
			launchPoll()
		case <-w.stopWait:
			return errors.New("deploy wait cancelled")
		}
	}
}

// deploymentFailedMessage returns a detailed error when possible by reading recent deployment events.
func (c *Client) deploymentFailedMessage(d *ct.Deployment) error {
	events, err := c.ListEvents(ct.ListEventsOptions{
		AppID:       d.AppID,
		ObjectTypes: []ct.EventType{ct.EventTypeDeployment},
		ObjectID:    d.ID,
		Count:       30,
	})
	if err != nil {
		return errors.New("deployment failed")
	}
	for _, ev := range events {
		var de ct.DeploymentEvent
		if json.Unmarshal(ev.Data, &de) != nil {
			continue
		}
		if de.Status == "failed" && de.Error != "" {
			return errors.New(de.Error)
		}
	}
	return errors.New("deployment failed")
}

// StreamJobEvents streams job events to the output channel.
func (c *Client) StreamJobEvents(appID string, output chan *ct.Job) (stream.Stream, error) {
	appEvents := make(chan *ct.Event)
	go convertEvents(appEvents, output)
	return c.StreamEvents(ct.StreamEventsOptions{
		AppID:       appID,
		ObjectTypes: []ct.EventType{ct.EventTypeJob},
	}, appEvents)
}

func (c *Client) WatchJobEvents(appID, releaseID string) (ct.JobWatcher, error) {
	events := make(chan *ct.Job)
	stream, err := c.StreamJobEvents(appID, events)
	if err != nil {
		return nil, err
	}
	return newJobWatcher(events, stream, releaseID), nil
}

func (c *Client) StreamEvents(opts ct.StreamEventsOptions, output chan *ct.Event) (stream.Stream, error) {
	path, _ := url.Parse("/events")
	q := path.Query()
	if opts.AppID != "" {
		q.Set("app_id", opts.AppID)
	}
	if opts.Past {
		q.Set("past", "true")
	}
	if len(opts.ObjectTypes) > 0 {
		types := make([]string, len(opts.ObjectTypes))
		for i, t := range opts.ObjectTypes {
			types[i] = string(t)
		}
		q.Set("object_types", strings.Join(types, ","))
	}
	if opts.ObjectID != "" {
		q.Set("object_id", opts.ObjectID)
	}
	if opts.Count > 0 {
		q.Set("count", strconv.Itoa(opts.Count))
	}
	path.RawQuery = q.Encode()
	if opts.EndOnDisconnect {
		return c.ResumingStreamWithOptions("GET", path.String(), output, httpclient.StreamOptions{EndOnDisconnect: true})
	}
	return c.ResumingStream("GET", path.String(), output)
}

func (c *Client) ListEvents(opts ct.ListEventsOptions) ([]*ct.Event, error) {
	var events []*ct.Event
	path, err := url.Parse("/events")
	if err != nil {
		return nil, err
	}
	q := path.Query()
	if opts.AppID != "" {
		q.Set("app_id", opts.AppID)
	}
	if opts.BeforeID != nil {
		q.Set("before_id", strconv.FormatInt(*opts.BeforeID, 10))
	}
	if opts.SinceID != nil {
		q.Set("since_id", strconv.FormatInt(*opts.SinceID, 10))
	}
	if len(opts.ObjectTypes) > 0 {
		types := make([]string, len(opts.ObjectTypes))
		for i, t := range opts.ObjectTypes {
			types[i] = string(t)
		}
		q.Set("object_types", strings.Join(types, ","))
	}
	if opts.ObjectID != "" {
		q.Set("object_id", opts.ObjectID)
	}
	if opts.Count > 0 {
		q.Set("count", strconv.Itoa(opts.Count))
	}
	path.RawQuery = q.Encode()
	h := make(http.Header)
	h.Set("Accept", "application/json")
	res, err := c.RawReq("GET", path.String(), h, nil, &events)
	if err != nil {
		return nil, err
	}
	res.Body.Close()
	return events, nil
}

func (c *Client) CreateSchedulerEvent(appID string, ev *ct.SchedulerEvent) error {
	return c.Post(fmt.Sprintf("/apps/%s/scheduler-events", appID), ev, ev)
}

// CreateJobRestartEvent records that the scheduler restarted a job because it
// exceeded the cluster job restart interval.
func (c *Client) CreateJobRestartEvent(appID string, ev *ct.JobRestartEvent) error {
	return c.Post(fmt.Sprintf("/apps/%s/job-restart-events", appID), ev, ev)
}

func (c *Client) GetEvent(id int64) (*ct.Event, error) {
	var event *ct.Event
	return event, c.Get(fmt.Sprintf("/events/%d", id), &event)
}

func (c *Client) ExpectedScalingEvents(actual, expected map[string]int, releaseProcesses map[string]ct.ProcessType, clusterSize int) ct.JobEvents {
	events := make(ct.JobEvents, len(expected))
	for typ, count := range expected {
		diff := count
		val, ok := actual[typ]
		if ok {
			diff = count - val
		}
		proc, ok := releaseProcesses[typ]
		if ok && proc.Omni {
			diff *= clusterSize
		}
		if diff > 0 {
			events[typ] = ct.JobUpEvents(diff)
		} else if diff < 0 {
			events[typ] = ct.JobDownEvents(-diff)
		}
	}
	return events
}

// RunJobAttached runs a new job under the specified app, attaching to the job
// and returning a ReadWriteCloser stream, which can then be used for
// communicating with the job.
func (c *Client) RunJobAttached(appID string, job *ct.NewJob) (httpclient.ReadWriteCloser, error) {
	return c.Hijack("POST", fmt.Sprintf("/apps/%s/jobs", appID), http.Header{"Upgrade": {"flynn-attach/0"}}, job)
}

// RunJobDetached runs a new job under the specified app, returning the job's
// details.
//
// A request with an IdempotencyKey goes to /keyed-jobs, which a controller
// from before EDGE-80 does not have: it answers ErrNotFound and starts
// nothing, where on /jobs it would ignore the key and a repeat would start a
// second job.
func (c *Client) RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error) {
	job := &ct.Job{}
	path := "/apps/%s/jobs"
	if req != nil && req.IdempotencyKey != "" {
		path = "/apps/%s/keyed-jobs"
	}
	return job, c.Post(fmt.Sprintf(path, appID), req, job)
}

// RunPluginCommand has a plugin run one of its account commands for the
// caller (NEW-92). The answer begins when the command is done, which may take
// minutes, so this does not use the client's limit on that. The controller
// asks for a retry only when the plugin did not get the command.
func (c *Client) RunPluginCommand(plugin string, cmd *ct.PluginCommand) (*ct.PluginCommandResult, error) {
	res := &ct.PluginCommandResult{}
	slow := httphelper.ClientForProvision(c.HTTP)
	return res, retry(func() error {
		_, err := c.RawReqWithHTTP("POST", "/plugin-api/"+url.PathEscape(plugin)+"/cli", http.Header{
			"Accept": []string{"application/json"},
		}, cmd, res, slow)
		return err
	})
}

// CreateBuild enqueues a compile. The scheduler places it. A full cap is a 429.
func (c *Client) CreateBuild(appID string, req *ct.BuildRequest) (*ct.Job, error) {
	job := &ct.Job{}
	return job, c.Post(fmt.Sprintf("/apps/%s/builds", appID), req, job)
}

// GetBuildSpec returns the private compile payload. The cluster key is required.
func (c *Client) GetBuildSpec(appID, jobID string) (*ct.BuildSpec, error) {
	spec := &ct.BuildSpec{}
	return spec, c.Get(fmt.Sprintf("/apps/%s/builds/%s/spec", appID, jobID), spec)
}

// MintBuildToken asks the controller for the token mounted when the compile starts.
func (c *Client) MintBuildToken(appID, jobID string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := c.Post(fmt.Sprintf("/apps/%s/builds/%s/token", appID, jobID), nil, &out)
	return out.Token, err
}

// ListPendingBuilds returns in-flight compiles, oldest first. Pending,
// blocked, starting, and up rows are included.
func (c *Client) ListPendingBuilds() ([]*ct.Job, error) {
	var jobs []*ct.Job
	return jobs, c.Get("/builds/pending", &jobs)
}

// GetJob returns a Job for the given app and job ID
func (c *Client) GetJob(appID, jobID string) (*ct.Job, error) {
	job := &ct.Job{}
	return job, c.Get(fmt.Sprintf("/apps/%s/jobs/%s", appID, jobID), job)
}

// JobList returns a list of all jobs.
func (c *Client) JobList(appID string) ([]*ct.Job, error) {
	var jobs []*ct.Job
	return jobs, c.Get(fmt.Sprintf("/apps/%s/jobs", appID), &jobs)
}

// JobListActive returns every active job. It walks pages the same way as
// RouteList. The cursor is created_at and the job uuid, not updated_at.
// An error returns no slice, so job sync does not mark the first page down.
func (c *Client) JobListActive() ([]*ct.Job, error) {
	var out []*ct.Job
	seen := map[string]struct{}{}
	var before, beforeID string
	for {
		q := url.Values{}
		q.Set("count", strconv.Itoa(controllerListPageSize))
		if before != "" {
			q.Set("before", before)
			q.Set("before_id", beforeID)
		}
		var page []*ct.Job
		if err := c.Get("/active-jobs?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		if before == "" && len(out) == 0 && len(page) > controllerListPageSize {
			return page, nil
		}
		if before != "" && len(page) > controllerListPageSize {
			return nil, errors.New("controller: active job list page ignored cursor")
		}
		if len(page) == 0 {
			if out == nil {
				out = []*ct.Job{}
			}
			return out, nil
		}
		if before != "" && sameIDs(len(out), len(page), func(i int) (string, string) {
			return jobListID(out[i]), jobListID(page[i])
		}) {
			// See RouteList: an unpaged controller sent the same full list.
			return out, nil
		}
		for _, job := range page {
			if job == nil || job.UUID == "" {
				continue
			}
			if _, ok := seen[job.UUID]; ok {
				return nil, fmt.Errorf("controller: active job list page repeated %s", job.UUID)
			}
			seen[job.UUID] = struct{}{}
			out = append(out, job)
		}
		if len(page) < controllerListPageSize {
			return out, nil
		}
		last := page[len(page)-1]
		if last == nil || last.UUID == "" || last.CreatedAt == nil || last.CreatedAt.IsZero() {
			return nil, errors.New("controller: active job list page missing cursor")
		}
		nextBefore := last.CreatedAt.UTC().Format(time.RFC3339Nano)
		if nextBefore == before && last.UUID == beforeID {
			return nil, errors.New("controller: active job list cursor did not advance")
		}
		before, beforeID = nextBefore, last.UUID
	}
}

// sameIDs reports whether a later page holds exactly the rows already read,
// in the same order: an unpaged controller answering every request with the
// whole list, which then had exactly one page of rows.
func sameIDs(have, page int, ids func(i int) (string, string)) bool {
	if have != page || page == 0 {
		return false
	}
	for i := 0; i < page; i++ {
		a, b := ids(i)
		if a == "" || a != b {
			return false
		}
	}
	return true
}

func routeListID(r *router.Route) string {
	if r == nil || r.ID == "" {
		return ""
	}
	return r.Type + "/" + r.ID
}

func jobListID(j *ct.Job) string {
	if j == nil {
		return ""
	}
	return j.UUID
}

// controllerListPageSize is the controller maximum. A short page is the end.
const controllerListPageSize = 1000

// AppList returns the operator catalog (GET /apps?all=true): every app,
// including platform, system, and plugin apps. flynn-host, plugin install,
// backup, and other operator tools use this so they can find system apps.
// The walk uses count so a large hosted or self-hosted catalog is not one body.
func (c *Client) AppList() ([]*ct.App, error) {
	return c.listAppPages(url.Values{"all": {"true"}})
}

// AppListVisible returns GET /apps without the operator catalog. Cluster
// admins see user apps and flynn-plugin apps (installed via flynn-host).
// Bootstrap system apps stay hidden. User tokens see apps they own or
// collaborate on.
func (c *Client) AppListVisible() ([]*ct.App, error) {
	return c.listAppPages(nil)
}

func (c *Client) listAppPages(extra url.Values) ([]*ct.App, error) {
	var out []*ct.App
	seen := map[string]struct{}{}
	var before, beforeID string
	for {
		q := url.Values{}
		for k, vs := range extra {
			for _, v := range vs {
				q.Add(k, v)
			}
		}
		q.Set("count", strconv.Itoa(controllerListPageSize))
		if before != "" {
			q.Set("before", before)
			q.Set("before_id", beforeID)
		}
		var page []*ct.App
		if err := c.Get("/apps?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return out, nil
		}
		for _, app := range page {
			if app == nil || app.ID == "" {
				continue
			}
			if _, ok := seen[app.ID]; ok {
				return nil, fmt.Errorf("controller: app list page repeated %s", app.ID)
			}
			seen[app.ID] = struct{}{}
			out = append(out, app)
		}
		if len(page) < controllerListPageSize {
			return out, nil
		}
		last := page[len(page)-1]
		if last == nil || last.CreatedAt == nil || last.ID == "" {
			return nil, errors.New("controller: app list page missing cursor")
		}
		nextBefore := last.CreatedAt.UTC().Format(time.RFC3339Nano)
		if nextBefore == before && last.ID == beforeID {
			return nil, errors.New("controller: app list cursor did not advance")
		}
		before, beforeID = nextBefore, last.ID
	}
}

// ArtifactList returns a list of all artifacts
func (c *Client) ArtifactList() ([]*ct.Artifact, error) {
	var artifacts []*ct.Artifact
	return artifacts, c.Get("/artifacts", &artifacts)
}

// ReleaseList returns a list of all releases
func (c *Client) ReleaseList() ([]*ct.Release, error) {
	var releases []*ct.Release
	return releases, c.Get("/releases", &releases)
}

// AppReleaseList returns a list of all releases under appID.
func (c *Client) AppReleaseList(appID string) ([]*ct.Release, error) {
	var releases []*ct.Release
	return releases, c.Get(fmt.Sprintf("/apps/%s/releases", appID), &releases)
}

// ProviderList returns a list of all providers.
func (c *Client) ProviderList() ([]*ct.Provider, error) {
	var providers []*ct.Provider
	return providers, c.Get("/providers", &providers)
}

// GetVolume returns a Volume for the given volume ID
func (c *Client) GetVolume(appID, id string) (*ct.Volume, error) {
	if appID == "" {
		return nil, errors.New("controller: missing app ID")
	}
	if id == "" {
		return nil, errors.New("controller: missing id")
	}
	vol := &ct.Volume{}
	return vol, c.Get(fmt.Sprintf("/apps/%s/volumes/%s", appID, id), vol)
}

// PutVolume updates an existing volume.
func (c *Client) PutVolume(vol *ct.Volume) error {
	if vol.ID == "" {
		return errors.New("controller: missing id")
	}
	return c.Put(fmt.Sprintf("/volumes/%s", vol.ID), vol, vol)
}

// VolumeList returns a list of all volumes.
func (c *Client) VolumeList() ([]*ct.Volume, error) {
	var volumes []*ct.Volume
	return volumes, c.Get("/volumes", &volumes)
}

// OrphanedVolumeList returns the volumes of apps deleted at least grace ago
// that were never decommissioned or destroyed (GET /volumes?orphaned=true),
// leaving out apps with ct.AppMetaKeepVolumes. flynn-host volume:gc
// --deleted-apps destroys them.
func (c *Client) OrphanedVolumeList(grace time.Duration) ([]*ct.Volume, error) {
	var volumes []*ct.Volume
	q := url.Values{"orphaned": {"true"}, "grace": {grace.String()}}
	return volumes, c.Get("/volumes?"+q.Encode(), &volumes)
}

// AppVolumeList returns a list of all volumes for an app.
func (c *Client) AppVolumeList(appID string) ([]*ct.Volume, error) {
	if appID == "" {
		return nil, errors.New("controller: missing app ID")
	}
	var volumes []*ct.Volume
	return volumes, c.Get(fmt.Sprintf("/apps/%s/volumes", appID), &volumes)
}

// DecommissionVolume decommissions a volume
func (c *Client) DecommissionVolume(appID string, vol *ct.Volume) error {
	if appID == "" {
		return errors.New("controller: missing app ID")
	}
	if vol.ID == "" {
		return errors.New("controller: missing id")
	}
	return c.Put(fmt.Sprintf("/apps/%s/volumes/%s/decommission", appID, vol.ID), &vol, &vol)
}

// StreamVolumes sends a series of Volume into the provided channel.
// If since is not nil, only retrieves volume updates since the specified time.
func (c *Client) StreamVolumes(since *time.Time, output chan *ct.Volume) (stream.Stream, error) {
	if since == nil {
		s := time.Unix(0, 0)
		since = &s
	}
	t := since.UTC().Format(time.RFC3339Nano)
	return c.Stream("GET", "/volumes?since="+t, nil, output)
}

// Backup takes a backup of the cluster
func (c *Client) Backup() (io.ReadCloser, error) {
	res, err := c.RawReq("GET", "/backup", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// GetBackupMeta returns metadata for latest backup
func (c *Client) GetBackupMeta() (*ct.ClusterBackup, error) {
	b := &ct.ClusterBackup{}
	return b, c.Get("/backup", b)
}

// DeleteRelease deletes a release and any associated file artifacts. The
// controller answers the DELETE when the release is gone and removes the files
// after that. A credential that may not read the event of it gets a result with
// SummaryUnknown set.
func (c *Client) DeleteRelease(appID, releaseID string) (*ct.ReleaseDeletion, error) {
	events := make(chan *ct.Event)
	stream, err := c.StreamEvents(ct.StreamEventsOptions{
		AppID:       appID,
		ObjectID:    releaseID,
		ObjectTypes: []ct.EventType{ct.EventTypeReleaseDeletion},
	}, events)
	refused := eventsRefused(err)
	if err != nil && !refused {
		return nil, err
	}
	if !refused {
		defer stream.Close()
	}

	if err := c.Delete(fmt.Sprintf("/apps/%s/releases/%s", appID, releaseID), nil); err != nil {
		return nil, err
	}
	if refused {
		return &ct.ReleaseDeletion{AppID: appID, ReleaseID: releaseID, SummaryUnknown: true}, nil
	}

	select {
	case event, ok := <-events:
		if !ok {
			return nil, stream.Err()
		}
		var e ct.ReleaseDeletionEvent
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return nil, err
		}
		if e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return e.ReleaseDeletion, nil
	case <-time.After(60 * time.Second):
		return nil, errors.New("timed out waiting for release deletion")
	}
}

// ScheduleAppGarbageCollection schedules a garbage collection cycle for the app
func (c *Client) ScheduleAppGarbageCollection(appID string) error {
	return c.Post(fmt.Sprintf("/apps/%s/gc", appID), nil, nil)
}

// Status gets the controller status
func (c *Client) Status() (*status.Status, error) {
	type statusResponse struct {
		Data status.Status `json:"data"`
	}
	s := &statusResponse{}
	if err := c.Get(status.Path, s); err != nil {
		return nil, err
	}
	return &s.Data, nil
}

// CreateSink creates a new log sink
func (c *Client) CreateSink(sink *ct.Sink) error {
	return c.Post("/sinks", sink, sink)
}

// GetSink gets a log sink
func (c *Client) GetSink(sinkID string) (*ct.Sink, error) {
	sink := &ct.Sink{}
	return sink, c.Get(fmt.Sprintf("/sinks/%s", sinkID), sink)
}

// DeleteSink removes a log sink
func (c *Client) DeleteSink(sinkID string) (*ct.Sink, error) {
	sink := &ct.Sink{}
	return sink, c.Delete(fmt.Sprintf("/sinks/%s", sinkID), sink)
}

// ListSink returns all log sinks
func (c *Client) ListSinks() ([]*ct.Sink, error) {
	var sinks []*ct.Sink
	return sinks, c.Get("/sinks", &sinks)
}

// AppSinkList returns the log sinks of an app without their secrets. A controller from before
// CORE-90 answers ErrNotFound, also when the app exists.
func (c *Client) AppSinkList(appID string) ([]*ct.Sink, error) {
	var sinks []*ct.Sink
	return sinks, c.Get(fmt.Sprintf("/apps/%s/sinks", appID), &sinks)
}

// CreateAppSink creates a log sink for an app. The answer in sink has no secrets.
func (c *Client) CreateAppSink(appID string, sink *ct.Sink) error {
	return c.Post(fmt.Sprintf("/apps/%s/sinks", appID), sink, sink)
}

// DeleteAppSink removes a log sink of an app.
func (c *Client) DeleteAppSink(appID, sinkID string) (*ct.Sink, error) {
	sink := &ct.Sink{}
	return sink, c.Delete(fmt.Sprintf("/apps/%s/sinks/%s", appID, sinkID), sink)
}

// StreamSinks yields a series of Sink into the provided channel.
// If since is not nil, only retrieves sink updates since the specified time.
func (c *Client) StreamSinks(since *time.Time, output chan *ct.Sink) (stream.Stream, error) {
	if since == nil {
		s := time.Unix(0, 0)
		since = &s
	}
	t := since.UTC().Format(time.RFC3339Nano)
	return c.Stream("GET", "/sinks?since="+t, nil, output)
}

// ListManagedCertificates returns all managed certificates
func (c *Client) ListManagedCertificates() ([]*ct.ManagedCertificate, error) {
	var certs []*ct.ManagedCertificate
	return certs, c.Get("/managed-certificates", &certs)
}

// ListExpiringManagedCertificates returns issued managed certificates that
// expire at or before the given time.
func (c *Client) ListExpiringManagedCertificates(before time.Time) ([]*ct.ManagedCertificate, error) {
	var certs []*ct.ManagedCertificate
	q := url.Values{"expiring_before": {before.UTC().Format(time.RFC3339Nano)}}
	return certs, c.Get("/managed-certificates?"+q.Encode(), &certs)
}

// ListFailedManagedCertificates returns managed certificates whose last
// issuance or renewal attempt failed.
func (c *Client) ListFailedManagedCertificates() ([]*ct.ManagedCertificate, error) {
	var certs []*ct.ManagedCertificate
	return certs, c.Get("/managed-certificates?status=failed", &certs)
}

// ListPendingManagedCertificates returns managed certificates that have not
// finished issuance. ACME uses this to retry certs whose stream event was missed.
func (c *Client) ListPendingManagedCertificates() ([]*ct.ManagedCertificate, error) {
	var certs []*ct.ManagedCertificate
	return certs, c.Get("/managed-certificates?status=pending", &certs)
}

// GetManagedCertificate returns a specific managed certificate
func (c *Client) GetManagedCertificate(certID string) (*ct.ManagedCertificate, error) {
	cert := &ct.ManagedCertificate{}
	return cert, c.Get(fmt.Sprintf("/managed-certificates/%s", certID), cert)
}

// UpdateManagedCertificate updates a managed certificate
func (c *Client) UpdateManagedCertificate(cert *ct.ManagedCertificate) error {
	return c.Put(fmt.Sprintf("/managed-certificates/%s", cert.ID), cert, cert)
}

// StreamManagedCertificates yields a series of ManagedCertificate into the provided channel.
// If since is not nil, only retrieves certificate updates since the specified time.
func (c *Client) StreamManagedCertificates(since *time.Time, output chan *ct.ManagedCertificate) (stream.Stream, error) {
	if since == nil {
		s := time.Unix(0, 0)
		since = &s
	}
	t := since.UTC().Format(time.RFC3339Nano)
	return c.Stream("GET", "/managed-certificates?since="+t, nil, output)
}

// GetACMEConfig returns the current ACME/Let's Encrypt configuration
func (c *Client) GetACMEConfig() (*ct.ACMEConfig, error) {
	config := &ct.ACMEConfig{}
	return config, c.Get("/acme/config", config)
}

// GetACMEConfigInternal returns the full ACME config including the account key
// This should only be used by internal services (like the ACME app)
func (c *Client) GetACMEConfigInternal() (*ct.ACMEConfig, error) {
	config := &ct.ACMEConfig{}
	header := http.Header{"X-Flynn-Internal": []string{"true"}}
	_, err := c.RawReq("GET", "/acme/config", header, nil, config)
	return config, err
}

// UpdateACMEConfig updates the ACME/Let's Encrypt configuration
func (c *Client) UpdateACMEConfig(config *ct.ACMEConfig) error {
	return c.Put("/acme/config", config, config)
}

// GetPluginCatalog decodes GET /plugin-catalog (a *plugin.Catalog) into out:
// the plugin commands and add-on types the caller may use. This package
// cannot import pkg/plugin, which imports it.
func (c *Client) GetPluginCatalog(out interface{}) error {
	return c.Get("/plugin-catalog", out)
}

func (c *Client) ListDBRuntimes() (*dbruntime.Catalog, error) {
	cat := &dbruntime.Catalog{}
	return cat, c.Get("/db-runtimes", cat)
}

func (c *Client) CreateDBRuntime(runtime *dbruntime.Runtime) error {
	return c.Post("/db-runtimes", runtime, runtime)
}

func (c *Client) ReplaceDBRuntimes(catalog *dbruntime.Catalog) error {
	return c.Put("/db-runtimes", catalog, catalog)
}

func (c *Client) UpdateDBRuntime(engine, name string, runtime *dbruntime.Runtime) error {
	return c.Put("/db-runtimes/"+engine+"/"+name, runtime, runtime)
}

func (c *Client) DeleteDBRuntime(engine, name string) error {
	return c.Delete("/db-runtimes/"+engine+"/"+name, nil)
}

func (c *Client) UpdateDBRuntimeSettings(allowCustomSizes bool) (*dbruntime.Catalog, error) {
	cat := &dbruntime.Catalog{}
	return cat, c.Put("/cluster/db-runtime-settings", map[string]bool{"allow_custom_sizes": allowCustomSizes}, cat)
}

// HostList returns the cluster's hosts (GET /hosts).
func (c *Client) HostList() ([]*ct.HostInfo, error) {
	var list []*ct.HostInfo
	return list, c.Get("/hosts", &list)
}

// GetClusterCapacity reads GET /cluster/capacity: each host's totals and
// what reserving jobs hold on it (cluster key or cluster admin).
func (c *Client) GetClusterCapacity() (*ct.ClusterCapacity, error) {
	out := &ct.ClusterCapacity{}
	return out, c.Get("/cluster/capacity", out)
}

// GetSecrets reads how the controller stores the secrets of its database. This and the
// calls that change it need the cluster key or a cluster admin.
func (c *Client) GetSecrets() (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	return out, c.Get("/secrets", out)
}

// CountSecrets is GetSecrets with the number of the values in each form. The controller reads
// every value for it, so it waits minutes for the answer.
func (c *Client) CountSecrets() (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	_, err := c.RawReqWithHTTP("GET", "/secrets?count=true", http.Header{"Accept": []string{"application/json"}}, nil, out, httphelper.ClientForProvision(c.HTTP))
	return out, err
}

// EnableSecrets encrypts the stored secrets with a master key that the controllers have.
func (c *Client) EnableSecrets(masterKeyID string) (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	return out, c.Post("/secrets/enable", &ct.SecretsKeyRequest{MasterKeyID: masterKeyID}, out)
}

// DisableSecrets decrypts the stored secrets.
func (c *Client) DisableSecrets() (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	return out, c.Post("/secrets/disable", &ct.SecretsKeyRequest{}, out)
}

// RotateSecrets changes the master key. With data it also encrypts every value again.
func (c *Client) RotateSecrets(masterKeyID string, data bool) (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	return out, c.Post("/secrets/rotate", &ct.SecretsKeyRequest{MasterKeyID: masterKeyID, Data: data}, out)
}

// SecretsKeySaved notes that the master key was saved outside of the cluster.
func (c *Client) SecretsKeySaved(masterKeyID string) (*ct.SecretsStatus, error) {
	out := &ct.SecretsStatus{}
	return out, c.Post("/secrets/key-saved", &ct.SecretsKeyRequest{MasterKeyID: masterKeyID}, out)
}

// SecretsBackupKey makes the key for a new cluster backup.
func (c *Client) SecretsBackupKey() (*ct.SecretsBackupKey, error) {
	out := &ct.SecretsBackupKey{}
	return out, c.Post("/secrets/backup-key", struct{}{}, out)
}

func (c *Client) ListRuntimeProfiles() ([]*ct.RuntimeProfile, error) {
	var list []*ct.RuntimeProfile
	return list, c.Get("/runtimes", &list)
}

func (c *Client) GetRuntimeProfile(id string) (*ct.RuntimeProfile, error) {
	p := &ct.RuntimeProfile{}
	return p, c.Get("/runtimes/"+id, p)
}

func (c *Client) CreateRuntimeProfile(profile *ct.RuntimeProfile) error {
	return c.Post("/runtimes", profile, profile)
}

func (c *Client) UpdateRuntimeProfile(profile *ct.RuntimeProfile) error {
	return c.Put("/runtimes/"+profile.ID, profile, profile)
}

func (c *Client) DeleteRuntimeProfile(id string) error {
	return c.Delete("/runtimes/"+id, nil)
}

func (c *Client) GetRuntimeSettings() (*ct.RuntimeSettings, error) {
	s := &ct.RuntimeSettings{}
	return s, c.Get("/cluster/runtime-settings", s)
}

func (c *Client) GetTenancy() (*ct.TenancySettings, error) {
	s := &ct.TenancySettings{}
	return s, c.Get("/tenancy", s)
}

// SetTenancyMode sends PUT /tenancy. force is the cluster-key-only override:
// for hosted → self_hosted while a non-system app still has an owner, and
// for self_hosted → hosted while production:check fails.
func (c *Client) SetTenancyMode(mode string, force bool) (*ct.TenancySettings, error) {
	s := &ct.TenancySettings{}
	return s, c.Put("/tenancy", ct.TenancyModeUpdate{Mode: mode, Force: force}, s)
}

func (c *Client) GetPlacement() (*ct.WorkloadPlacement, error) {
	s := &ct.WorkloadPlacement{}
	return s, c.Get("/cluster/placement", s)
}

func (c *Client) UpdateRuntimeSettings(settings *ct.RuntimeSettings) error {
	return c.Put("/cluster/runtime-settings", settings, settings)
}

func (c *Client) GetAppDomain() (*ct.AppDomain, error) {
	d := &ct.AppDomain{}
	return d, c.Get("/cluster/app-domain", d)
}

func (c *Client) SetAppDomain(domain string) error {
	body := &ct.AppDomain{Domain: domain}
	return c.Put("/cluster/app-domain", body, body)
}

func (c *Client) GetClusterPolicy() (*ct.ClusterPolicy, error) {
	p := &ct.ClusterPolicy{}
	return p, c.Get("/cluster/policy", p)
}

func (c *Client) ListClusterAudit(after int64, limit int) ([]*ct.AuditEntry, error) {
	var list []*ct.AuditEntry
	return list, c.Get(fmt.Sprintf("/cluster/audit?after=%d&limit=%d", after, limit), &list)
}

func (c *Client) GetGitHubApp() (*ct.GitHubAppConfig, error) {
	var wrap struct {
		Config *ct.GitHubAppConfig `json:"config"`
	}
	if err := c.Get("/github/app", &wrap); err != nil {
		return nil, err
	}
	if wrap.Config == nil {
		return &ct.GitHubAppConfig{}, nil
	}
	return wrap.Config, nil
}

func (c *Client) UpdateGitHubApp(config *ct.GitHubAppConfig) error {
	return c.Put("/github/app", config, config)
}

// SetGitHubInstallationOwner sets (or, with owner "", clears) the Flynn
// account that owns a GitHub App installation. Cluster admin only; the
// controller proxies it to the github plugin.
func (c *Client) SetGitHubInstallationOwner(installationID int64, owner string) error {
	return c.Put(fmt.Sprintf("/github/installations/%d/owner", installationID), map[string]string{"owner_account": owner}, nil)
}

func (c *Client) ListGitHubInstallations() ([]*ct.GitHubInstallation, error) {
	var list []*ct.GitHubInstallation
	return list, c.Get("/github/installations", &list)
}

func (c *Client) ListGitHubInstallationRepos(installationID int64) ([]*ct.GitHubRepo, error) {
	var list []*ct.GitHubRepo
	return list, c.Get(fmt.Sprintf("/github/installations/%d/repos", installationID), &list)
}

func (c *Client) GetAppGitHub(appID string) (*ct.GitHubRepoConnection, error) {
	conn := &ct.GitHubRepoConnection{}
	return conn, c.Get("/apps/"+appID+"/github", conn)
}

func (c *Client) PutAppGitHub(appID string, conn *ct.GitHubRepoConnection) error {
	return c.Put("/apps/"+appID+"/github", conn, conn)
}

func (c *Client) DeleteAppGitHub(appID string) error {
	return c.Delete("/apps/"+appID+"/github", nil)
}

func (c *Client) DeployAppGitHub(appID string, req *ct.GitHubDeployRequest) (*ct.GitHubDeploy, error) {
	if req == nil {
		req = &ct.GitHubDeployRequest{}
	}
	out := &ct.GitHubDeploy{}
	return out, c.Post("/apps/"+appID+"/github/deploy", req, out)
}

// AcquireBuildLock takes or renews the app's build lease for lock.Holder
// (EDGE-09). Another holder's live lease is a *ct.BuildLockHeldError naming
// it.
func (c *Client) AcquireBuildLock(appID string, lock *ct.BuildLock) (*ct.BuildLock, error) {
	return c.putBuildLock(fmt.Sprintf("/apps/%s/build-lock", appID), lock)
}

// ReleaseBuildLock drops the app's build lease if holder still has it.
func (c *Client) ReleaseBuildLock(appID, holder string) error {
	return c.Delete(fmt.Sprintf("/apps/%s/build-lock/%s", appID, url.PathEscape(holder)), nil)
}

// AcquireKeyedBuildLock takes or renews a lease that is not one app's, such
// as "pipeline:shop" (EDGE-40). A controller from before keyed leases
// answers 404 (ct.ErrNotFound).
func (c *Client) AcquireKeyedBuildLock(key string, lock *ct.BuildLock) (*ct.BuildLock, error) {
	return c.putBuildLock("/build-locks/"+url.PathEscape(key), lock)
}

// ReleaseKeyedBuildLock drops a keyed lease if holder still has it.
func (c *Client) ReleaseKeyedBuildLock(key, holder string) error {
	return c.Delete("/build-locks/"+url.PathEscape(key)+"/"+url.PathEscape(holder), nil)
}

func (c *Client) putBuildLock(path string, lock *ct.BuildLock) (*ct.BuildLock, error) {
	out := &ct.BuildLock{}
	err := c.Put(path, lock, out)
	if jsonErr, ok := err.(httphelper.JSONError); ok && jsonErr.Code == httphelper.ConflictErrorCode {
		held := &ct.BuildLock{}
		if len(jsonErr.Detail) > 0 && json.Unmarshal(jsonErr.Detail, held) == nil && held.Holder != "" {
			return nil, &ct.BuildLockHeldError{Lock: held}
		}
		return nil, &ct.BuildLockHeldError{}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) Put(path string, in, out interface{}) error {
	return c.send("PUT", path, in, out)
}

func (c *Client) Post(path string, in, out interface{}) error {
	return c.send("POST", path, in, out)
}

func (c *Client) Get(path string, out interface{}) error {
	return c.send("GET", path, nil, out)
}

func (c *Client) Delete(path string, out interface{}) error {
	return c.send("DELETE", path, nil, out)
}

func (c *Client) send(method, path string, in, out interface{}) error {
	return retry(func() error { return c.Send(method, path, in, out) })
}

func retry(send func() error) (err error) {
	for startTime := time.Now(); time.Since(startTime) < 10*time.Second; time.Sleep(100 * time.Millisecond) {
		err = send()
		if !httphelper.IsRetryableError(err) {
			break
		}
	}
	return
}
